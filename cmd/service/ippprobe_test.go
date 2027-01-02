package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/litehq-open/open-print-room/internal/ipp"
)

// Test helpers.

func tpBe32(v int) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, uint32(int32(v)))
	return b
}

func tpAttr(tag ipp.ValueTag, name string, values ...[]byte) ipp.Attribute {
	return ipp.Attribute{Tag: tag, Name: name, Values: values}
}

func tpStr(tag ipp.ValueTag, name string, values ...string) ipp.Attribute {
	vals := make([][]byte, len(values))
	for i, v := range values {
		vals[i] = []byte(v)
	}
	return ipp.Attribute{Tag: tag, Name: name, Values: vals}
}

func tpInt(name string, values ...int) ipp.Attribute {
	vals := make([][]byte, len(values))
	for i, v := range values {
		vals[i] = tpBe32(v)
	}
	return ipp.Attribute{Tag: ipp.TagInteger, Name: name, Values: vals}
}

func tpEnum(name string, values ...int) ipp.Attribute {
	vals := make([][]byte, len(values))
	for i, v := range values {
		vals[i] = tpBe32(v)
	}
	return ipp.Attribute{Tag: ipp.TagEnum, Name: name, Values: vals}
}

func tpBool(name string, v bool) ipp.Attribute {
	var b byte
	if v {
		b = 1
	}
	return ipp.Attribute{Tag: ipp.TagBoolean, Name: name, Values: [][]byte{{b}}}
}

func tpKeyword(name string, values ...string) ipp.Attribute {
	return tpStr(ipp.TagKeyword, name, values...)
}

func tpBaseOperation(extra ...ipp.Attribute) *ipp.Group {
	attrs := []ipp.Attribute{
		tpStr(ipp.TagCharset, "attributes-charset", "utf-8"),
		tpStr(ipp.TagNaturalLanguage, "attributes-natural-language", "en"),
		tpStr(ipp.TagURI, "printer-uri", "ipp://probe.example/print/probe-secret-token"),
	}
	attrs = append(attrs, extra...)
	return &ipp.Group{Tag: ipp.DelimiterOperation, Attributes: attrs}
}

type probeTestEnv struct {
	t       *testing.T
	dir     string
	logPath string
	logFile *os.File
	probe   *ippProbe
	srv     *httptest.Server
	client  *http.Client
}

func newProbeTestEnv(t *testing.T) *probeTestEnv {
	t.Helper()
	return newProbeTestEnvWithLimit(t, maxProbeDocumentBytes)
}

func newProbeTestEnvWithLimit(t *testing.T, maxDocumentBytes int64) *probeTestEnv {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "probe.log")
	f, err := openProbeLog(logPath)
	if err != nil {
		t.Fatalf("openProbeLog() error = %v", err)
	}
	p := newIPPProbe(f, maxDocumentBytes)
	srv := httptest.NewServer(p)
	t.Cleanup(func() {
		srv.Close()
		_ = f.Close()
	})
	return &probeTestEnv{
		t:       t,
		dir:     dir,
		logPath: logPath,
		logFile: f,
		probe:   p,
		srv:     srv,
		client:  srv.Client(),
	}
}

func (e *probeTestEnv) do(req *ipp.Request, doc []byte, path string, headers map[string]string) *ipp.Response {
	e.t.Helper()
	var buf bytes.Buffer
	if err := ipp.WriteRequest(&buf, req); err != nil {
		e.t.Fatalf("WriteRequest() error = %v", err)
	}
	buf.Write(doc)
	if path == "" {
		path = "/print/probe-secret-token"
	}
	httpReq, err := http.NewRequest(http.MethodPost, e.srv.URL+path, &buf)
	if err != nil {
		e.t.Fatalf("NewRequest() error = %v", err)
	}
	httpReq.Header.Set("Content-Type", "application/ipp")
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}
	resp, err := e.client.Do(httpReq)
	if err != nil {
		e.t.Fatalf("POST %s error = %v", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("HTTP status = %d, want 200", resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("read response body error = %v", err)
	}
	ippResp, _, err := ipp.ReadResponse(bytes.NewReader(data))
	if err != nil {
		e.t.Fatalf("ReadResponse() error = %v", err)
	}
	return ippResp
}

func (e *probeTestEnv) postRaw(path string, body []byte) (*http.Response, *ipp.Response) {
	e.t.Helper()
	httpReq, err := http.NewRequest(http.MethodPost, e.srv.URL+path, bytes.NewReader(body))
	if err != nil {
		e.t.Fatalf("NewRequest() error = %v", err)
	}
	httpReq.Header.Set("Content-Type", "application/ipp")
	resp, err := e.client.Do(httpReq)
	if err != nil {
		e.t.Fatalf("POST %s error = %v", path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("read response body error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		return resp, nil
	}
	ippResp, _, err := ipp.ReadResponse(bytes.NewReader(data))
	if err != nil {
		e.t.Fatalf("ReadResponse() error = %v", err)
	}
	return resp, ippResp
}

func (e *probeTestEnv) logText() string {
	e.t.Helper()
	data, err := os.ReadFile(e.logPath)
	if err != nil {
		e.t.Fatalf("ReadFile(probe log) error = %v", err)
	}
	return string(data)
}

func (e *probeTestEnv) logLines() []string {
	e.t.Helper()
	text := strings.TrimRight(e.logText(), "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func tpStrings(t *testing.T, a *ipp.Attribute) []string {
	t.Helper()
	if a == nil {
		t.Fatal("attribute is missing")
	}
	values, ok := a.Strings()
	if !ok {
		t.Fatalf("attribute %q has no string values", a.Name)
	}
	return values
}

func tpContains(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

func tpRequireContains(t *testing.T, a *ipp.Attribute, want ...string) {
	t.Helper()
	values := tpStrings(t, a)
	for _, w := range want {
		if !tpContains(values, w) {
			t.Errorf("%s values = %v, want %q", a.Name, values, w)
		}
	}
}

func tpRequireText(t *testing.T, g *ipp.Group, name, want string) {
	t.Helper()
	v, ok := g.Text(name)
	if !ok || v != want {
		t.Errorf("%s = %q (ok=%v), want %q", name, v, ok, want)
	}
}

func tpRequireEnum(t *testing.T, g *ipp.Group, name string, want int) {
	t.Helper()
	v, ok := g.Enum(name)
	if !ok || v != want {
		t.Errorf("%s = %d (ok=%v), want %d", name, v, ok, want)
	}
}

func tpRequireBool(t *testing.T, g *ipp.Group, name string, want bool) {
	t.Helper()
	v, ok := g.Bool(name)
	if !ok || v != want {
		t.Errorf("%s = %v (ok=%v), want %v", name, v, ok, want)
	}
}

func TestIPPProbeGetPrinterAttributes(t *testing.T) {
	env := newProbeTestEnv(t)

	req := &ipp.Request{
		Message: ipp.Message{
			Version:   ipp.Version{Major: 2, Minor: 0},
			RequestID: 7,
			Groups:    []*ipp.Group{tpBaseOperation()},
		},
		Operation: ipp.OpGetPrinterAttributes,
	}
	resp := env.do(req, nil, "/print/probe-secret-token", map[string]string{
		"X-Secret-Header": "header-secret-value",
		"Cookie":          "session=secret-cookie",
	})
	if resp.Status != ipp.StatusSuccessfulOK {
		t.Fatalf("status = 0x%04x, want success", resp.Status)
	}
	if resp.RequestID != 7 || resp.Version != (ipp.Version{Major: 2, Minor: 0}) {
		t.Fatalf("response header = version %+v request-id %d, want 2.0 and 7", resp.Version, resp.RequestID)
	}
	printer := resp.Group(ipp.DelimiterPrinter)
	if printer == nil {
		t.Fatal("response has no printer group")
	}

	// Values named in the probe spec.
	tpRequireText(t, printer, "printer-name", "Open Print Room probe")
	tpRequireText(t, printer, "printer-make-and-model", "Open Print Room")
	tpRequireEnum(t, printer, "printer-state", 3)
	tpRequireBool(t, printer, "printer-is-accepting-jobs", true)
	tpRequireBool(t, printer, "color-supported", true)
	tpRequireBool(t, printer, "multiple-document-jobs-supported", false)
	tpRequireContains(t, printer.Get("document-format-supported"),
		"application/pdf", "image/pwg-raster", "image/urf")
	tpRequireContains(t, printer.Get("sides-supported"), "one-sided", "two-sided-long-edge")
	tpRequireContains(t, printer.Get("media-supported"), "iso_a4_210x297mm", "iso_a3_297x420mm")
	tpRequireContains(t, printer.Get("compression-supported"), "none")
	tpRequireContains(t, printer.Get("pwg-raster-document-type-supported"), "sgray_8", "srgb_8")
	tpRequireContains(t, printer.Get("pwg-raster-document-sheet-back"), "normal")
	if v, ok := printer.StringValue("printer-uuid"); !ok || v != probePrinterUUID {
		t.Errorf("printer-uuid = %q (ok=%v), want %q", v, ok, probePrinterUUID)
	}

	copies := printer.Get("copies-supported")
	if copies == nil || len(copies.Raw()) != 8 {
		t.Fatalf("copies-supported missing or malformed")
	}
	lo := int(int32(binary.BigEndian.Uint32(copies.Raw()[0:4])))
	hi := int(int32(binary.BigEndian.Uint32(copies.Raw()[4:8])))
	if lo != 1 || hi != 99 {
		t.Errorf("copies-supported = %d..%d, want 1..99", lo, hi)
	}

	ops := printer.Get("operations-supported")
	if ops == nil {
		t.Fatal("operations-supported missing")
	}
	opValues, ok := ops.Enums()
	if !ok || len(opValues) != 8 {
		t.Fatalf("operations-supported = %v (ok=%v), want 8 operations", opValues, ok)
	}
	for _, want := range []int{2, 4, 5, 6, 8, 9, 10, 11} {
		found := false
		for _, v := range opValues {
			if v == want {
				found = true
			}
		}
		if !found {
			t.Errorf("operations-supported %v does not contain %d", opValues, want)
		}
	}

	// PWG 5100.14-2020 Table 5 required printer description attributes that
	// apply to this logical probe.
	for _, name := range []string{
		"charset-configured", "charset-supported", "color-supported",
		"compression-supported", "copies-default", "copies-supported",
		"document-format-default", "document-format-supported",
		"document-password-supported", "finishings-default", "finishings-ready",
		"finishings-supported", "generated-natural-language-supported",
		"identify-actions-default", "identify-actions-supported",
		"ipp-features-supported", "ipp-versions-supported",
		"job-constraints-supported", "job-creation-attributes-supported",
		"job-ids-supported", "job-resolvers-supported",
		"media-bottom-margin-supported", "media-col-database", "media-col-default",
		"media-col-ready", "media-col-supported", "media-default",
		"media-left-margin-supported", "media-ready", "media-right-margin-supported",
		"media-size-supported", "media-source-supported", "media-supported",
		"media-top-margin-supported", "media-type-supported",
		"multiple-document-jobs-supported", "multiple-operation-timeout",
		"multiple-operation-timeout-action", "natural-language-configured",
		"operations-supported", "orientation-requested-default",
		"orientation-requested-supported", "output-bin-default",
		"output-bin-supported", "overrides-supported", "page-ranges-supported",
		"pdl-override-supported", "preferred-attributes-supported",
		"print-color-mode-default", "print-color-mode-supported",
		"print-quality-default", "print-quality-supported",
		"print-rendering-intent-default", "print-rendering-intent-supported",
		"printer-current-time", "printer-geo-location",
		"printer-get-attributes-supported", "printer-icons", "printer-info",
		"printer-location",
		"printer-make-and-model", "printer-name", "printer-organization",
		"printer-organizational-unit", "printer-resolution-default",
		"printer-resolution-supported", "pwg-raster-document-resolution-supported",
		"pwg-raster-document-sheet-back", "pwg-raster-document-type-supported",
		"sides-default", "sides-supported", "uri-authentication-supported",
		"uri-security-supported", "which-jobs-supported",
		// Table 7 printer status attributes.
		"pages-per-minute", "pages-per-minute-color",
		"printer-config-change-date-time", "printer-config-change-time",
		"printer-is-accepting-jobs", "printer-more-info", "printer-state",
		"printer-state-change-date-time", "printer-state-change-time",
		"printer-state-message", "printer-state-reasons",
		"printer-strings-languages-supported", "printer-up-time",
		"printer-uri-supported", "printer-uuid", "queued-job-count",
	} {
		if !printer.Has(name) {
			t.Errorf("printer group is missing required attribute %q", name)
		}
	}
	if a := printer.Get("job-resolvers-supported"); a == nil {
		t.Error("job-resolvers-supported is missing")
	} else if a.Tag != ipp.TagNoValue {
		t.Errorf("job-resolvers-supported tag = 0x%02x, want no-value (0x%02x)", a.Tag, ipp.TagNoValue)
	}

	lines := env.logLines()
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want 1: %q", len(lines), env.logText())
	}
	line := lines[0]
	wantPrefix := "ipp probe: op=Get-Printer-Attributes ipp=2.0 request-id=7 format=none size=0 attrs="
	if !strings.HasPrefix(line, wantPrefix) {
		t.Errorf("log line = %q, want prefix %q", line, wantPrefix)
	}
	for _, name := range []string{"attributes-charset", "attributes-natural-language", "printer-uri"} {
		if !strings.Contains(line, name) {
			t.Errorf("log line does not list attribute %q: %q", name, line)
		}
	}
	logText := env.logText()
	for _, secret := range []string{"probe-secret-token", "/print/", "probe.example", "header-secret-value", "secret-cookie"} {
		if strings.Contains(logText, secret) {
			t.Errorf("log contains %q: %q", secret, logText)
		}
	}

	// requested-attributes subset is honoured.
	subset := &ipp.Request{
		Message: ipp.Message{
			Version:   ipp.Version{Major: 2, Minor: 0},
			RequestID: 8,
			Groups: []*ipp.Group{tpBaseOperation(
				tpKeyword("requested-attributes", "printer-name", "document-format-supported"),
			)},
		},
		Operation: ipp.OpGetPrinterAttributes,
	}
	resp = env.do(subset, nil, "", nil)
	if resp.Status != ipp.StatusSuccessfulOK {
		t.Fatalf("subset status = 0x%04x, want success", resp.Status)
	}
	printer = resp.Group(ipp.DelimiterPrinter)
	if printer == nil {
		t.Fatal("subset response has no printer group")
	}
	if len(printer.Attributes) != 2 {
		t.Errorf("subset printer attributes = %d, want 2", len(printer.Attributes))
	}
	if !printer.Has("printer-name") || !printer.Has("document-format-supported") {
		t.Errorf("subset response is missing a requested attribute")
	}
	if printer.Has("printer-make-and-model") || printer.Has("media-supported") {
		t.Errorf("subset response includes an attribute that was not requested")
	}

	// Group keyword "job-template" returns job template attributes only.
	templateReq := &ipp.Request{
		Message: ipp.Message{
			Version:   ipp.Version{Major: 1, Minor: 1},
			RequestID: 9,
			Groups: []*ipp.Group{tpBaseOperation(
				tpKeyword("requested-attributes", "job-template"),
			)},
		},
		Operation: ipp.OpGetPrinterAttributes,
	}
	resp = env.do(templateReq, nil, "", nil)
	printer = resp.Group(ipp.DelimiterPrinter)
	if printer == nil {
		t.Fatal("job-template response has no printer group")
	}
	if !printer.Has("sides-supported") || !printer.Has("copies-supported") {
		t.Errorf("job-template response is missing job template attributes")
	}
	if printer.Has("printer-name") {
		t.Errorf("job-template response includes a non-job-template attribute")
	}

	// Group keyword "printer-description" returns printer description
	// attributes only, not job-template attributes.
	descriptionReq := &ipp.Request{
		Message: ipp.Message{
			Version:   ipp.Version{Major: 1, Minor: 1},
			RequestID: 10,
			Groups: []*ipp.Group{tpBaseOperation(
				tpKeyword("requested-attributes", "printer-description"),
			)},
		},
		Operation: ipp.OpGetPrinterAttributes,
	}
	resp = env.do(descriptionReq, nil, "", nil)
	if resp.Status != ipp.StatusSuccessfulOK {
		t.Fatalf("printer-description status = 0x%04x, want success", resp.Status)
	}
	printer = resp.Group(ipp.DelimiterPrinter)
	if printer == nil {
		t.Fatal("printer-description response has no printer group")
	}
	if !printer.Has("printer-name") || !printer.Has("document-format-supported") {
		t.Errorf("printer-description response is missing printer description attributes")
	}
	for _, name := range []string{
		"copies-default", "copies-supported", "sides-default", "sides-supported",
		"media-default", "media-supported", "finishings-default",
	} {
		if printer.Has(name) {
			t.Errorf("printer-description response includes job-template attribute %q", name)
		}
	}
}

func TestIPPProbePrintJobLogsNamesFormatAndSizeOnly(t *testing.T) {
	env := newProbeTestEnv(t)
	dataDir := t.TempDir()
	t.Setenv("TMPDIR", dataDir)
	t.Setenv("TMP", dataDir)
	t.Setenv("TEMP", dataDir)
	documents := []struct {
		format string
		doc    []byte
		marker string
	}{
		{format: "application/pdf", doc: makeTestPDF(1), marker: "%PDF"},
		{format: "image/pwg-raster", doc: []byte("PWG-RASTER-DOCUMENT-SECRET-MARKER-0123456789"), marker: "PWG-RASTER-DOCUMENT-SECRET-MARKER"},
	}

	for i, tc := range documents {
		reqID := int32(12 + i)
		req := &ipp.Request{
			Message: ipp.Message{
				Version:   ipp.Version{Major: 2, Minor: 0},
				RequestID: reqID,
				Groups: []*ipp.Group{tpBaseOperation(
					tpStr(ipp.TagNameWithoutLanguage, "requesting-user-name", "harbour-user-secret"),
					tpStr(ipp.TagNameWithoutLanguage, "job-name", "private-report-name.pdf"),
					tpStr(ipp.TagMimeMediaType, "document-format", tc.format),
					tpInt("copies", 2),
					tpKeyword("sides", "two-sided-long-edge"),
					tpKeyword("print-color-mode", "monochrome"),
					tpKeyword("media", "iso_a4_210x297mm"),
				)},
			},
			Operation: ipp.OpPrintJob,
		}
		resp := env.do(req, tc.doc, "/print/probe-secret-token", map[string]string{
			"X-Secret-Header": "header-secret-value",
		})
		if resp.Status != ipp.StatusSuccessfulOK {
			t.Fatalf("%s: status = 0x%04x, want success", tc.format, resp.Status)
		}
		job := resp.Group(ipp.DelimiterJob)
		if job == nil {
			t.Fatalf("%s: response has no job group", tc.format)
		}
		tpRequireEnum(t, job, "job-state", 9)
		tpRequireContains(t, job.Get("job-state-reasons"), "job-completed-successfully")
		if id, ok := job.Int("job-id"); !ok || id <= 0 {
			t.Errorf("%s: job-id = %d (ok=%v), want positive", tc.format, id, ok)
		}
		if uri, ok := job.URI("job-uri"); !ok || uri == "" {
			t.Errorf("%s: job-uri missing", tc.format)
		}

		lines := env.logLines()
		if len(lines) != i+1 {
			t.Fatalf("%s: log lines = %d, want %d", tc.format, len(lines), i+1)
		}
		line := lines[i]
		wantPrefix := "ipp probe: op=Print-Job ipp=2.0 request-id=" + strconv.Itoa(int(reqID)) +
			" format=" + tc.format + " size=" + strconv.Itoa(len(tc.doc)) + " attrs="
		if !strings.HasPrefix(line, wantPrefix) {
			t.Errorf("%s: log line = %q, want prefix %q", tc.format, line, wantPrefix)
		}
		for _, name := range []string{
			"attributes-charset", "attributes-natural-language", "printer-uri",
			"requesting-user-name", "job-name", "document-format", "copies",
			"sides", "print-color-mode", "media",
		} {
			if !strings.Contains(line, name) {
				t.Errorf("%s: log line does not list attribute name %q: %q", tc.format, name, line)
			}
		}
	}

	logText := env.logText()
	for _, forbidden := range []string{
		"%PDF", "PWG-RASTER-DOCUMENT-SECRET-MARKER",
		"private-report-name", "harbour-user-secret",
		"two-sided-long-edge", "monochrome", "iso_a4_210x297mm",
		"probe-secret-token", "/print/", "probe.example", "header-secret-value",
		"copies=", "sides=", "print-color-mode=", "media=", "job-name=", "document-format=",
	} {
		if strings.Contains(logText, forbidden) {
			t.Errorf("probe log contains forbidden text %q: %q", forbidden, logText)
		}
	}

	// Only the named log file exists in the probe directory, and nothing is
	// written to the temp/data directory.
	entries, err := os.ReadDir(env.dir)
	if err != nil {
		t.Fatalf("ReadDir(probe dir) error = %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "probe.log" {
		t.Errorf("probe dir entries = %v, want only probe.log", entries)
	}
	tempEntries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatalf("ReadDir(data dir) error = %v", err)
	}
	if len(tempEntries) != 0 {
		t.Errorf("data/temp dir is not empty: %v", tempEntries)
	}
}

func TestIPPProbeCreateJobSendDocumentAndJobOperations(t *testing.T) {
	env := newProbeTestEnv(t)

	create := &ipp.Request{
		Message: ipp.Message{
			Version:   ipp.Version{Major: 2, Minor: 0},
			RequestID: 20,
			Groups: []*ipp.Group{tpBaseOperation(
				tpStr(ipp.TagNameWithoutLanguage, "job-name", "private-create-name"),
			)},
		},
		Operation: ipp.OpCreateJob,
	}
	resp := env.do(create, nil, "", nil)
	if resp.Status != ipp.StatusSuccessfulOK {
		t.Fatalf("Create-Job status = 0x%04x, want success", resp.Status)
	}
	job := resp.Group(ipp.DelimiterJob)
	if job == nil {
		t.Fatal("Create-Job response has no job group")
	}
	tpRequireEnum(t, job, "job-state", 3)
	jobID, ok := job.Int("job-id")
	if !ok || jobID <= 0 {
		t.Fatalf("Create-Job job-id = %d (ok=%v), want positive", jobID, ok)
	}

	doc := []byte("SEND-DOCUMENT-SECRET-BYTES-0123456789")
	send := &ipp.Request{
		Message: ipp.Message{
			Version:   ipp.Version{Major: 2, Minor: 0},
			RequestID: 21,
			Groups: []*ipp.Group{tpBaseOperation(
				tpInt("job-id", jobID),
				tpBool("last-document", true),
				tpStr(ipp.TagMimeMediaType, "document-format", "image/pwg-raster"),
			)},
		},
		Operation: ipp.OpSendDocument,
	}
	resp = env.do(send, doc, "", nil)
	if resp.Status != ipp.StatusSuccessfulOK {
		t.Fatalf("Send-Document status = 0x%04x, want success", resp.Status)
	}
	job = resp.Group(ipp.DelimiterJob)
	if job == nil {
		t.Fatal("Send-Document response has no job group")
	}
	tpRequireEnum(t, job, "job-state", 9)
	tpRequireContains(t, job.Get("job-state-reasons"), "job-completed-successfully")
	if id, ok := job.Int("job-id"); !ok || id != jobID {
		t.Errorf("Send-Document job-id = %d (ok=%v), want %d", id, ok, jobID)
	}

	getAttr := &ipp.Request{
		Message: ipp.Message{
			Version:   ipp.Version{Major: 2, Minor: 0},
			RequestID: 22,
			Groups: []*ipp.Group{tpBaseOperation(
				tpInt("job-id", jobID),
				tpKeyword("requested-attributes", "job-state", "job-state-reasons"),
			)},
		},
		Operation: ipp.OpGetJobAttributes,
	}
	resp = env.do(getAttr, nil, "", nil)
	if resp.Status != ipp.StatusSuccessfulOK {
		t.Fatalf("Get-Job-Attributes status = 0x%04x, want success", resp.Status)
	}
	job = resp.Group(ipp.DelimiterJob)
	if job == nil {
		t.Fatal("Get-Job-Attributes response has no job group")
	}
	tpRequireEnum(t, job, "job-state", 9)
	tpRequireContains(t, job.Get("job-state-reasons"), "job-completed-successfully")

	getJobs := &ipp.Request{
		Message: ipp.Message{
			Version:   ipp.Version{Major: 2, Minor: 0},
			RequestID: 23,
			Groups:    []*ipp.Group{tpBaseOperation(tpKeyword("which-jobs", "completed"))},
		},
		Operation: ipp.OpGetJobs,
	}
	resp = env.do(getJobs, nil, "", nil)
	if resp.Status != ipp.StatusSuccessfulOK {
		t.Fatalf("Get-Jobs status = 0x%04x, want success", resp.Status)
	}
	if job = resp.Group(ipp.DelimiterJob); job == nil {
		t.Fatal("Get-Jobs response has no job group")
	}
	tpRequireEnum(t, job, "job-state", 9)

	cancel := &ipp.Request{
		Message: ipp.Message{
			Version:   ipp.Version{Major: 2, Minor: 0},
			RequestID: 24,
			Groups:    []*ipp.Group{tpBaseOperation(tpInt("job-id", jobID))},
		},
		Operation: ipp.OpCancelJob,
	}
	resp = env.do(cancel, nil, "", nil)
	if resp.Status != ipp.StatusSuccessfulOK {
		t.Fatalf("Cancel-Job status = 0x%04x, want success", resp.Status)
	}

	lines := env.logLines()
	if len(lines) != 5 {
		t.Fatalf("log lines = %d, want 5: %q", len(lines), env.logText())
	}
	if !strings.HasPrefix(lines[0], "ipp probe: op=Create-Job ipp=2.0 request-id=20 format=none size=0 attrs=") {
		t.Errorf("Create-Job log line = %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "ipp probe: op=Send-Document ipp=2.0 request-id=21 format=image/pwg-raster size="+strconv.Itoa(len(doc))+" attrs=") {
		t.Errorf("Send-Document log line = %q", lines[1])
	}
	for _, name := range []string{"job-id", "last-document", "document-format"} {
		if !strings.Contains(lines[1], name) {
			t.Errorf("Send-Document log line is missing attribute name %q: %q", name, lines[1])
		}
	}
	if !strings.HasPrefix(lines[2], "ipp probe: op=Get-Job-Attributes ipp=2.0 request-id=22 format=none size=0 attrs=") {
		t.Errorf("Get-Job-Attributes log line = %q", lines[2])
	}
	if !strings.HasPrefix(lines[3], "ipp probe: op=Get-Jobs ipp=2.0 request-id=23 format=none size=0 attrs=") {
		t.Errorf("Get-Jobs log line = %q", lines[3])
	}
	if !strings.HasPrefix(lines[4], "ipp probe: op=Cancel-Job ipp=2.0 request-id=24 format=none size=0 attrs=") {
		t.Errorf("Cancel-Job log line = %q", lines[4])
	}
	logText := env.logText()
	for _, forbidden := range []string{"SEND-DOCUMENT-SECRET-BYTES", "private-create-name", "probe-secret-token", "/print/"} {
		if strings.Contains(logText, forbidden) {
			t.Errorf("probe log contains forbidden text %q: %q", forbidden, logText)
		}
	}
}

func TestIPPProbeValidateJob(t *testing.T) {
	env := newProbeTestEnv(t)
	req := &ipp.Request{
		Message: ipp.Message{
			Version:   ipp.Version{Major: 1, Minor: 1},
			RequestID: 30,
			Groups: []*ipp.Group{tpBaseOperation(
				tpStr(ipp.TagMimeMediaType, "document-format", "image/urf"),
				tpStr(ipp.TagNameWithoutLanguage, "job-name", "private-validate-name"),
				tpInt("copies", 5),
			)},
		},
		Operation: ipp.OpValidateJob,
	}
	resp := env.do(req, nil, "", nil)
	if resp.Status != ipp.StatusSuccessfulOK {
		t.Fatalf("Validate-Job status = 0x%04x, want success", resp.Status)
	}
	if resp.Group(ipp.DelimiterJob) != nil {
		t.Errorf("Validate-Job response has a job group")
	}
	lines := env.logLines()
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want 1", len(lines))
	}
	if !strings.HasPrefix(lines[0], "ipp probe: op=Validate-Job ipp=1.1 request-id=30 format=image/urf size=0 attrs=") {
		t.Errorf("Validate-Job log line = %q", lines[0])
	}
	if strings.Contains(lines[0], "private-validate-name") {
		t.Errorf("Validate-Job log line contains a job-name value: %q", lines[0])
	}
}

func TestIPPProbeMalformedAndUnsupportedVersion(t *testing.T) {
	env := newProbeTestEnv(t)

	header := func(major, minor byte, op uint16, reqID int32) []byte {
		b := []byte{major, minor, byte(op >> 8), byte(op)}
		var id [4]byte
		binary.BigEndian.PutUint32(id[:], uint32(reqID))
		return append(b, id[:]...)
	}

	cases := []struct {
		name       string
		body       []byte
		wantStatus ipp.StatusCode
		wantID     int32
	}{
		{name: "empty", body: nil, wantStatus: ipp.StatusClientErrorBadRequest, wantID: 1},
		{name: "short header", body: []byte{2, 0, 0, 2}, wantStatus: ipp.StatusClientErrorBadRequest, wantID: 1},
		{name: "truncated attributes", body: append(header(2, 0, uint16(ipp.OpPrintJob), 5), 0x41, 0, 5, 'a', 'b', 'c'), wantStatus: ipp.StatusClientErrorBadRequest, wantID: 5},
		{name: "missing end tag", body: header(2, 0, uint16(ipp.OpGetPrinterAttributes), 6), wantStatus: ipp.StatusClientErrorBadRequest, wantID: 6},
		{name: "unsupported version", body: append(header(200, 0, uint16(ipp.OpGetPrinterAttributes), 42), byte(ipp.DelimiterEndOfAttributes)), wantStatus: ipp.StatusServerErrorVersionNotSupported, wantID: 42},
		{name: "version zero", body: append(header(0, 0, uint16(ipp.OpPrintJob), 43), byte(ipp.DelimiterEndOfAttributes)), wantStatus: ipp.StatusServerErrorVersionNotSupported, wantID: 43},
	}

	for _, tc := range cases {
		httpResp, resp := env.postRaw("/print/probe-secret-token", tc.body)
		if httpResp.StatusCode != http.StatusOK {
			t.Fatalf("%s: HTTP status = %d, want 200", tc.name, httpResp.StatusCode)
		}
		if resp == nil {
			t.Fatalf("%s: response could not be decoded", tc.name)
		}
		if resp.Status != tc.wantStatus {
			t.Errorf("%s: status = 0x%04x, want 0x%04x", tc.name, resp.Status, tc.wantStatus)
		}
		if resp.RequestID != tc.wantID {
			t.Errorf("%s: request-id = %d, want %d", tc.name, resp.RequestID, tc.wantID)
		}
	}

	// Non-POST and non-/print paths are plain HTTP errors.
	getResp, err := env.client.Get(env.srv.URL + "/print/probe-secret-token")
	if err != nil {
		t.Fatalf("GET error = %v", err)
	}
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET status = %d, want 405", getResp.StatusCode)
	}
	notFound, err := env.client.Post(env.srv.URL+"/other", "application/ipp", bytes.NewReader(nil))
	if err != nil {
		t.Fatalf("POST /other error = %v", err)
	}
	notFound.Body.Close()
	if notFound.StatusCode != http.StatusNotFound {
		t.Errorf("POST /other status = %d, want 404", notFound.StatusCode)
	}
}

func TestIPPProbeOversizedDocumentRefused(t *testing.T) {
	env := newProbeTestEnvWithLimit(t, 1024)
	dataDir := t.TempDir()
	t.Setenv("TMPDIR", dataDir)
	t.Setenv("TMP", dataDir)
	t.Setenv("TEMP", dataDir)

	doc := append([]byte("OVERSIZED-DOCUMENT-MARKER"), bytes.Repeat([]byte("A"), 4096)...)
	req := &ipp.Request{
		Message: ipp.Message{
			Version:   ipp.Version{Major: 2, Minor: 0},
			RequestID: 50,
			Groups: []*ipp.Group{tpBaseOperation(
				tpStr(ipp.TagMimeMediaType, "document-format", "application/pdf"),
			)},
		},
		Operation: ipp.OpPrintJob,
	}
	resp := env.do(req, doc, "", nil)
	if resp.Status != ipp.StatusClientErrorRequestEntityTooLarge {
		t.Fatalf("status = 0x%04x, want request-entity-too-large", resp.Status)
	}
	if resp.Group(ipp.DelimiterJob) != nil {
		t.Errorf("oversized response has a job group")
	}

	lines := env.logLines()
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want 1", len(lines))
	}
	if !strings.HasPrefix(lines[0], "ipp probe: op=Print-Job ipp=2.0 request-id=50 format=application/pdf size=") {
		t.Errorf("oversized log line = %q", lines[0])
	}
	if strings.Contains(lines[0], "OVERSIZED-DOCUMENT-MARKER") {
		t.Errorf("oversized log line contains document bytes: %q", lines[0])
	}
	// The counted size must be above the limit and no larger than the body.
	sizeField := lines[0][strings.Index(lines[0], "size=")+len("size="):]
	if i := strings.IndexByte(sizeField, ' '); i >= 0 {
		sizeField = sizeField[:i]
	}
	n, err := strconv.Atoi(sizeField)
	if err != nil || n <= 1024 || n > len(doc) {
		t.Errorf("logged size = %q (err=%v), want 1025..%d", sizeField, err, len(doc))
	}

	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatalf("ReadDir(data dir) error = %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("data/temp dir is not empty: %v", entries)
	}
}

func TestIPPProbeLogFileIsAppendedAndPrivate(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "probe.log")
	if err := os.WriteFile(logPath, []byte("existing-line\n"), 0600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	f, err := openProbeLog(logPath)
	if err != nil {
		t.Fatalf("openProbeLog() error = %v", err)
	}
	p := newIPPProbe(f, maxProbeDocumentBytes)
	srv := httptest.NewServer(p)
	t.Cleanup(func() {
		srv.Close()
		_ = f.Close()
	})
	env := &probeTestEnv{t: t, dir: dir, logPath: logPath, logFile: f, probe: p, srv: srv, client: srv.Client()}

	req := &ipp.Request{
		Message: ipp.Message{
			Version:   ipp.Version{Major: 2, Minor: 0},
			RequestID: 60,
			Groups:    []*ipp.Group{tpBaseOperation()},
		},
		Operation: ipp.OpGetPrinterAttributes,
	}
	resp := env.do(req, nil, "", nil)
	if resp.Status != ipp.StatusSuccessfulOK {
		t.Fatalf("status = 0x%04x, want success", resp.Status)
	}
	lines := env.logLines()
	if len(lines) != 2 {
		t.Fatalf("log lines = %d, want 2: %q", len(lines), env.logText())
	}
	if lines[0] != "existing-line" {
		t.Errorf("first log line = %q, want existing-line", lines[0])
	}
	if !strings.HasPrefix(lines[1], "ipp probe: op=Get-Printer-Attributes ") {
		t.Errorf("second log line = %q", lines[1])
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(logPath)
		if err != nil {
			t.Fatalf("Stat(log) error = %v", err)
		}
		if info.Mode().Perm()&0077 != 0 {
			t.Errorf("probe log mode = %o, want no group/other access", info.Mode().Perm())
		}
	}
}

func TestIPPProbeFlagRefusals(t *testing.T) {
	var out, errOut bytes.Buffer
	logPath := filepath.Join(t.TempDir(), "probe.log")
	code := run([]string{"-ipp-probe", logPath, "-config", "config.json"}, strings.NewReader(""), &out, &errOut)
	if code == 0 {
		t.Fatal("run(-ipp-probe with -config) = 0, want refusal")
	}
	if !strings.Contains(errOut.String(), "-ipp-probe cannot be used with -config") {
		t.Errorf("stderr = %q, want refusal message", errOut.String())
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Errorf("probe log file was created despite refusal")
	}

	errOut.Reset()
	badPath := filepath.Join(t.TempDir(), "missing-dir", "probe.log")
	code = run([]string{"-ipp-probe", badPath, "-listen", "127.0.0.1:0"}, strings.NewReader(""), &out, &errOut)
	if code == 0 {
		t.Fatal("run(-ipp-probe with unopenable log path) = 0, want refusal")
	}
	if !strings.Contains(errOut.String(), "probe log file could not be opened") {
		t.Errorf("stderr = %q, want log file error", errOut.String())
	}

	errOut.Reset()
	code = run([]string{"-ipp-probe", logPath, "-cert", "cert.pem", "-listen", "127.0.0.1:0"}, strings.NewReader(""), &out, &errOut)
	if code == 0 {
		t.Fatal("run(-ipp-probe with cert but no key) = 0, want refusal")
	}
	if !strings.Contains(errOut.String(), "both -cert and -key") {
		t.Errorf("stderr = %q, want cert/key error", errOut.String())
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Errorf("probe log file was created despite cert/key refusal")
	}
}

func TestIPPProbeMissingDocumentFormatLoggedAsNone(t *testing.T) {
	env := newProbeTestEnv(t)

	cases := []struct {
		name       string
		op         ipp.OperationID
		reqID      int32
		format     string
		doc        []byte
		wantFormat string
	}{
		{name: "print-job without format", op: ipp.OpPrintJob, reqID: 70, doc: []byte("abc"), wantFormat: "none"},
		{name: "print-job with format", op: ipp.OpPrintJob, reqID: 71, format: "application/pdf", doc: []byte("xyz"), wantFormat: "application/pdf"},
		{name: "validate-job without format", op: ipp.OpValidateJob, reqID: 72, wantFormat: "none"},
		{name: "create-job without format", op: ipp.OpCreateJob, reqID: 73, wantFormat: "none"},
		{name: "get-printer-attributes without format", op: ipp.OpGetPrinterAttributes, reqID: 74, wantFormat: "none"},
	}
	for i, tc := range cases {
		extra := []ipp.Attribute{}
		if tc.format != "" {
			extra = append(extra, tpStr(ipp.TagMimeMediaType, "document-format", tc.format))
		}
		req := &ipp.Request{
			Message: ipp.Message{
				Version:   ipp.Version{Major: 2, Minor: 0},
				RequestID: tc.reqID,
				Groups:    []*ipp.Group{tpBaseOperation(extra...)},
			},
			Operation: tc.op,
		}
		resp := env.do(req, tc.doc, "", nil)
		if resp.Status != ipp.StatusSuccessfulOK {
			t.Fatalf("%s: status = 0x%04x, want success", tc.name, resp.Status)
		}
		lines := env.logLines()
		if len(lines) != i+1 {
			t.Fatalf("%s: log lines = %d, want %d", tc.name, len(lines), i+1)
		}
		wantPrefix := "ipp probe: op=" + probeOperationName(tc.op) +
			" ipp=2.0 request-id=" + strconv.Itoa(int(tc.reqID)) +
			" format=" + tc.wantFormat +
			" size=" + strconv.Itoa(len(tc.doc)) + " attrs="
		if !strings.HasPrefix(lines[i], wantPrefix) {
			t.Errorf("%s: log line = %q, want prefix %q", tc.name, lines[i], wantPrefix)
		}
	}
}

func TestIPPProbeLogsGroupAttributeNamesNotValues(t *testing.T) {
	env := newProbeTestEnv(t)
	req := &ipp.Request{
		Message: ipp.Message{
			Version:   ipp.Version{Major: 2, Minor: 0},
			RequestID: 80,
			Groups: []*ipp.Group{
				tpBaseOperation(),
				{Tag: ipp.DelimiterJob, Attributes: []ipp.Attribute{
					tpStr(ipp.TagNameWithoutLanguage, "job-name", "job-group-secret-value"),
					tpKeyword("job-state-reasons", "job-group-reason-secret"),
				}},
				{Tag: ipp.DelimiterPrinter, Attributes: []ipp.Attribute{
					tpStr(ipp.TagTextWithoutLanguage, "printer-location", "printer-group-secret-value"),
					tpStr(ipp.TagTextWithoutLanguage, "printer-info", "printer-info-secret-value"),
				}},
				{Tag: ipp.DelimiterUnsupported, Attributes: []ipp.Attribute{
					tpKeyword("unsupported-secret-attribute", "unsupported-secret-value"),
				}},
			},
		},
		Operation: ipp.OpGetPrinterAttributes,
	}
	resp := env.do(req, nil, "", nil)
	if resp.Status != ipp.StatusSuccessfulOK {
		t.Fatalf("status = 0x%04x, want success", resp.Status)
	}
	lines := env.logLines()
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want 1: %q", len(lines), env.logText())
	}
	line := lines[0]
	for _, name := range []string{
		"job-name", "job-state-reasons", "printer-location", "printer-info",
	} {
		if !strings.Contains(line, name) {
			t.Errorf("log line does not list attribute name %q: %q", name, line)
		}
	}
	if strings.Contains(line, "unsupported-secret-attribute") {
		t.Errorf("log line lists the unsupported group attribute: %q", line)
	}
	for _, value := range []string{
		"job-group-secret-value", "job-group-reason-secret",
		"printer-group-secret-value", "printer-info-secret-value",
		"unsupported-secret-value", "probe-secret-token", "/print/", "probe.example",
	} {
		if strings.Contains(line, value) {
			t.Errorf("log line contains attribute value %q: %q", value, line)
		}
	}
}

func TestIPPProbePlainHTTPListenRefusals(t *testing.T) {
	for _, listen := range []string{"127.0.0.1:631", "127.0.0.1:0", "[::1]:631", "localhost:631"} {
		if err := validateProbeListen(listen, "", ""); err != nil {
			t.Errorf("validateProbeListen(%q, plain HTTP) = %v, want nil", listen, err)
		}
	}
	for _, listen := range []string{"0.0.0.0:631", ":631", "probe.example:631"} {
		if err := validateProbeListen(listen, "", ""); err == nil {
			t.Errorf("validateProbeListen(%q, plain HTTP) = nil, want refusal", listen)
		}
	}
	if err := validateProbeListen("0.0.0.0:631", "cert.pem", "key.pem"); err != nil {
		t.Errorf("validateProbeListen(non-loopback with TLS) = %v, want nil", err)
	}
	if err := validateProbeListen("127.0.0.1:631", "cert.pem", ""); err == nil {
		t.Error("validateProbeListen(cert only) = nil, want refusal")
	}
	if err := validateProbeListen("127.0.0.1:631", "", "key.pem"); err == nil {
		t.Error("validateProbeListen(key only) = nil, want refusal")
	}

	var out, errOut bytes.Buffer
	logPath := filepath.Join(t.TempDir(), "probe.log")
	code := run([]string{"-ipp-probe", logPath, "-listen", "0.0.0.0:0"}, strings.NewReader(""), &out, &errOut)
	if code == 0 {
		t.Fatal("run(-ipp-probe plain HTTP on 0.0.0.0) = 0, want refusal")
	}
	if !strings.Contains(errOut.String(), "plain HTTP") {
		t.Errorf("stderr = %q, want plain HTTP refusal", errOut.String())
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Errorf("probe log file was created despite plain HTTP refusal")
	}

	errOut.Reset()
	code = run([]string{"-ipp-probe", logPath, "-listen", "127.0.0.1:0", "-key", "key.pem"}, strings.NewReader(""), &out, &errOut)
	if code == 0 {
		t.Fatal("run(-ipp-probe with key but no cert) = 0, want refusal")
	}
	if !strings.Contains(errOut.String(), "both -cert and -key") {
		t.Errorf("stderr = %q, want cert/key error", errOut.String())
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Errorf("probe log file was created despite key-only refusal")
	}
}
