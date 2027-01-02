package ipp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func be32(v int32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, uint32(v))
	return b
}

func langValue(lang, text string) []byte {
	var b []byte
	b = binary.BigEndian.AppendUint16(b, uint16(len(lang)))
	b = append(b, lang...)
	b = binary.BigEndian.AppendUint16(b, uint16(len(text)))
	b = append(b, text...)
	return b
}

func attr(tag ValueTag, name string, values ...[]byte) Attribute {
	return Attribute{Tag: tag, Name: name, Values: values}
}

func collectionBody(member string, tag ValueTag, value []byte) []byte {
	var b []byte
	b = append(b, byte(TagMemberAttrName), 0, 0)
	b = binary.BigEndian.AppendUint16(b, uint16(len(member)))
	b = append(b, member...)
	b = append(b, byte(tag), 0, 0)
	b = binary.BigEndian.AppendUint16(b, uint16(len(value)))
	b = append(b, value...)
	b = append(b, byte(TagEndCollection), 0, 0, 0, 0)
	return b
}

func collectionBodyWithNested(member string, inner []byte) []byte {
	var b []byte
	b = append(b, byte(TagMemberAttrName), 0, 0)
	b = binary.BigEndian.AppendUint16(b, uint16(len(member)))
	b = append(b, member...)
	b = append(b, byte(TagBegCollection), 0, 0, 0, 0)
	b = append(b, inner...)
	b = append(b, byte(TagEndCollection), 0, 0, 0, 0)
	return b
}

func nestedCollections(n int) []byte {
	body := collectionBody("leaf", TagKeyword, []byte("x"))
	for i := 0; i < n; i++ {
		body = collectionBodyWithNested("col", body)
	}
	return body
}

func wireRequest(op OperationID, requestID int32, rest ...byte) []byte {
	b := make([]byte, 0, 8+len(rest))
	b = append(b, 1, 1, byte(op>>8), byte(op))
	b = binary.BigEndian.AppendUint32(b, uint32(requestID))
	b = append(b, rest...)
	return b
}

func minimalRequest(v Version, op OperationID, requestID int32) []byte {
	b := make([]byte, 0, 9)
	b = append(b, v.Major, v.Minor, byte(op>>8), byte(op))
	b = binary.BigEndian.AppendUint32(b, uint32(requestID))
	b = append(b, byte(DelimiterEndOfAttributes))
	return b
}

func sampleRequest() *Request {
	op := &Group{Tag: DelimiterOperation, Attributes: []Attribute{
		attr(TagCharset, "attributes-charset", []byte("utf-8")),
		attr(TagNaturalLanguage, "attributes-natural-language", []byte("en")),
		attr(TagURI, "printer-uri", []byte("ipp://harbour-house/ipp/print")),
		attr(TagNameWithoutLanguage, "job-name", []byte("Harbour House")),
		attr(TagInteger, "integer", be32(-42)),
		attr(TagBoolean, "boolean", []byte{1}),
		attr(TagEnum, "enum", be32(7)),
		attr(TagOctetString, "octet", []byte{0, 1, 2, 0xff}),
		attr(TagDateTime, "date", []byte{0x07, 0xEB, 1, 2, 3, 4, 5, 0, '+', 0, 0}),
		attr(TagResolution, "resolution", []byte{0, 0, 0, 0x64, 0, 0, 0, 0x64, 3}),
		attr(TagRangeOfInteger, "range", append(be32(1), be32(9)...)),
		attr(TagTextWithLanguage, "text-lang", langValue("en", "Hello")),
		attr(TagNameWithLanguage, "name-lang", langValue("en", "Harbour House")),
		attr(TagTextWithoutLanguage, "text", []byte("Hello")),
		attr(TagKeyword, "keyword", []byte("one-sided")),
		attr(TagURIScheme, "uri-scheme", []byte("ipp")),
		attr(TagMimeMediaType, "mime", []byte("application/pdf")),
		attr(TagMemberAttrName, "member", []byte("media-type")),
		attr(TagUnsupported, "oob-unsupported", []byte{}),
		attr(TagDefault, "oob-default", []byte{}),
		attr(TagUnknown, "oob-unknown", []byte{}),
		attr(TagNoValue, "oob-no-value", []byte{}),
		attr(ValueTag(0x7F), "extension", []byte{0xde, 0xad, 0xbe, 0xef}),
		attr(TagBegCollection, "media-col", collectionBody("media-type", TagKeyword, []byte("stationery"))),
	}}
	job := &Group{Tag: DelimiterJob, Attributes: []Attribute{
		attr(TagInteger, "copies", be32(20)),
		attr(TagKeyword, "sides", []byte("one-sided"), []byte("two-sided-long-edge")),
	}}
	printer := &Group{Tag: DelimiterPrinter, Attributes: []Attribute{
		attr(TagKeyword, "printer-state", []byte("idle")),
	}}
	unsupported := &Group{Tag: DelimiterUnsupported, Attributes: []Attribute{
		attr(TagNoValue, "not-supported", []byte{}),
	}}
	return &Request{
		Message: Message{
			Version:   Version{Major: 1, Minor: 1},
			RequestID: 42,
			Groups:    []*Group{op, job, printer, unsupported},
		},
		Operation: OpPrintJob,
	}
}

func decodeSampleRequest(t *testing.T) *Request {
	t.Helper()
	var buf bytes.Buffer
	if err := WriteRequest(&buf, sampleRequest()); err != nil {
		t.Fatalf("WriteRequest() error = %v", err)
	}
	req, _, err := ReadRequest(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("ReadRequest() error = %v", err)
	}
	return req
}

func checkMessageEqual(t *testing.T, want, got *Message) {
	t.Helper()
	if want.Version != got.Version {
		t.Errorf("version = %d.%d, want %d.%d", got.Version.Major, got.Version.Minor, want.Version.Major, want.Version.Minor)
	}
	if want.RequestID != got.RequestID {
		t.Errorf("request-id = %d, want %d", got.RequestID, want.RequestID)
	}
	if len(want.Groups) != len(got.Groups) {
		t.Fatalf("groups = %d, want %d", len(got.Groups), len(want.Groups))
	}
	for i := range want.Groups {
		wg, gg := want.Groups[i], got.Groups[i]
		if wg.Tag != gg.Tag {
			t.Errorf("group %d tag = 0x%02X, want 0x%02X", i, uint8(gg.Tag), uint8(wg.Tag))
		}
		if len(wg.Attributes) != len(gg.Attributes) {
			t.Fatalf("group %d attributes = %d, want %d", i, len(gg.Attributes), len(wg.Attributes))
		}
		for j := range wg.Attributes {
			wa, ga := &wg.Attributes[j], &gg.Attributes[j]
			if wa.Tag != ga.Tag {
				t.Errorf("group %d attribute %d tag = 0x%02X, want 0x%02X", i, j, uint8(ga.Tag), uint8(wa.Tag))
			}
			if wa.Name != ga.Name {
				t.Errorf("group %d attribute %d name = %q, want %q", i, j, ga.Name, wa.Name)
			}
			if len(wa.Values) != len(ga.Values) {
				t.Fatalf("group %d attribute %d values = %d, want %d", i, j, len(ga.Values), len(wa.Values))
			}
			for k := range wa.Values {
				if wa.tagAt(k) != ga.tagAt(k) {
					t.Errorf("group %d attribute %d value %d tag = 0x%02X, want 0x%02X", i, j, k, uint8(ga.tagAt(k)), uint8(wa.tagAt(k)))
				}
				if !bytes.Equal(wa.Values[k], ga.Values[k]) {
					t.Errorf("group %d attribute %d value %d differs", i, j, k)
				}
			}
		}
	}
}

func checkNoPanic(t *testing.T, what string, fn func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("%s panicked: %v", what, r)
		}
	}()
	fn()
}

func TestConstantsMatchRFC(t *testing.T) {
	ops := []struct {
		name string
		got  OperationID
		want OperationID
	}{
		{"Print-Job", OpPrintJob, 0x0002},
		{"Validate-Job", OpValidateJob, 0x0004},
		{"Create-Job", OpCreateJob, 0x0005},
		{"Send-Document", OpSendDocument, 0x0006},
		{"Cancel-Job", OpCancelJob, 0x0008},
		{"Get-Job-Attributes", OpGetJobAttributes, 0x0009},
		{"Get-Jobs", OpGetJobs, 0x000A},
		{"Get-Printer-Attributes", OpGetPrinterAttributes, 0x000B},
	}
	for _, c := range ops {
		if c.got != c.want {
			t.Errorf("%s operation = 0x%04X, want 0x%04X", c.name, uint16(c.got), uint16(c.want))
		}
	}

	statuses := []struct {
		name string
		got  StatusCode
		want StatusCode
	}{
		{"successful-ok", StatusSuccessfulOK, 0x0000},
		{"client-error-bad-request", StatusClientErrorBadRequest, 0x0400},
		{"client-error-not-authorized", StatusClientErrorNotAuthorized, 0x0403},
		{"client-error-not-possible", StatusClientErrorNotPossible, 0x0404},
		{"client-error-not-found", StatusClientErrorNotFound, 0x0406},
		{"client-error-request-entity-too-large", StatusClientErrorRequestEntityTooLarge, 0x0408},
		{"client-error-document-format-not-supported", StatusClientErrorDocumentFormatNotSupported, 0x040A},
		{"client-error-attributes-or-values-not-supported", StatusClientErrorAttributesOrValuesNotSupported, 0x040B},
		{"client-error-document-format-error", StatusClientErrorDocumentFormatError, 0x0411},
		{"server-error-internal-error", StatusServerErrorInternalError, 0x0500},
		{"server-error-operation-not-supported", StatusServerErrorOperationNotSupported, 0x0501},
		{"server-error-service-unavailable", StatusServerErrorServiceUnavailable, 0x0502},
		{"server-error-version-not-supported", StatusServerErrorVersionNotSupported, 0x0503},
		{"server-error-not-accepting-jobs", StatusServerErrorNotAcceptingJobs, 0x0506},
		{"server-error-busy", StatusServerErrorBusy, 0x0507},
		{"server-error-multiple-document-jobs-not-supported", StatusServerErrorMultipleDocumentJobsNotSupported, 0x0509},
	}
	for _, c := range statuses {
		if c.got != c.want {
			t.Errorf("%s status = 0x%04X, want 0x%04X", c.name, uint16(c.got), uint16(c.want))
		}
	}

	delims := []struct {
		name string
		got  DelimiterTag
		want DelimiterTag
	}{
		{"operation-attributes-tag", DelimiterOperation, 0x01},
		{"job-attributes-tag", DelimiterJob, 0x02},
		{"end-of-attributes-tag", DelimiterEndOfAttributes, 0x03},
		{"printer-attributes-tag", DelimiterPrinter, 0x04},
		{"unsupported-attributes-tag", DelimiterUnsupported, 0x05},
	}
	for _, c := range delims {
		if c.got != c.want {
			t.Errorf("%s = 0x%02X, want 0x%02X", c.name, uint8(c.got), uint8(c.want))
		}
	}

	tags := []struct {
		name string
		got  ValueTag
		want ValueTag
	}{
		{"unsupported", TagUnsupported, 0x10},
		{"default", TagDefault, 0x11},
		{"unknown", TagUnknown, 0x12},
		{"no-value", TagNoValue, 0x13},
		{"integer", TagInteger, 0x21},
		{"boolean", TagBoolean, 0x22},
		{"enum", TagEnum, 0x23},
		{"octetString", TagOctetString, 0x30},
		{"dateTime", TagDateTime, 0x31},
		{"resolution", TagResolution, 0x32},
		{"rangeOfInteger", TagRangeOfInteger, 0x33},
		{"begCollection", TagBegCollection, 0x34},
		{"textWithLanguage", TagTextWithLanguage, 0x35},
		{"nameWithLanguage", TagNameWithLanguage, 0x36},
		{"endCollection", TagEndCollection, 0x37},
		{"textWithoutLanguage", TagTextWithoutLanguage, 0x41},
		{"nameWithoutLanguage", TagNameWithoutLanguage, 0x42},
		{"keyword", TagKeyword, 0x44},
		{"uri", TagURI, 0x45},
		{"uriScheme", TagURIScheme, 0x46},
		{"charset", TagCharset, 0x47},
		{"naturalLanguage", TagNaturalLanguage, 0x48},
		{"mimeMediaType", TagMimeMediaType, 0x49},
		{"memberAttrName", TagMemberAttrName, 0x4A},
	}
	for _, c := range tags {
		if c.got != c.want {
			t.Errorf("%s tag = 0x%02X, want 0x%02X", c.name, uint8(c.got), uint8(c.want))
		}
	}

	for _, tag := range []ValueTag{TagUnsupported, TagDefault, TagUnknown, TagNoValue} {
		if !tag.IsOutOfBand() {
			t.Errorf("tag 0x%02X: IsOutOfBand() = false, want true", uint8(tag))
		}
	}
	for _, tag := range []ValueTag{ValueTag(0x0F), ValueTag(0x14), TagInteger, TagBegCollection} {
		if tag.IsOutOfBand() {
			t.Errorf("tag 0x%02X: IsOutOfBand() = true, want false", uint8(tag))
		}
	}
}

func TestVersionAcceptance(t *testing.T) {
	for _, v := range []Version{{1, 1}, {2, 0}, {1, 0}, {2, 5}} {
		wire := minimalRequest(v, OpPrintJob, 1)
		req, doc, err := ReadRequest(bytes.NewReader(wire))
		if err != nil {
			t.Fatalf("ReadRequest(%d.%d) error = %v", v.Major, v.Minor, err)
		}
		if req.Version != v {
			t.Errorf("ReadRequest(%d.%d) version = %d.%d", v.Major, v.Minor, req.Version.Major, req.Version.Minor)
		}
		if rest, err := io.ReadAll(doc); err != nil || len(rest) != 0 {
			t.Errorf("ReadRequest(%d.%d) document = %d bytes, err = %v, want empty", v.Major, v.Minor, len(rest), err)
		}
	}
	for _, v := range []Version{{0, 0}, {0, 1}, {1, 128}, {128, 0}} {
		wire := minimalRequest(v, OpPrintJob, 1)
		_, _, err := ReadRequest(bytes.NewReader(wire))
		if !errors.Is(err, ErrUnsupportedVersion) {
			t.Errorf("ReadRequest(%d.%d) error = %v, want ErrUnsupportedVersion", v.Major, v.Minor, err)
		}
	}
}

func TestRequestIDValidation(t *testing.T) {
	for _, id := range []int32{1, 42, 0x7FFFFFFF} {
		wire := minimalRequest(Version{1, 1}, OpPrintJob, id)
		req, _, err := ReadRequest(bytes.NewReader(wire))
		if err != nil {
			t.Fatalf("request-id %d: error = %v", id, err)
		}
		if req.RequestID != id {
			t.Errorf("request-id = %d, want %d", req.RequestID, id)
		}
	}
	for _, id := range []int32{0, -1, -2147483648} {
		wire := minimalRequest(Version{1, 1}, OpPrintJob, id)
		_, _, err := ReadRequest(bytes.NewReader(wire))
		if !errors.Is(err, ErrInvalidRequestID) {
			t.Errorf("request-id %d: error = %v, want ErrInvalidRequestID", id, err)
		}
		_, _, err = ReadResponse(bytes.NewReader(wire))
		if !errors.Is(err, ErrInvalidRequestID) {
			t.Errorf("response request-id %d: error = %v, want ErrInvalidRequestID", id, err)
		}
	}
}

func TestRoundTripRequestEveryValueType(t *testing.T) {
	want := sampleRequest()
	var buf bytes.Buffer
	if err := WriteRequest(&buf, want); err != nil {
		t.Fatalf("WriteRequest() error = %v", err)
	}
	encoded := append([]byte(nil), buf.Bytes()...)
	got, doc, err := ReadRequest(bytes.NewReader(encoded))
	if err != nil {
		t.Fatalf("ReadRequest() error = %v", err)
	}
	if rest, err := io.ReadAll(doc); err != nil || len(rest) != 0 {
		t.Fatalf("ReadRequest() document = %d bytes, err = %v, want empty", len(rest), err)
	}
	checkMessageEqual(t, &want.Message, &got.Message)
	if got.Operation != want.Operation {
		t.Errorf("operation = 0x%04X, want 0x%04X", uint16(got.Operation), uint16(want.Operation))
	}
	var again bytes.Buffer
	if err := WriteRequest(&again, got); err != nil {
		t.Fatalf("WriteRequest(decoded) error = %v", err)
	}
	if !bytes.Equal(encoded, again.Bytes()) {
		t.Errorf("re-encoded request differs from original (%d bytes vs %d bytes)", again.Len(), len(encoded))
	}
}

func TestRoundTripResponse(t *testing.T) {
	want := &Response{
		Message: Message{
			Version:   Version{Major: 2, Minor: 0},
			RequestID: 99,
			Groups:    sampleRequest().Groups,
		},
		Status: StatusServerErrorBusy,
	}
	var buf bytes.Buffer
	if err := WriteResponse(&buf, want); err != nil {
		t.Fatalf("WriteResponse() error = %v", err)
	}
	encoded := append([]byte(nil), buf.Bytes()...)
	got, doc, err := ReadResponse(bytes.NewReader(encoded))
	if err != nil {
		t.Fatalf("ReadResponse() error = %v", err)
	}
	if rest, err := io.ReadAll(doc); err != nil || len(rest) != 0 {
		t.Fatalf("ReadResponse() document = %d bytes, err = %v, want empty", len(rest), err)
	}
	checkMessageEqual(t, &want.Message, &got.Message)
	if got.Status != want.Status {
		t.Errorf("status = 0x%04X, want 0x%04X", uint16(got.Status), uint16(want.Status))
	}
	var again bytes.Buffer
	if err := WriteResponse(&again, got); err != nil {
		t.Fatalf("WriteResponse(decoded) error = %v", err)
	}
	if !bytes.Equal(encoded, again.Bytes()) {
		t.Errorf("re-encoded response differs from original (%d bytes vs %d bytes)", again.Len(), len(encoded))
	}
}

func TestWireHeaderAndAdditionalValues(t *testing.T) {
	req := &Request{
		Message: Message{
			Version:   Version{Major: 1, Minor: 1},
			RequestID: 1,
			Groups: []*Group{{
				Tag: DelimiterJob,
				Attributes: []Attribute{
					attr(TagKeyword, "sides", []byte("a"), []byte("bb")),
				},
			}},
		},
		Operation: OpPrintJob,
	}
	var buf bytes.Buffer
	if err := WriteRequest(&buf, req); err != nil {
		t.Fatalf("WriteRequest() error = %v", err)
	}
	want := []byte{
		0x01, 0x01, 0x00, 0x02, 0x00, 0x00, 0x00, 0x01,
		0x02,
		0x44, 0x00, 0x05, 's', 'i', 'd', 'e', 's', 0x00, 0x01, 'a',
		0x44, 0x00, 0x00, 0x00, 0x02, 'b', 'b',
		0x03,
	}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Errorf("request wire = %x, want %x", buf.Bytes(), want)
	}

	var rbuf bytes.Buffer
	resp := &Response{
		Message: Message{Version: Version{Major: 2, Minor: 0}, RequestID: 7},
		Status:  StatusClientErrorBadRequest,
	}
	if err := WriteResponse(&rbuf, resp); err != nil {
		t.Fatalf("WriteResponse() error = %v", err)
	}
	wantResp := []byte{0x02, 0x00, 0x04, 0x00, 0x00, 0x00, 0x00, 0x07, 0x03}
	if !bytes.Equal(rbuf.Bytes(), wantResp) {
		t.Errorf("response wire = %x, want %x", rbuf.Bytes(), wantResp)
	}
	got, _, err := ReadResponse(bytes.NewReader(wantResp))
	if err != nil {
		t.Fatalf("ReadResponse() error = %v", err)
	}
	if got.Version != resp.Version || got.Status != resp.Status || got.RequestID != resp.RequestID {
		t.Errorf("ReadResponse() = version %d.%d status 0x%04X id %d, want %d.%d 0x%04X %d",
			got.Version.Major, got.Version.Minor, uint16(got.Status), got.RequestID,
			resp.Version.Major, resp.Version.Minor, uint16(resp.Status), resp.RequestID)
	}
}

func TestRFC8010PrintJobLayout(t *testing.T) {
	// Byte layout of the Print-Job request in RFC 8010 appendix A.1, with
	// placeholder sample values. Built by hand so it does not depend on the
	// encoder.
	wire := []byte{0x01, 0x01, 0x00, 0x02, 0x00, 0x00, 0x00, 0x01, 0x01}
	add := func(tag byte, name string, value ...byte) {
		wire = append(wire, tag, 0, byte(len(name)))
		wire = append(wire, name...)
		wire = append(wire, byte(len(value)>>8), byte(len(value)))
		wire = append(wire, value...)
	}
	add(0x47, "attributes-charset", []byte("utf-8")...)
	add(0x48, "attributes-natural-language", []byte("en-us")...)
	add(0x45, "printer-uri", []byte("ipp://harbour-house/ipp/print")...)
	add(0x42, "job-name", []byte("Harbour House")...)
	add(0x22, "ipp-attribute-fidelity", 0x01)
	wire = append(wire, 0x02)
	add(0x21, "copies", 0x00, 0x00, 0x00, 0x14)
	add(0x44, "sides", []byte("two-sided-long-edge")...)
	wire = append(wire, 0x03)
	doc := []byte("%PDF-1.7 synthetic")
	wire = append(wire, doc...)

	req, rest, err := ReadRequest(bytes.NewReader(wire))
	if err != nil {
		t.Fatalf("ReadRequest() error = %v", err)
	}
	if req.Version != (Version{1, 1}) || req.Operation != OpPrintJob || req.RequestID != 1 {
		t.Errorf("header = version %d.%d op 0x%04X id %d, want 1.1 Print-Job 1",
			req.Version.Major, req.Version.Minor, uint16(req.Operation), req.RequestID)
	}
	op := req.Group(DelimiterOperation)
	if op == nil {
		t.Fatal("operation group is nil")
	}
	if got, ok := op.Charset("attributes-charset"); !ok || got != "utf-8" {
		t.Errorf("Charset(attributes-charset) = (%q, %v), want (utf-8, true)", got, ok)
	}
	if got, ok := op.StringValue("attributes-natural-language"); !ok || got != "en-us" {
		t.Errorf("StringValue(attributes-natural-language) = (%q, %v), want (en-us, true)", got, ok)
	}
	if got, ok := op.URI("printer-uri"); !ok || got != "ipp://harbour-house/ipp/print" {
		t.Errorf("URI(printer-uri) = (%q, %v), want (ipp://harbour-house/ipp/print, true)", got, ok)
	}
	if got, ok := op.Text("job-name"); !ok || got != "Harbour House" {
		t.Errorf("Text(job-name) = (%q, %v), want (Harbour House, true)", got, ok)
	}
	if got, ok := op.Bool("ipp-attribute-fidelity"); !ok || !got {
		t.Errorf("Bool(ipp-attribute-fidelity) = (%v, %v), want (true, true)", got, ok)
	}
	job := req.Group(DelimiterJob)
	if job == nil {
		t.Fatal("job group is nil")
	}
	if got, ok := job.Int("copies"); !ok || got != 20 {
		t.Errorf("Int(copies) = (%d, %v), want (20, true)", got, ok)
	}
	if got, ok := job.Keyword("sides"); !ok || got != "two-sided-long-edge" {
		t.Errorf("Keyword(sides) = (%q, %v), want (two-sided-long-edge, true)", got, ok)
	}
	remaining, err := io.ReadAll(rest)
	if err != nil {
		t.Fatalf("reading document error = %v", err)
	}
	if !bytes.Equal(remaining, doc) {
		t.Errorf("document = %q, want %q", remaining, doc)
	}
}

func TestMultiValueAccessors(t *testing.T) {
	a := attr(TagInteger, "n", be32(1), be32(-2), be32(300))
	if got, ok := a.Ints(); !ok || !reflect.DeepEqual(got, []int{1, -2, 300}) {
		t.Errorf("Ints() = (%v, %v), want ([1 -2 300], true)", got, ok)
	}
	if got, ok := a.Int(); !ok || got != 1 {
		t.Errorf("Int() = (%d, %v), want (1, true)", got, ok)
	}
	if _, ok := a.Strings(); ok {
		t.Error("Strings() on integer = true, want false")
	}
	if _, ok := a.Enums(); ok {
		t.Error("Enums() on integer = true, want false")
	}

	e := attr(TagEnum, "e", be32(3), be32(4))
	if got, ok := e.Enums(); !ok || !reflect.DeepEqual(got, []int{3, 4}) {
		t.Errorf("Enums() = (%v, %v), want ([3 4], true)", got, ok)
	}
	if got, ok := e.Enum(); !ok || got != 3 {
		t.Errorf("Enum() = (%d, %v), want (3, true)", got, ok)
	}
	if _, ok := e.Ints(); ok {
		t.Error("Ints() on enum = true, want false")
	}

	s := attr(TagKeyword, "sides", []byte("one"), []byte("two"))
	if got, ok := s.Strings(); !ok || !reflect.DeepEqual(got, []string{"one", "two"}) {
		t.Errorf("Strings() = (%v, %v), want ([one two], true)", got, ok)
	}

	b := attr(TagBoolean, "b", []byte{0}, []byte{1})
	if got, ok := b.Bools(); !ok || !reflect.DeepEqual(got, []bool{false, true}) {
		t.Errorf("Bools() = (%v, %v), want ([false true], true)", got, ok)
	}
	bad := attr(TagBoolean, "bad", []byte{2})
	if _, ok := bad.Bool(); ok {
		t.Error("Bool() on byte 2 = true, want false")
	}
	if _, ok := bad.Bools(); ok {
		t.Error("Bools() on byte 2 = true, want false")
	}
}

func TestAccessors(t *testing.T) {
	req := decodeSampleRequest(t)
	op := req.Group(DelimiterOperation)
	if op == nil {
		t.Fatal("operation group is nil")
	}
	if !op.Has("integer") {
		t.Error("Has(integer) = false, want true")
	}
	if op.Has("missing") {
		t.Error("Has(missing) = true, want false")
	}
	if op.Get("missing") != nil {
		t.Error("Get(missing) != nil, want nil")
	}
	if req.Group(DelimiterJob) == nil {
		t.Error("job group is nil")
	}
	if req.Group(DelimiterEndOfAttributes) != nil {
		t.Error("Group(end-of-attributes) != nil, want nil")
	}

	if got, ok := op.Int("integer"); !ok || got != -42 {
		t.Errorf("Int(integer) = (%d, %v), want (-42, true)", got, ok)
	}
	if _, ok := op.Int("enum"); ok {
		t.Error("Int(enum) = true, want false")
	}
	if got, ok := op.Enum("enum"); !ok || got != 7 {
		t.Errorf("Enum(enum) = (%d, %v), want (7, true)", got, ok)
	}
	if got, ok := op.Bool("boolean"); !ok || !got {
		t.Errorf("Bool(boolean) = (%v, %v), want (true, true)", got, ok)
	}
	if _, ok := op.Bool("integer"); ok {
		t.Error("Bool(integer) = true, want false")
	}
	if got, ok := op.StringValue("keyword"); !ok || got != "one-sided" {
		t.Errorf("String(keyword) = (%q, %v), want (one-sided, true)", got, ok)
	}
	if got, ok := op.Keyword("keyword"); !ok || got != "one-sided" {
		t.Errorf("Keyword(keyword) = (%q, %v), want (one-sided, true)", got, ok)
	}
	if _, ok := op.Keyword("text"); ok {
		t.Error("Keyword(text) = true, want false")
	}
	if got, ok := op.Text("text"); !ok || got != "Hello" {
		t.Errorf("Text(text) = (%q, %v), want (Hello, true)", got, ok)
	}
	if got, ok := op.StringValue("text"); !ok || got != "Hello" {
		t.Errorf("String(text) = (%q, %v), want (Hello, true)", got, ok)
	}
	if got, ok := op.StringValue("text-lang"); !ok || got != "Hello" {
		t.Errorf("String(text-lang) = (%q, %v), want (Hello, true)", got, ok)
	}
	if got, ok := op.Text("text-lang"); !ok || got != "Hello" {
		t.Errorf("Text(text-lang) = (%q, %v), want (Hello, true)", got, ok)
	}
	if got, ok := op.Text("name-lang"); !ok || got != "Harbour House" {
		t.Errorf("Text(name-lang) = (%q, %v), want (Harbour House, true)", got, ok)
	}
	if _, ok := op.Text("keyword"); ok {
		t.Error("Text(keyword) = true, want false")
	}
	if got, ok := op.URI("printer-uri"); !ok || got != "ipp://harbour-house/ipp/print" {
		t.Errorf("URI(printer-uri) = (%q, %v), want (ipp://harbour-house/ipp/print, true)", got, ok)
	}
	if got, ok := op.URIScheme("uri-scheme"); !ok || got != "ipp" {
		t.Errorf("URIScheme(uri-scheme) = (%q, %v), want (ipp, true)", got, ok)
	}
	if got, ok := op.MimeMediaType("mime"); !ok || got != "application/pdf" {
		t.Errorf("MimeMediaType(mime) = (%q, %v), want (application/pdf, true)", got, ok)
	}
	if got, ok := op.Charset("attributes-charset"); !ok || got != "utf-8" {
		t.Errorf("Charset(attributes-charset) = (%q, %v), want (utf-8, true)", got, ok)
	}
	if got, ok := op.Bytes("octet"); !ok || !bytes.Equal(got, []byte{0, 1, 2, 0xff}) {
		t.Errorf("Bytes(octet) = (%v, %v), want ([0 1 2 255], true)", got, ok)
	}
	if _, ok := op.StringValue("octet"); ok {
		t.Error("String(octet) = true, want false")
	}
	if got := op.Get("octet").Raw(); !bytes.Equal(got, []byte{0, 1, 2, 0xff}) {
		t.Errorf("Raw(octet) = %v, want [0 1 2 255]", got)
	}

	oob := op.Get("oob-unsupported")
	if oob == nil {
		t.Fatal("oob-unsupported attribute is nil")
	}
	if !oob.OutOfBand() {
		t.Error("OutOfBand() = false, want true")
	}
	if len(oob.Raw()) != 0 {
		t.Errorf("Raw(oob-unsupported) = %d bytes, want 0", len(oob.Raw()))
	}
	if _, ok := oob.StringValue(); ok {
		t.Error("String(oob-unsupported) = true, want false")
	}

	ext := op.Get("extension")
	if ext == nil {
		t.Fatal("extension attribute is nil")
	}
	if got := ext.Raw(); !bytes.Equal(got, []byte{0xde, 0xad, 0xbe, 0xef}) {
		t.Errorf("Raw(extension) = %x, want deadbeef", got)
	}
	if _, ok := ext.StringValue(); ok {
		t.Error("String(extension) = true, want false")
	}

	col := op.Get("media-col")
	if col == nil {
		t.Fatal("media-col attribute is nil")
	}
	if col.Tag != TagBegCollection {
		t.Errorf("media-col tag = 0x%02X, want 0x%02X", uint8(col.Tag), uint8(TagBegCollection))
	}
	wantBody := collectionBody("media-type", TagKeyword, []byte("stationery"))
	if !bytes.Equal(col.Raw(), wantBody) {
		t.Errorf("Raw(media-col) differs from encoded collection body")
	}

	job := req.Group(DelimiterJob)
	if got, ok := job.Strings("sides"); !ok || !reflect.DeepEqual(got, []string{"one-sided", "two-sided-long-edge"}) {
		t.Errorf("Strings(sides) = (%v, %v), want ([one-sided two-sided-long-edge], true)", got, ok)
	}
	if got, ok := job.Int("copies"); !ok || got != 20 {
		t.Errorf("Int(copies) = (%d, %v), want (20, true)", got, ok)
	}
	if got, ok := job.Ints("copies"); !ok || !reflect.DeepEqual(got, []int{20}) {
		t.Errorf("Ints(copies) = (%v, %v), want ([20], true)", got, ok)
	}
	if _, ok := job.Bools("copies"); ok {
		t.Error("Bools(copies) = true, want false")
	}

	unsup := req.Group(DelimiterUnsupported)
	if unsup == nil || !unsup.Has("not-supported") {
		t.Fatal("unsupported group is missing not-supported")
	}
	if !unsup.Get("not-supported").OutOfBand() {
		t.Error("not-supported OutOfBand() = false, want true")
	}

	badLang := &Attribute{Tag: TagTextWithLanguage, Name: "x", Values: [][]byte{{0x00, 0x05, 'e', 'n'}}}
	if _, ok := badLang.Text(); ok {
		t.Error("Text() on short language value = true, want false")
	}
	badLang2 := &Attribute{Tag: TagNameWithLanguage, Name: "x", Values: [][]byte{{0x00, 0x02, 'e', 'n', 0x00, 0x05, 'h'}}}
	if _, ok := badLang2.StringValue(); ok {
		t.Error("String() on short text part = true, want false")
	}
}

func TestUnknownTagSkipped(t *testing.T) {
	wire := wireRequest(OpPrintJob, 1,
		byte(DelimiterOperation),
		0x5A, 0x00, 0x06, 'f', 'u', 't', 'u', 'r', 'e', 0x00, 0x03, 'x', 'y', 'z',
		byte(TagKeyword), 0x00, 0x05, 'a', 'f', 't', 'e', 'r', 0x00, 0x02, 'o', 'k',
		byte(DelimiterEndOfAttributes),
	)
	req, _, err := ReadRequest(bytes.NewReader(wire))
	if err != nil {
		t.Fatalf("ReadRequest() error = %v", err)
	}
	op := req.Group(DelimiterOperation)
	if op == nil || len(op.Attributes) != 2 {
		t.Fatalf("operation attributes = %v, want 2 attributes", op)
	}
	first := &op.Attributes[0]
	if first.Tag != ValueTag(0x5A) || first.Name != "future" || !bytes.Equal(first.Raw(), []byte("xyz")) {
		t.Errorf("unknown attribute = tag 0x%02X name %q raw %q, want 0x5A future xyz", uint8(first.Tag), first.Name, first.Raw())
	}
	if _, ok := first.StringValue(); ok {
		t.Error("String() on unknown tag = true, want false")
	}
	if got, ok := op.Keyword("after"); !ok || got != "ok" {
		t.Errorf("Keyword(after) = (%q, %v), want (ok, true)", got, ok)
	}
}

func buildCollectionRequest(body []byte) []byte {
	b := wireRequest(OpPrintJob, 1,
		byte(DelimiterJob),
		byte(TagBegCollection), 0x00, 0x01, 'c', 0x00, 0x00,
	)
	b = append(b, body...)
	b = append(b, byte(DelimiterEndOfAttributes))
	return b
}

func TestCollectionsOpaque(t *testing.T) {
	body := collectionBody("media-type", TagKeyword, []byte("stationery"))
	wire := wireRequest(OpPrintJob, 1,
		byte(DelimiterJob),
		byte(TagBegCollection), 0x00, 0x09, 'm', 'e', 'd', 'i', 'a', '-', 'c', 'o', 'l', 0x00, 0x00,
	)
	wire = append(wire, body...)
	wire = append(wire,
		byte(TagKeyword), 0x00, 0x05, 'a', 'f', 't', 'e', 'r', 0x00, 0x02, 'o', 'k',
		byte(DelimiterEndOfAttributes),
	)
	req, _, err := ReadRequest(bytes.NewReader(wire))
	if err != nil {
		t.Fatalf("ReadRequest() error = %v", err)
	}
	job := req.Group(DelimiterJob)
	if job == nil || len(job.Attributes) != 2 {
		t.Fatalf("job attributes = %v, want 2 attributes", job)
	}
	col := &job.Attributes[0]
	if col.Tag != TagBegCollection || col.Name != "media-col" {
		t.Errorf("collection = tag 0x%02X name %q, want begCollection media-col", uint8(col.Tag), col.Name)
	}
	if !bytes.Equal(col.Raw(), body) {
		t.Errorf("collection raw body differs from encoded body")
	}
	if got, ok := job.Keyword("after"); !ok || got != "ok" {
		t.Errorf("Keyword(after) = (%q, %v), want (ok, true)", got, ok)
	}

	inner := collectionBody("inner", TagInteger, be32(3))
	nested := collectionBodyWithNested("outer", inner)
	req, _, err = ReadRequest(bytes.NewReader(buildCollectionRequest(nested)))
	if err != nil {
		t.Fatalf("ReadRequest(nested collection) error = %v", err)
	}
	if got := req.Group(DelimiterJob).Attributes[0].Raw(); !bytes.Equal(got, nested) {
		t.Errorf("nested collection raw body differs from encoded body")
	}

	unclosed := wireRequest(OpPrintJob, 1,
		byte(DelimiterJob),
		byte(TagBegCollection), 0x00, 0x01, 'c', 0x00, 0x00,
		byte(TagMemberAttrName), 0x00, 0x00, 0x00, 0x01, 'x',
		byte(DelimiterEndOfAttributes),
	)
	if _, _, err := ReadRequest(bytes.NewReader(unclosed)); err == nil {
		t.Error("ReadRequest(unclosed collection) error = nil, want error")
	}

	if _, _, err := ReadRequest(bytes.NewReader(buildCollectionRequest(nestedCollections(MaxCollectionDepth - 1)))); err != nil {
		t.Errorf("ReadRequest(max depth collection) error = %v, want nil", err)
	}
	if _, _, err := ReadRequest(bytes.NewReader(buildCollectionRequest(nestedCollections(MaxCollectionDepth)))); !errors.Is(err, ErrCollectionTooDeep) {
		t.Errorf("ReadRequest(too deep collection) error = %v, want ErrCollectionTooDeep", err)
	}
}

func TestMultiValuedCollections(t *testing.T) {
	body1 := collectionBody("media-type", TagKeyword, []byte("stationery"))
	body2 := collectionBody("media-type", TagKeyword, []byte("envelope"))
	wire := wireRequest(OpPrintJob, 1,
		byte(DelimiterJob),
		byte(TagBegCollection), 0x00, 18,
		'm', 'e', 'd', 'i', 'a', '-', 'c', 'o', 'l', '-', 'd', 'a', 't', 'a', 'b', 'a', 's', 'e',
		0x00, 0x00,
	)
	wire = append(wire, body1...)
	// Additional collection value: begCollection, name-length 0, value-length 0.
	wire = append(wire, byte(TagBegCollection), 0x00, 0x00, 0x00, 0x00)
	wire = append(wire, body2...)
	wire = append(wire, byte(DelimiterEndOfAttributes))

	req, _, err := ReadRequest(bytes.NewReader(wire))
	if err != nil {
		t.Fatalf("ReadRequest() error = %v", err)
	}
	job := req.Group(DelimiterJob)
	if job == nil || len(job.Attributes) != 1 {
		t.Fatalf("job attributes = %v, want 1 attribute", job)
	}
	col := &job.Attributes[0]
	if col.Tag != TagBegCollection || col.Name != "media-col-database" {
		t.Errorf("collection = tag 0x%02X name %q, want begCollection media-col-database", uint8(col.Tag), col.Name)
	}
	if len(col.Values) != 2 {
		t.Fatalf("collection values = %d, want 2", len(col.Values))
	}
	if !bytes.Equal(col.Values[0], body1) || !bytes.Equal(col.Values[1], body2) {
		t.Error("collection bodies differ from wire")
	}
	for i := range col.Values {
		if col.tagAt(i) != TagBegCollection {
			t.Errorf("value %d tag = 0x%02X, want begCollection", i, uint8(col.tagAt(i)))
		}
	}
	var buf bytes.Buffer
	if err := WriteRequest(&buf, req); err != nil {
		t.Fatalf("WriteRequest() error = %v", err)
	}
	if !bytes.Equal(buf.Bytes(), wire) {
		t.Errorf("re-encoded multi-valued collection differs from original wire")
	}

	// The encoder accepts a hand-built multi-valued collection attribute.
	built := &Request{
		Message: Message{
			Version:   Version{1, 1},
			RequestID: 1,
			Groups: []*Group{{
				Tag: DelimiterJob,
				Attributes: []Attribute{
					attr(TagBegCollection, "media-col-database", body1, body2),
				},
			}},
		},
		Operation: OpPrintJob,
	}
	buf.Reset()
	if err := WriteRequest(&buf, built); err != nil {
		t.Fatalf("WriteRequest(built) error = %v", err)
	}
	if !bytes.Equal(buf.Bytes(), wire) {
		t.Errorf("encoded multi-valued collection = %x, want %x", buf.Bytes(), wire)
	}
}

func TestMixedValueTagsRoundTrip(t *testing.T) {
	wire := wireRequest(OpPrintJob, 1,
		byte(DelimiterJob),
		byte(TagKeyword), 0x00, 15,
		'm', 'e', 'd', 'i', 'a', '-', 's', 'u', 'p', 'p', 'o', 'r', 't', 'e', 'd',
		0x00, 0x09, 'o', 'n', 'e', '-', 's', 'i', 'd', 'e', 'd',
		byte(TagNameWithoutLanguage), 0x00, 0x00, 0x00, 0x0d,
		'H', 'a', 'r', 'b', 'o', 'u', 'r', ' ', 'H', 'o', 'u', 's', 'e',
		byte(TagInteger), 0x00, 19,
		'n', 'u', 'm', 'b', 'e', 'r', '-', 'u', 'p', '-', 's', 'u', 'p', 'p', 'o', 'r', 't', 'e', 'd',
		0x00, 0x04, 0x00, 0x00, 0x00, 0x02,
		byte(TagRangeOfInteger), 0x00, 0x00, 0x00, 0x08,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x04,
		byte(DelimiterEndOfAttributes),
	)

	req, _, err := ReadRequest(bytes.NewReader(wire))
	if err != nil {
		t.Fatalf("ReadRequest() error = %v", err)
	}
	job := req.Group(DelimiterJob)
	if job == nil || len(job.Attributes) != 2 {
		t.Fatalf("job attributes = %v, want 2 attributes", job)
	}

	media := job.Get("media-supported")
	if media == nil {
		t.Fatal("media-supported attribute is nil")
	}
	if media.Tag != TagKeyword || len(media.Values) != 2 {
		t.Fatalf("media-supported = tag 0x%02X values %d, want keyword with 2 values", uint8(media.Tag), len(media.Values))
	}
	if media.tagAt(0) != TagKeyword || media.tagAt(1) != TagNameWithoutLanguage {
		t.Errorf("media-supported value tags = [0x%02X 0x%02X], want [keyword nameWithoutLanguage]",
			uint8(media.tagAt(0)), uint8(media.tagAt(1)))
	}
	if got, ok := media.Strings(); !ok || !reflect.DeepEqual(got, []string{"one-sided", "Harbour House"}) {
		t.Errorf("Strings(media-supported) = (%v, %v), want ([one-sided Harbour House], true)", got, ok)
	}
	if got, ok := media.Keyword(); !ok || got != "one-sided" {
		t.Errorf("Keyword(media-supported) = (%q, %v), want (one-sided, true)", got, ok)
	}
	// Text skips the keyword value and returns the name value.
	if got, ok := media.Text(); !ok || got != "Harbour House" {
		t.Errorf("Text(media-supported) = (%q, %v), want (Harbour House, true)", got, ok)
	}

	numberUp := job.Get("number-up-supported")
	if numberUp == nil {
		t.Fatal("number-up-supported attribute is nil")
	}
	if numberUp.Tag != TagInteger || len(numberUp.Values) != 2 {
		t.Fatalf("number-up-supported = tag 0x%02X values %d, want integer with 2 values", uint8(numberUp.Tag), len(numberUp.Values))
	}
	if numberUp.tagAt(0) != TagInteger || numberUp.tagAt(1) != TagRangeOfInteger {
		t.Errorf("number-up-supported value tags = [0x%02X 0x%02X], want [integer rangeOfInteger]",
			uint8(numberUp.tagAt(0)), uint8(numberUp.tagAt(1)))
	}
	// Ints skips the rangeOfInteger value.
	if got, ok := numberUp.Ints(); !ok || !reflect.DeepEqual(got, []int{2}) {
		t.Errorf("Ints(number-up-supported) = (%v, %v), want ([2], true)", got, ok)
	}
	if got, ok := numberUp.Int(); !ok || got != 2 {
		t.Errorf("Int(number-up-supported) = (%d, %v), want (2, true)", got, ok)
	}
	if _, ok := numberUp.Enums(); ok {
		t.Error("Enums(number-up-supported) = true, want false")
	}
	if _, ok := numberUp.Strings(); ok {
		t.Error("Strings(number-up-supported) = true, want false")
	}

	var buf bytes.Buffer
	if err := WriteRequest(&buf, req); err != nil {
		t.Fatalf("WriteRequest(decoded) error = %v", err)
	}
	if !bytes.Equal(buf.Bytes(), wire) {
		t.Errorf("re-encoded mixed-tag request differs from original wire")
	}

	// Hand-built attributes with per-value tags encode the same wire.
	built := &Request{
		Message: Message{
			Version:   Version{1, 1},
			RequestID: 1,
			Groups: []*Group{{
				Tag: DelimiterJob,
				Attributes: []Attribute{
					{
						Tag:       TagKeyword,
						Name:      "media-supported",
						Values:    [][]byte{[]byte("one-sided"), []byte("Harbour House")},
						ValueTags: []ValueTag{TagKeyword, TagNameWithoutLanguage},
					},
					{
						Tag:       TagInteger,
						Name:      "number-up-supported",
						Values:    [][]byte{be32(2), append(be32(1), be32(4)...)},
						ValueTags: []ValueTag{TagInteger, TagRangeOfInteger},
					},
				},
			}},
		},
		Operation: OpPrintJob,
	}
	buf.Reset()
	if err := WriteRequest(&buf, built); err != nil {
		t.Fatalf("WriteRequest(built) error = %v", err)
	}
	if !bytes.Equal(buf.Bytes(), wire) {
		t.Errorf("encoded mixed-tag request differs from expected wire")
	}
}

func TestAdditionalValuesCountLimit(t *testing.T) {
	wire := wireRequest(OpPrintJob, 1,
		byte(DelimiterOperation),
		byte(TagNoValue), 0x00, 0x01, 'a', 0x00, 0x00,
	)
	additional := []byte{byte(TagNoValue), 0x00, 0x00, 0x00, 0x00}
	for i := 0; i < MaxAttributes; i++ {
		wire = append(wire, additional...)
	}
	wire = append(wire, byte(DelimiterEndOfAttributes))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _, err := ReadRequest(bytes.NewReader(wire))
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrTooManyAttributes) {
		t.Fatalf("ReadRequest() error = %v, want ErrTooManyAttributes", err)
	}
	const maxAlloc = 4 << 20
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > maxAlloc {
		t.Errorf("ReadRequest() allocated %d bytes for %d additional values, want at most %d", allocated, MaxAttributes, maxAlloc)
	}

	values := make([][]byte, MaxAttributes+1)
	for i := range values {
		values[i] = []byte{}
	}
	req := &Request{Message: Message{
		Version: Version{1, 1}, RequestID: 1,
		Groups: []*Group{{
			Tag:        DelimiterOperation,
			Attributes: []Attribute{{Tag: TagNoValue, Name: "a", Values: values}},
		}},
	}}
	var buf bytes.Buffer
	if err := WriteRequest(&buf, req); !errors.Is(err, ErrTooManyAttributes) {
		t.Errorf("WriteRequest() error = %v, want ErrTooManyAttributes", err)
	}
}

func TestWriteHeaderValidation(t *testing.T) {
	req := func(v Version, id int32) *Request {
		return &Request{
			Message: Message{
				Version: v, RequestID: id,
				Groups: []*Group{{
					Tag:        DelimiterOperation,
					Attributes: []Attribute{attr(TagKeyword, "a", []byte("x"))},
				}},
			},
			Operation: OpPrintJob,
		}
	}
	for _, v := range []Version{{0, 0}, {0, 1}, {1, 128}, {128, 0}} {
		var buf bytes.Buffer
		err := WriteRequest(&buf, req(v, 1))
		if !errors.Is(err, ErrUnsupportedVersion) {
			t.Errorf("WriteRequest(%d.%d) error = %v, want ErrUnsupportedVersion", v.Major, v.Minor, err)
		}
		if buf.Len() != 0 {
			t.Errorf("WriteRequest(%d.%d) wrote %d bytes on error, want 0", v.Major, v.Minor, buf.Len())
		}
		buf.Reset()
		err = WriteResponse(&buf, &Response{
			Message: Message{Version: v, RequestID: 1, Groups: req(v, 1).Groups},
			Status:  StatusSuccessfulOK,
		})
		if !errors.Is(err, ErrUnsupportedVersion) {
			t.Errorf("WriteResponse(%d.%d) error = %v, want ErrUnsupportedVersion", v.Major, v.Minor, err)
		}
	}
	for _, id := range []int32{0, -1, -2147483648} {
		var buf bytes.Buffer
		err := WriteRequest(&buf, req(Version{1, 1}, id))
		if !errors.Is(err, ErrInvalidRequestID) {
			t.Errorf("WriteRequest(id %d) error = %v, want ErrInvalidRequestID", id, err)
		}
		if buf.Len() != 0 {
			t.Errorf("WriteRequest(id %d) wrote %d bytes on error, want 0", id, buf.Len())
		}
		buf.Reset()
		err = WriteResponse(&buf, &Response{
			Message: Message{Version: Version{1, 1}, RequestID: id, Groups: req(Version{1, 1}, id).Groups},
			Status:  StatusSuccessfulOK,
		})
		if !errors.Is(err, ErrInvalidRequestID) {
			t.Errorf("WriteResponse(id %d) error = %v, want ErrInvalidRequestID", id, err)
		}
	}
}

func TestDuplicateAttributeNamesAcrossGroups(t *testing.T) {
	wire := wireRequest(OpPrintJob, 1,
		byte(DelimiterOperation),
		byte(TagKeyword), 0x00, 0x01, 'a', 0x00, 0x01, 'x',
		byte(DelimiterJob),
		byte(TagKeyword), 0x00, 0x01, 'a', 0x00, 0x01, 'y',
		byte(DelimiterEndOfAttributes),
	)
	req, _, err := ReadRequest(bytes.NewReader(wire))
	if err != nil {
		t.Fatalf("ReadRequest() error = %v", err)
	}
	if got, ok := req.Group(DelimiterOperation).Keyword("a"); !ok || got != "x" {
		t.Errorf("operation Keyword(a) = (%q, %v), want (x, true)", got, ok)
	}
	if got, ok := req.Group(DelimiterJob).Keyword("a"); !ok || got != "y" {
		t.Errorf("job Keyword(a) = (%q, %v), want (y, true)", got, ok)
	}
}

func TestDocumentAfterEndTag(t *testing.T) {
	bin := make([]byte, 256*4)
	for i := range bin {
		bin[i] = byte(i)
	}
	docs := [][]byte{
		{},
		{0x03},
		[]byte("%PDF-1.7\nsynthetic binary \x00\x01\x02\xff"),
		bin,
	}
	for i, doc := range docs {
		req := &Request{
			Message: Message{
				Version:   Version{1, 1},
				RequestID: 5,
				Groups: []*Group{{
					Tag:        DelimiterOperation,
					Attributes: []Attribute{attr(TagKeyword, "k", []byte("v"))},
				}},
			},
			Operation: OpPrintJob,
		}
		var buf bytes.Buffer
		if err := WriteRequest(&buf, req); err != nil {
			t.Fatalf("doc %d: WriteRequest() error = %v", i, err)
		}
		_, _ = buf.Write(doc)
		got, rest, err := ReadRequest(bytes.NewReader(buf.Bytes()))
		if err != nil {
			t.Fatalf("doc %d: ReadRequest() error = %v", i, err)
		}
		if got.RequestID != 5 {
			t.Errorf("doc %d: request-id = %d, want 5", i, got.RequestID)
		}
		remaining, err := io.ReadAll(rest)
		if err != nil {
			t.Fatalf("doc %d: reading document error = %v", i, err)
		}
		if !bytes.Equal(remaining, doc) {
			t.Errorf("doc %d: document = %d bytes, want %d bytes", i, len(remaining), len(doc))
		}
	}
}

func TestLargeDocumentNotCountedInSectionLimit(t *testing.T) {
	doc := bytes.Repeat([]byte{0xAB}, MaxSectionBytes+17)
	req := &Request{Message: Message{Version: Version{1, 1}, RequestID: 6}, Operation: OpPrintJob}
	var buf bytes.Buffer
	if err := WriteRequest(&buf, req); err != nil {
		t.Fatalf("WriteRequest() error = %v", err)
	}
	_, _ = buf.Write(doc)
	_, rest, err := ReadRequest(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("ReadRequest() error = %v", err)
	}
	n, err := io.Copy(io.Discard, rest)
	if err != nil {
		t.Fatalf("reading document error = %v", err)
	}
	if n != int64(len(doc)) {
		t.Errorf("document = %d bytes, want %d", n, len(doc))
	}
}

func TestTruncationAtEveryByte(t *testing.T) {
	var reqBuf bytes.Buffer
	if err := WriteRequest(&reqBuf, sampleRequest()); err != nil {
		t.Fatalf("WriteRequest() error = %v", err)
	}
	reqWire := append([]byte(nil), reqBuf.Bytes()...)
	for i := 0; i < len(reqWire); i++ {
		prefix := reqWire[:i]
		checkNoPanic(t, "ReadRequest truncated", func() {
			_, _, err := ReadRequest(bytes.NewReader(prefix))
			if err == nil {
				t.Errorf("ReadRequest accepted truncated prefix %d of %d", i, len(reqWire))
			}
		})
	}

	var respBuf bytes.Buffer
	resp := &Response{Message: sampleRequest().Message, Status: StatusSuccessfulOK}
	if err := WriteResponse(&respBuf, resp); err != nil {
		t.Fatalf("WriteResponse() error = %v", err)
	}
	respWire := append([]byte(nil), respBuf.Bytes()...)
	for i := 0; i < len(respWire); i++ {
		prefix := respWire[:i]
		checkNoPanic(t, "ReadResponse truncated", func() {
			_, _, err := ReadResponse(bytes.NewReader(prefix))
			if err == nil {
				t.Errorf("ReadResponse accepted truncated prefix %d of %d", i, len(respWire))
			}
		})
	}
}

func TestHostileInputsNoPanic(t *testing.T) {
	header := []byte{0x01, 0x01, 0x00, 0x02, 0x00, 0x00, 0x00, 0x01}
	withHeader := func(rest ...byte) []byte {
		b := append([]byte(nil), header...)
		return append(b, rest...)
	}
	inputs := [][]byte{
		nil,
		{},
		{0x01},
		header,
		withHeader(0x03),
		withHeader(0x00),
		withHeader(0x06),
		withHeader(0x01, 0xff, 0xff, 0xff, 0xff),
		withHeader(0x01, 0x21, 0x00, 0x01, 'a', 0x7f, 0xff),
		withHeader(0x01, 0x34, 0x00, 0x01, 'a', 0x00, 0x00, 0x37),
		withHeader(0x01, 0x37, 0x00, 0x00, 0x00, 0x00),
		withHeader(0x01, 0x34, 0x00, 0x01, 'a', 0x00, 0x00, 0x34, 0x00, 0x00, 0x00, 0x00),
	}
	for _, in := range inputs {
		input := in
		checkNoPanic(t, "ReadRequest hostile", func() {
			_, _, _ = ReadRequest(bytes.NewReader(input))
		})
		checkNoPanic(t, "ReadResponse hostile", func() {
			_, _, _ = ReadResponse(bytes.NewReader(input))
		})
	}
	var x uint32 = 0x12345678
	for i := 0; i < 256; i++ {
		n := int(x%64) + 8
		buf := make([]byte, n)
		copy(buf, header)
		for j := 8; j < n; j++ {
			x = x*1664525 + 1013904223
			buf[j] = byte(x >> 24)
		}
		x = x*1664525 + 1013904223
		input := buf
		checkNoPanic(t, "ReadRequest random", func() {
			_, _, _ = ReadRequest(bytes.NewReader(input))
		})
		checkNoPanic(t, "ReadResponse random", func() {
			_, _, _ = ReadResponse(bytes.NewReader(input))
		})
	}
}

func TestBadFraming(t *testing.T) {
	group := byte(DelimiterOperation)
	header := func(rest ...byte) []byte { return wireRequest(OpPrintJob, 1, rest...) }
	cases := []struct {
		name    string
		wire    []byte
		wantErr error
	}{
		{
			name:    "attribute before group",
			wire:    header(0x21, 0x00, 0x01, 'a', 0x00, 0x00, 0x03),
			wantErr: ErrBadDelimiter,
		},
		{
			name:    "reserved delimiter",
			wire:    header(0x00, 0x03),
			wantErr: ErrBadDelimiter,
		},
		{
			name:    "endCollection at top level",
			wire:    header(group, 0x37, 0x03),
			wantErr: ErrMalformed,
		},
		{
			name:    "zero name length",
			wire:    header(group, byte(TagTextWithoutLanguage), 0x00, 0x00, 0x00, 0x00, 0x03),
			wantErr: ErrBadNameLength,
		},
		{
			name:    "name too long",
			wire:    header(group, byte(TagTextWithoutLanguage), 0x01, 0x00),
			wantErr: ErrBadNameLength,
		},
		{
			name:    "negative name length",
			wire:    header(group, byte(TagTextWithoutLanguage), 0xff, 0xff),
			wantErr: ErrBadNameLength,
		},
		{
			name:    "negative value length",
			wire:    header(group, byte(TagTextWithoutLanguage), 0x00, 0x01, 'a', 0xff, 0xff),
			wantErr: ErrBadValueLength,
		},
		{
			name:    "large value length",
			wire:    header(group, byte(TagTextWithoutLanguage), 0x00, 0x01, 'a', 0x80, 0x00),
			wantErr: ErrBadValueLength,
		},
		{
			name:    "out of band with value",
			wire:    header(group, byte(TagNoValue), 0x00, 0x01, 'a', 0x00, 0x01, 0x00, 0x03),
			wantErr: ErrBadValueLength,
		},
		{
			name:    "value past end",
			wire:    header(group, byte(TagTextWithoutLanguage), 0x00, 0x01, 'a', 0x00, 0x05, 'x', 'y'),
			wantErr: ErrTruncated,
		},
		{
			name:    "name past end",
			wire:    header(group, byte(TagTextWithoutLanguage), 0x00, 0x0a, 'x', 'y'),
			wantErr: ErrTruncated,
		},
		{
			name:    "collection value length",
			wire:    header(group, byte(TagBegCollection), 0x00, 0x01, 'a', 0x00, 0x01, 0x00),
			wantErr: ErrBadValueLength,
		},
		{
			name: "collection additional value wrong tag",
			wire: header(group,
				byte(TagBegCollection), 0x00, 0x01, 'a', 0x00, 0x00,
				byte(TagEndCollection), 0x00, 0x00, 0x00, 0x00,
				byte(TagKeyword), 0x00, 0x00, 0x00, 0x01, 'y',
				0x03),
			wantErr: ErrMalformed,
		},
		{
			name: "non-collection additional collection value",
			wire: header(group,
				byte(TagKeyword), 0x00, 0x01, 'a', 0x00, 0x01, 'x',
				byte(TagBegCollection), 0x00, 0x00, 0x00, 0x00,
				byte(TagEndCollection), 0x00, 0x00, 0x00, 0x00,
				0x03),
			wantErr: ErrMalformed,
		},
		{
			name: "duplicate attribute name",
			wire: header(group,
				byte(TagKeyword), 0x00, 0x01, 'a', 0x00, 0x01, 'x',
				byte(TagKeyword), 0x00, 0x01, 'a', 0x00, 0x01, 'y',
				0x03),
			wantErr: ErrMalformed,
		},
		{
			name:    "missing end tag",
			wire:    header(group),
			wantErr: ErrTruncated,
		},
		{
			name:    "short header",
			wire:    []byte{0x01, 0x01, 0x00, 0x02, 0x00, 0x00, 0x00},
			wantErr: ErrTruncated,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := ReadRequest(bytes.NewReader(c.wire))
			if !errors.Is(err, c.wantErr) {
				t.Errorf("ReadRequest() error = %v, want %v", err, c.wantErr)
			}
		})
	}
}

func TestSectionLimitBoundedMemory(t *testing.T) {
	big := make([]byte, MaxValueLength)
	for i := range big {
		big[i] = byte(i)
	}
	var wire bytes.Buffer
	_, _ = wire.Write([]byte{0x01, 0x01, 0x00, 0x02, 0x00, 0x00, 0x00, 0x01, byte(DelimiterOperation)})
	for i := 0; i < 33; i++ {
		_ = wire.WriteByte(byte(TagOctetString))
		_, _ = wire.Write([]byte{0x00, 0x03, 'v', byte(i >> 8), byte(i), 0x7f, 0xff})
		_, _ = wire.Write(big)
	}
	_ = wire.WriteByte(byte(DelimiterEndOfAttributes))
	input := wire.Bytes()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _, err := ReadRequest(bytes.NewReader(input))
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrSectionTooLarge) {
		t.Fatalf("ReadRequest() error = %v, want ErrSectionTooLarge", err)
	}
	const maxAlloc = 4 << 20
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > maxAlloc {
		t.Errorf("ReadRequest() allocated %d bytes, want at most %d", allocated, maxAlloc)
	}
}

func TestTruncatedValueLengthBoundedMemory(t *testing.T) {
	wire := wireRequest(OpPrintJob, 1,
		byte(DelimiterOperation),
		byte(TagOctetString), 0x00, 0x01, 'v', 0x7f, 0xff,
		0x01, 0x02, 0x03,
	)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _, err := ReadRequest(bytes.NewReader(wire))
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrTruncated) {
		t.Fatalf("ReadRequest() error = %v, want ErrTruncated", err)
	}
	const maxAlloc = 128 << 10
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > maxAlloc {
		t.Errorf("ReadRequest() allocated %d bytes, want at most %d", allocated, maxAlloc)
	}
}

func TestDeclaredLengthOverSignedShort(t *testing.T) {
	wire := wireRequest(OpPrintJob, 1,
		byte(DelimiterOperation),
		byte(TagOctetString), 0x00, 0x01, 'v', 0xff, 0xff,
	)
	_, _, err := ReadRequest(bytes.NewReader(wire))
	if !errors.Is(err, ErrBadValueLength) {
		t.Errorf("ReadRequest() error = %v, want ErrBadValueLength", err)
	}
}

func TestHostileCounts(t *testing.T) {
	var wire bytes.Buffer
	_, _ = wire.Write([]byte{0x01, 0x01, 0x00, 0x02, 0x00, 0x00, 0x00, 0x01, byte(DelimiterOperation)})
	for i := 0; i < MaxAttributes+1; i++ {
		// Unique names per attribute so the duplicate-name rule is not hit.
		_, _ = wire.Write([]byte{byte(TagNoValue), 0x00, 0x03, 'a', byte(i >> 8), byte(i), 0x00, 0x00})
	}
	_ = wire.WriteByte(byte(DelimiterEndOfAttributes))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _, err := ReadRequest(bytes.NewReader(wire.Bytes()))
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrTooManyAttributes) {
		t.Fatalf("ReadRequest() error = %v, want ErrTooManyAttributes", err)
	}
	const maxAlloc = 4 << 20
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > maxAlloc {
		t.Errorf("ReadRequest() allocated %d bytes for %d attributes, want at most %d", allocated, MaxAttributes+1, maxAlloc)
	}

	var gwire bytes.Buffer
	_, _ = gwire.Write([]byte{0x01, 0x01, 0x00, 0x02, 0x00, 0x00, 0x00, 0x01})
	for i := 0; i < MaxGroups+1; i++ {
		_ = gwire.WriteByte(byte(DelimiterOperation))
	}
	_ = gwire.WriteByte(byte(DelimiterEndOfAttributes))
	_, _, err = ReadRequest(bytes.NewReader(gwire.Bytes()))
	if !errors.Is(err, ErrTooManyGroups) {
		t.Errorf("ReadRequest() error = %v, want ErrTooManyGroups", err)
	}
}

func TestEncodeRejectsBadInput(t *testing.T) {
	validGroup := func(attrs ...Attribute) []*Group {
		return []*Group{{Tag: DelimiterOperation, Attributes: attrs}}
	}
	okAttr := attr(TagKeyword, "a", []byte("x"))
	cases := []struct {
		name    string
		req     *Request
		wantErr error
	}{
		{
			name:    "nil request",
			req:     nil,
			wantErr: ErrMalformed,
		},
		{
			name: "nil group",
			req: &Request{Message: Message{
				Version: Version{1, 1}, RequestID: 1, Groups: []*Group{nil},
			}},
			wantErr: ErrMalformed,
		},
		{
			name: "empty name",
			req: &Request{Message: Message{
				Version: Version{1, 1}, RequestID: 1,
				Groups: validGroup(attr(TagKeyword, "", []byte("x"))),
			}},
			wantErr: ErrBadNameLength,
		},
		{
			name: "long name",
			req: &Request{Message: Message{
				Version: Version{1, 1}, RequestID: 1,
				Groups: validGroup(attr(TagKeyword, strings.Repeat("a", MaxNameLength+1), []byte("x"))),
			}},
			wantErr: ErrBadNameLength,
		},
		{
			name: "no values",
			req: &Request{Message: Message{
				Version: Version{1, 1}, RequestID: 1,
				Groups: validGroup(Attribute{Tag: TagKeyword, Name: "a"}),
			}},
			wantErr: ErrMalformed,
		},
		{
			name: "delimiter tag as value",
			req: &Request{Message: Message{
				Version: Version{1, 1}, RequestID: 1,
				Groups: validGroup(Attribute{Tag: ValueTag(0x05), Name: "a", Values: [][]byte{[]byte("x")}}),
			}},
			wantErr: ErrMalformed,
		},
		{
			name: "end collection tag",
			req: &Request{Message: Message{
				Version: Version{1, 1}, RequestID: 1,
				Groups: validGroup(Attribute{Tag: TagEndCollection, Name: "a", Values: [][]byte{[]byte{}}}),
			}},
			wantErr: ErrMalformed,
		},
		{
			name: "value too long",
			req: &Request{Message: Message{
				Version: Version{1, 1}, RequestID: 1,
				Groups: validGroup(attr(TagOctetString, "a", make([]byte, MaxValueLength+1))),
			}},
			wantErr: ErrBadValueLength,
		},
		{
			name: "out of band with value",
			req: &Request{Message: Message{
				Version: Version{1, 1}, RequestID: 1,
				Groups: validGroup(attr(TagNoValue, "a", []byte("x"))),
			}},
			wantErr: ErrBadValueLength,
		},
		{
			name: "collection value wrong tag",
			req: &Request{Message: Message{
				Version: Version{1, 1}, RequestID: 1,
				Groups: validGroup(Attribute{
					Tag: TagBegCollection, Name: "a",
					Values:    [][]byte{{0x37, 0, 0, 0, 0}, {0x37, 0, 0, 0, 0}},
					ValueTags: []ValueTag{TagBegCollection, TagKeyword},
				}),
			}},
			wantErr: ErrMalformed,
		},
		{
			name: "mixed value collection tag",
			req: &Request{Message: Message{
				Version: Version{1, 1}, RequestID: 1,
				Groups: validGroup(Attribute{
					Tag: TagKeyword, Name: "a",
					Values:    [][]byte{[]byte("x"), {0x37, 0, 0, 0, 0}},
					ValueTags: []ValueTag{TagKeyword, TagBegCollection},
				}),
			}},
			wantErr: ErrMalformed,
		},
		{
			name: "duplicate attribute name",
			req: &Request{Message: Message{
				Version: Version{1, 1}, RequestID: 1,
				Groups: validGroup(okAttr, attr(TagKeyword, "a", []byte("y"))),
			}},
			wantErr: ErrMalformed,
		},
		{
			name: "unsupported version",
			req: &Request{Message: Message{
				Version: Version{0, 0}, RequestID: 1,
				Groups: validGroup(okAttr),
			}},
			wantErr: ErrUnsupportedVersion,
		},
		{
			name: "zero request id",
			req: &Request{Message: Message{
				Version: Version{1, 1}, RequestID: 0,
				Groups: validGroup(okAttr),
			}},
			wantErr: ErrInvalidRequestID,
		},
		{
			name: "negative request id",
			req: &Request{Message: Message{
				Version: Version{1, 1}, RequestID: -3,
				Groups: validGroup(okAttr),
			}},
			wantErr: ErrInvalidRequestID,
		},
		{
			name: "end delimiter as group",
			req: &Request{Message: Message{
				Version: Version{1, 1}, RequestID: 1,
				Groups: []*Group{{Tag: DelimiterEndOfAttributes, Attributes: []Attribute{okAttr}}},
			}},
			wantErr: ErrBadDelimiter,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var buf bytes.Buffer
			err := WriteRequest(&buf, c.req)
			if !errors.Is(err, c.wantErr) {
				t.Errorf("WriteRequest() error = %v, want %v", err, c.wantErr)
			}
		})
	}
	var buf bytes.Buffer
	if err := WriteResponse(&buf, nil); !errors.Is(err, ErrMalformed) {
		t.Errorf("WriteResponse(nil) error = %v, want ErrMalformed", err)
	}
}

func TestEncodeCountLimits(t *testing.T) {
	groups := make([]*Group, MaxGroups+1)
	for i := range groups {
		groups[i] = &Group{Tag: DelimiterOperation}
	}
	req := &Request{Message: Message{Version: Version{1, 1}, RequestID: 1, Groups: groups}}
	var buf bytes.Buffer
	if err := WriteRequest(&buf, req); !errors.Is(err, ErrTooManyGroups) {
		t.Errorf("WriteRequest() error = %v, want ErrTooManyGroups", err)
	}

	attrs := make([]Attribute, MaxAttributes+1)
	for i := range attrs {
		attrs[i] = Attribute{Tag: TagNoValue, Name: "a" + strconv.Itoa(i), Values: [][]byte{[]byte{}}}
	}
	req = &Request{Message: Message{
		Version: Version{1, 1}, RequestID: 1,
		Groups: []*Group{{Tag: DelimiterOperation, Attributes: attrs}},
	}}
	buf.Reset()
	if err := WriteRequest(&buf, req); !errors.Is(err, ErrTooManyAttributes) {
		t.Errorf("WriteRequest() error = %v, want ErrTooManyAttributes", err)
	}
}

func TestErrorsDoNotLeakValues(t *testing.T) {
	const secret = "Harbour-House-secret-marker"
	wire := wireRequest(OpPrintJob, 1,
		byte(DelimiterOperation),
		byte(TagNameWithoutLanguage), 0x00, 0x0d,
	)
	wire = append(wire, []byte("document-name")...)
	wire = append(wire, 0x00, 0x40)
	wire = append(wire, []byte(secret)...)
	_, _, err := ReadRequest(bytes.NewReader(wire))
	if err == nil {
		t.Fatal("ReadRequest() error = nil, want error")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "document-name") {
		t.Errorf("error leaks input: %q", err.Error())
	}
}

func encodedCollection(name string, body []byte) []byte {
	b := []byte{byte(TagBegCollection)}
	b = binary.BigEndian.AppendUint16(b, uint16(len(name)))
	b = append(b, name...)
	b = append(b, 0, 0)
	b = append(b, body...)
	return b
}

func encodedAttr(tag ValueTag, name string, values ...[]byte) []byte {
	var b []byte
	for i, v := range values {
		b = append(b, byte(tag))
		if i == 0 {
			b = binary.BigEndian.AppendUint16(b, uint16(len(name)))
			b = append(b, name...)
		} else {
			b = append(b, 0, 0)
		}
		b = binary.BigEndian.AppendUint16(b, uint16(len(v)))
		b = append(b, v...)
	}
	return b
}

func TestReadRequestWithHeader(t *testing.T) {
	valid := wireRequest(OpPrintJob, 77, byte(DelimiterOperation),
		byte(TagCharset), 0x00, 0x12)
	valid = append(valid, []byte("attributes-charset")...)
	valid = append(valid, 0x00, 0x05)
	valid = append(valid, []byte("utf-8")...)
	valid = append(valid, byte(DelimiterEndOfAttributes))
	valid = append(valid, 'd', 'o', 'c')

	req, doc, hdr, err := ReadRequestWithHeader(bytes.NewReader(valid))
	if err != nil {
		t.Fatalf("ReadRequestWithHeader(valid) error = %v", err)
	}
	if !hdr.Valid || hdr.Version != (Version{1, 1}) || hdr.Code != uint16(OpPrintJob) || hdr.RequestID != 77 {
		t.Errorf("header = %+v, want valid 1.1 code 0x0002 id 77", hdr)
	}
	if req == nil || req.RequestID != 77 || req.Operation != OpPrintJob {
		t.Fatalf("request = %+v, want Print-Job id 77", req)
	}
	if rest, err := io.ReadAll(doc); err != nil || string(rest) != "doc" {
		t.Errorf("document = %q, err = %v, want %q", rest, err, "doc")
	}
	// ReadRequest keeps its signature and behaviour.
	req2, doc2, err := ReadRequest(bytes.NewReader(valid))
	if err != nil || req2.RequestID != 77 {
		t.Fatalf("ReadRequest() = %+v, %v, want request id 77", req2, err)
	}
	if rest, _ := io.ReadAll(doc2); string(rest) != "doc" {
		t.Errorf("ReadRequest document = %q, want %q", rest, "doc")
	}

	unsupported := wireRequest(OpGetPrinterAttributes, 55, byte(DelimiterOperation))
	unsupported[0], unsupported[1] = 128, 0
	req, doc, hdr, err = ReadRequestWithHeader(bytes.NewReader(unsupported))
	if !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("unsupported version error = %v, want ErrUnsupportedVersion", err)
	}
	if req != nil || doc != nil {
		t.Errorf("unsupported version returned request %v and reader %v, want nil", req, doc != nil)
	}
	if !hdr.Valid || hdr.Version != (Version{128, 0}) || hdr.Code != uint16(OpGetPrinterAttributes) || hdr.RequestID != 55 {
		t.Errorf("unsupported version header = %+v, want valid 128.0 code 0x000B id 55", hdr)
	}

	zeroID := wireRequest(OpPrintJob, 0, byte(DelimiterOperation), byte(DelimiterEndOfAttributes))
	_, _, hdr, err = ReadRequestWithHeader(bytes.NewReader(zeroID))
	if !errors.Is(err, ErrInvalidRequestID) {
		t.Fatalf("request-id 0 error = %v, want ErrInvalidRequestID", err)
	}
	if !hdr.Valid || hdr.RequestID != 0 || hdr.Version != (Version{1, 1}) {
		t.Errorf("request-id 0 header = %+v, want valid 1.1 id 0", hdr)
	}

	for _, truncated := range [][]byte{nil, {0x01}, {0x01, 0x01, 0x00, 0x02, 0x00, 0x00, 0x00}} {
		_, _, hdr, err = ReadRequestWithHeader(bytes.NewReader(truncated))
		if !errors.Is(err, ErrTruncated) {
			t.Errorf("truncated header %x error = %v, want ErrTruncated", truncated, err)
		}
		if hdr.Valid || hdr.Version != (Version{}) || hdr.Code != 0 || hdr.RequestID != 0 {
			t.Errorf("truncated header %x = %+v, want invalid zero header", truncated, hdr)
		}
	}

	badBody := wireRequest(OpPrintJob, 9, 0x00, byte(DelimiterEndOfAttributes))
	_, _, hdr, err = ReadRequestWithHeader(bytes.NewReader(badBody))
	if !errors.Is(err, ErrBadDelimiter) {
		t.Fatalf("bad body error = %v, want ErrBadDelimiter", err)
	}
	if !hdr.Valid || hdr.RequestID != 9 || hdr.Version != (Version{1, 1}) || hdr.Code != uint16(OpPrintJob) {
		t.Errorf("bad body header = %+v, want valid 1.1 Print-Job id 9", hdr)
	}

	cutBody := wireRequest(OpPrintJob, 12, byte(DelimiterOperation))
	_, _, hdr, err = ReadRequestWithHeader(bytes.NewReader(cutBody))
	if !errors.Is(err, ErrTruncated) {
		t.Fatalf("truncated body error = %v, want ErrTruncated", err)
	}
	if !hdr.Valid || hdr.RequestID != 12 {
		t.Errorf("truncated body header = %+v, want valid id 12", hdr)
	}
}

func unknownGroupWire(delim byte, attrs ...byte) []byte {
	rest := []byte{byte(DelimiterOperation)}
	rest = append(rest, encodedAttr(TagCharset, "attributes-charset", []byte("utf-8"))...)
	rest = append(rest, delim)
	rest = append(rest, attrs...)
	rest = append(rest, byte(DelimiterEndOfAttributes))
	rest = append(rest, 'd', 'o', 'c')
	return wireRequest(OpGetPrinterAttributes, 9, rest...)
}

func TestUnknownGroupDelimitersSkipped(t *testing.T) {
	// Every delimiter tag from 0x06 through 0x0F is an unknown group: skipped
	// whole, not stored and not an error.
	for d := byte(0x06); d <= 0x0F; d++ {
		attrs := encodedAttr(TagKeyword, "subscription-id", []byte("abc"))
		attrs = append(attrs, encodedCollection("subscription", collectionBody("x", TagInteger, be32(1)))...)
		attrs = append(attrs, encodedAttr(TagNoValue, "notify", []byte{})...)
		wire := unknownGroupWire(d, attrs...)
		req, doc, err := ReadRequest(bytes.NewReader(wire))
		if err != nil {
			t.Fatalf("delimiter 0x%02X: ReadRequest() error = %v, want nil", d, err)
		}
		if len(req.Groups) != 1 || req.Groups[0].Tag != DelimiterOperation {
			t.Errorf("delimiter 0x%02X: groups = %d, want only the operation group", d, len(req.Groups))
		}
		if v, ok := req.Group(DelimiterOperation).StringValue("attributes-charset"); !ok || v != "utf-8" {
			t.Errorf("delimiter 0x%02X: attributes-charset = (%q, %v), want (utf-8, true)", d, v, ok)
		}
		if rest, err := io.ReadAll(doc); err != nil || string(rest) != "doc" {
			t.Errorf("delimiter 0x%02X: document = %q, err = %v, want %q", d, rest, err, "doc")
		}
	}

	// An unknown group before any known group is also accepted, and known
	// groups after it are still parsed.
	wire := wireRequest(OpGetPrinterAttributes, 9,
		byte(0x06),
	)
	wire = append(wire, encodedAttr(TagKeyword, "subscription-id", []byte("abc"))...)
	wire = append(wire, byte(DelimiterOperation))
	wire = append(wire, encodedAttr(TagCharset, "attributes-charset", []byte("utf-8"))...)
	wire = append(wire, byte(DelimiterJob))
	wire = append(wire, encodedAttr(TagInteger, "copies", be32(2))...)
	wire = append(wire, byte(DelimiterEndOfAttributes))
	req, _, err := ReadRequest(bytes.NewReader(wire))
	if err != nil {
		t.Fatalf("unknown group first: ReadRequest() error = %v", err)
	}
	if len(req.Groups) != 2 || req.Groups[0].Tag != DelimiterOperation || req.Groups[1].Tag != DelimiterJob {
		t.Fatalf("unknown group first: groups = %d, want operation and job", len(req.Groups))
	}
	if v, ok := req.Group(DelimiterJob).Int("copies"); !ok || v != 2 {
		t.Errorf("unknown group first: copies = (%d, %v), want (2, true)", v, ok)
	}

	// Additional values and nested collections inside an unknown group are
	// validated and skipped.
	deep := nestedCollections(MaxCollectionDepth - 1)
	attrs := encodedAttr(TagKeyword, "multi", []byte("a"), []byte("b"))
	attrs = append(attrs, byte(TagBegCollection), 0x00, 0x01, 'c', 0x00, 0x00)
	attrs = append(attrs, deep...)
	attrs = append(attrs, byte(TagBegCollection), 0x00, 0x00, 0x00, 0x00)
	attrs = append(attrs, collectionBody("leaf", TagKeyword, []byte("y"))...)
	wire = unknownGroupWire(0x07, attrs...)
	if _, _, err := ReadRequest(bytes.NewReader(wire)); err != nil {
		t.Errorf("unknown group with deep collection: ReadRequest() error = %v, want nil", err)
	}
}

func TestUnknownGroupFramingStillChecked(t *testing.T) {
	group := byte(0x06)
	cases := []struct {
		name    string
		attrs   []byte
		wantErr error
	}{
		{
			name:    "endCollection at top level",
			attrs:   []byte{byte(TagEndCollection), 0x03},
			wantErr: ErrMalformed,
		},
		{
			name:    "zero name length",
			attrs:   []byte{byte(TagTextWithoutLanguage), 0x00, 0x00, 0x00, 0x00},
			wantErr: ErrBadNameLength,
		},
		{
			name:    "name too long",
			attrs:   []byte{byte(TagTextWithoutLanguage), 0x01, 0x00},
			wantErr: ErrBadNameLength,
		},
		{
			name:    "value past end",
			attrs:   []byte{byte(TagTextWithoutLanguage), 0x00, 0x01, 'a', 0x00, 0x05, 'x', 'y'},
			wantErr: ErrTruncated,
		},
		{
			name:    "negative value length",
			attrs:   []byte{byte(TagTextWithoutLanguage), 0x00, 0x01, 'a', 0xff, 0xff},
			wantErr: ErrBadValueLength,
		},
		{
			name:    "out of band with value",
			attrs:   []byte{byte(TagNoValue), 0x00, 0x01, 'a', 0x00, 0x01, 0x00},
			wantErr: ErrBadValueLength,
		},
		{
			name: "duplicate attribute name",
			attrs: append(
				encodedAttr(TagKeyword, "a", []byte("x")),
				encodedAttr(TagKeyword, "a", []byte("y"))...),
			wantErr: ErrMalformed,
		},
		{
			name: "collection too deep",
			attrs: func() []byte {
				b := []byte{byte(TagBegCollection), 0x00, 0x01, 'c', 0x00, 0x00}
				b = append(b, nestedCollections(MaxCollectionDepth)...)
				return b
			}(),
			wantErr: ErrCollectionTooDeep,
		},
		{
			name: "collection additional value wrong tag",
			attrs: func() []byte {
				b := []byte{byte(TagBegCollection), 0x00, 0x01, 'c', 0x00, 0x00}
				b = append(b, collectionBody("x", TagInteger, be32(1))...)
				b = append(b, byte(TagKeyword), 0x00, 0x00, 0x00, 0x01, 'y')
				return b
			}(),
			wantErr: ErrMalformed,
		},
		{
			name:    "unclosed collection",
			attrs:   []byte{byte(TagBegCollection), 0x00, 0x01, 'c', 0x00, 0x00, byte(TagMemberAttrName), 0x00, 0x00, 0x00, 0x01, 'x'},
			wantErr: ErrMalformed,
		},
		{
			name:    "attribute after unknown group with no end tag",
			attrs:   encodedAttr(TagKeyword, "a", []byte("x")),
			wantErr: ErrTruncated,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			wire := wireRequest(OpPrintJob, 1, byte(DelimiterOperation), group)
			wire = append(wire, c.attrs...)
			if c.name != "attribute after unknown group with no end tag" {
				wire = append(wire, byte(DelimiterEndOfAttributes))
			}
			_, _, err := ReadRequest(bytes.NewReader(wire))
			if !errors.Is(err, c.wantErr) {
				t.Errorf("ReadRequest() error = %v, want %v", err, c.wantErr)
			}
		})
	}
}

func TestUnknownGroupCountsAndBounds(t *testing.T) {
	// Unknown groups count against MaxGroups.
	var gwire bytes.Buffer
	_, _ = gwire.Write([]byte{0x01, 0x01, 0x00, 0x0B, 0x00, 0x00, 0x00, 0x09})
	for i := 0; i < MaxGroups; i++ {
		_ = gwire.WriteByte(byte(0x06 + i%10))
	}
	_ = gwire.WriteByte(byte(DelimiterEndOfAttributes))
	if _, _, err := ReadRequest(bytes.NewReader(gwire.Bytes())); err != nil {
		t.Errorf("ReadRequest(%d unknown groups) error = %v, want nil", MaxGroups, err)
	}
	_ = gwire.WriteByte(0x06) // one more group after the end tag is document data
	// Rebuild with one group too many.
	gwire.Reset()
	_, _ = gwire.Write([]byte{0x01, 0x01, 0x00, 0x0B, 0x00, 0x00, 0x00, 0x09})
	for i := 0; i < MaxGroups+1; i++ {
		_ = gwire.WriteByte(0x06)
	}
	_ = gwire.WriteByte(byte(DelimiterEndOfAttributes))
	if _, _, err := ReadRequest(bytes.NewReader(gwire.Bytes())); !errors.Is(err, ErrTooManyGroups) {
		t.Errorf("ReadRequest(%d unknown groups) error = %v, want ErrTooManyGroups", MaxGroups+1, err)
	}

	// Attributes in an unknown group count against MaxAttributes.
	var awire bytes.Buffer
	_, _ = awire.Write([]byte{0x01, 0x01, 0x00, 0x0B, 0x00, 0x00, 0x00, 0x09, 0x06})
	for i := 0; i < MaxAttributes+1; i++ {
		_, _ = awire.Write([]byte{byte(TagNoValue), 0x00, 0x03, 'a', byte(i >> 8), byte(i), 0x00, 0x00})
	}
	_ = awire.WriteByte(byte(DelimiterEndOfAttributes))
	if _, _, err := ReadRequest(bytes.NewReader(awire.Bytes())); !errors.Is(err, ErrTooManyAttributes) {
		t.Errorf("ReadRequest(%d unknown-group attributes) error = %v, want ErrTooManyAttributes", MaxAttributes+1, err)
	}

	// A large value inside an unknown group is skipped without being kept in
	// memory.
	big := make([]byte, MaxValueLength)
	for i := range big {
		big[i] = byte(i)
	}
	var bwire bytes.Buffer
	_, _ = bwire.Write([]byte{0x01, 0x01, 0x00, 0x0B, 0x00, 0x00, 0x00, 0x09, 0x06})
	_, _ = bwire.Write([]byte{byte(TagOctetString), 0x00, 0x01, 'v', 0x7f, 0xff})
	_, _ = bwire.Write(big)
	_ = bwire.WriteByte(byte(DelimiterEndOfAttributes))
	input := bwire.Bytes()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	req, _, err := ReadRequest(bytes.NewReader(input))
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("ReadRequest(large unknown group) error = %v", err)
	}
	if len(req.Groups) != 0 {
		t.Errorf("groups = %d, want 0", len(req.Groups))
	}
	const maxAlloc = 256 << 10
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > maxAlloc {
		t.Errorf("skipping a %d byte unknown group allocated %d bytes, want at most %d", len(big), allocated, maxAlloc)
	}

	// A value that would push the attribute section over MaxSectionBytes is
	// still refused inside an unknown group.
	var lwire bytes.Buffer
	_, _ = lwire.Write([]byte{0x01, 0x01, 0x00, 0x0B, 0x00, 0x00, 0x00, 0x09, 0x06})
	for i := 0; i < 33; i++ {
		_, _ = lwire.Write([]byte{byte(TagOctetString), 0x00, 0x03, 'v', byte(i >> 8), byte(i), 0x7f, 0xff})
		_, _ = lwire.Write(big)
	}
	_ = lwire.WriteByte(byte(DelimiterEndOfAttributes))
	if _, _, err := ReadRequest(bytes.NewReader(lwire.Bytes())); !errors.Is(err, ErrSectionTooLarge) {
		t.Errorf("ReadRequest(oversized unknown group) error = %v, want ErrSectionTooLarge", err)
	}
}
