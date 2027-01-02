// Package ipp encodes and decodes IPP messages as defined by RFC 8010.
//
// It is written as a parser for untrusted network input (tier C). The
// attribute section is limited to MaxSectionBytes, lengths are checked
// against the remaining section budget before anything is allocated,
// collections are skipped opaquely with a bounded depth, and errors never
// include attribute values or document data. The package uses the standard
// library only.
package ipp

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
)

// Limits applied to untrusted input.
const (
	// MaxSectionBytes is the largest attribute section accepted, counted
	// from the byte after the 8-byte header through the end-of-attributes
	// tag. Document data after that tag is not counted.
	MaxSectionBytes = 1 << 20

	// MaxAttributes is the largest number of attributes accepted in one
	// message.
	MaxAttributes = 4096

	// MaxGroups is the largest number of attribute groups accepted in one
	// message.
	MaxGroups = 64

	// MaxCollectionDepth is the largest nesting of begCollection values
	// that is skipped before the message is rejected.
	MaxCollectionDepth = 16

	// MaxNameLength is the largest attribute name length allowed by the
	// IPP keyword syntax.
	MaxNameLength = 255

	// MaxValueLength is the largest value length that fits in the signed
	// 16-bit value-length field (RFC 8010 section 3.8).
	MaxValueLength = 32767
)

// Errors returned by this package. They are plain Go errors and never carry
// an attribute value, an attribute name or document data.
var (
	ErrTruncated          = errors.New("ipp: truncated message")
	ErrSectionTooLarge    = errors.New("ipp: attribute section too large")
	ErrUnsupportedVersion = errors.New("ipp: unsupported version")
	ErrInvalidRequestID   = errors.New("ipp: request-id must be positive")
	ErrMalformed          = errors.New("ipp: malformed message")
	ErrBadDelimiter       = errors.New("ipp: unexpected delimiter tag")
	ErrBadNameLength      = errors.New("ipp: invalid attribute name length")
	ErrBadValueLength     = errors.New("ipp: invalid attribute value length")
	ErrTooManyGroups      = errors.New("ipp: too many attribute groups")
	ErrTooManyAttributes  = errors.New("ipp: too many attributes")
	ErrCollectionTooDeep  = errors.New("ipp: collection nesting too deep")
)

// Version is the IPP version number from the message header. Both fields are
// signed bytes on the wire; valid versions have values 0 to 127.
type Version struct {
	Major uint8
	Minor uint8
}

// Supported reports whether the version is one this codec accepts. RFC 8010
// section 9 asks IPP objects to understand requests whose major version is
// greater than 0, so IPP/1.1 and IPP/2.0 are both accepted.
func (v Version) Supported() bool {
	return v.Major >= 1 && v.Major <= 127 && v.Minor <= 127
}

// OperationID is an IPP operation-id value.
type OperationID uint16

// Operation ids defined by RFC 8011.
const (
	OpPrintJob             OperationID = 0x0002
	OpValidateJob          OperationID = 0x0004
	OpCreateJob            OperationID = 0x0005
	OpSendDocument         OperationID = 0x0006
	OpCancelJob            OperationID = 0x0008
	OpGetJobAttributes     OperationID = 0x0009
	OpGetJobs              OperationID = 0x000A
	OpGetPrinterAttributes OperationID = 0x000B
)

// StatusCode is an IPP status-code value.
type StatusCode uint16

// Status codes defined by RFC 8011.
const (
	StatusSuccessfulOK                              StatusCode = 0x0000
	StatusClientErrorBadRequest                     StatusCode = 0x0400
	StatusClientErrorNotAuthorized                  StatusCode = 0x0403
	StatusClientErrorNotPossible                    StatusCode = 0x0404
	StatusClientErrorNotFound                       StatusCode = 0x0406
	StatusClientErrorRequestEntityTooLarge          StatusCode = 0x0408
	StatusClientErrorDocumentFormatNotSupported     StatusCode = 0x040A
	StatusClientErrorAttributesOrValuesNotSupported StatusCode = 0x040B
	StatusClientErrorDocumentFormatError            StatusCode = 0x0411
	StatusServerErrorInternalError                  StatusCode = 0x0500
	StatusServerErrorOperationNotSupported          StatusCode = 0x0501
	StatusServerErrorServiceUnavailable             StatusCode = 0x0502
	StatusServerErrorVersionNotSupported            StatusCode = 0x0503
	StatusServerErrorNotAcceptingJobs               StatusCode = 0x0506
	StatusServerErrorBusy                           StatusCode = 0x0507
	StatusServerErrorMultipleDocumentJobsNotSupported StatusCode = 0x0509
)

// DelimiterTag starts an attribute group or ends the attributes. Delimiter
// tags are the values 0x00 through 0x0F (RFC 8010 section 3.5.1).
type DelimiterTag uint8

// Delimiter tags defined by RFC 8010.
const (
	DelimiterOperation       DelimiterTag = 0x01
	DelimiterJob             DelimiterTag = 0x02
	DelimiterEndOfAttributes DelimiterTag = 0x03
	DelimiterPrinter         DelimiterTag = 0x04
	DelimiterUnsupported     DelimiterTag = 0x05
)

// ValueTag is the syntax tag of an attribute value. Value tags are the
// values 0x10 through 0xFF (RFC 8010 section 3.5.2).
type ValueTag uint8

// Value tags defined by RFC 8010 and registered with IANA. Unknown tags are
// still parsed and kept as opaque bytes.
const (
	TagUnsupported ValueTag = 0x10 // out-of-band: unsupported
	TagDefault     ValueTag = 0x11 // out-of-band: unassigned in RFC 8010
	TagUnknown     ValueTag = 0x12 // out-of-band: unknown
	TagNoValue     ValueTag = 0x13 // out-of-band: no-value

	TagInteger            ValueTag = 0x21
	TagBoolean            ValueTag = 0x22
	TagEnum               ValueTag = 0x23
	TagOctetString        ValueTag = 0x30
	TagDateTime           ValueTag = 0x31
	TagResolution         ValueTag = 0x32
	TagRangeOfInteger     ValueTag = 0x33
	TagBegCollection      ValueTag = 0x34
	TagTextWithLanguage   ValueTag = 0x35
	TagNameWithLanguage   ValueTag = 0x36
	TagEndCollection      ValueTag = 0x37
	TagTextWithoutLanguage ValueTag = 0x41
	TagNameWithoutLanguage ValueTag = 0x42
	TagKeyword            ValueTag = 0x44
	TagURI                ValueTag = 0x45
	TagURIScheme          ValueTag = 0x46
	TagCharset            ValueTag = 0x47
	TagNaturalLanguage    ValueTag = 0x48
	TagMimeMediaType      ValueTag = 0x49
	TagMemberAttrName     ValueTag = 0x4A
)

// IsOutOfBand reports whether t is one of the out-of-band value tags
// 0x10 through 0x13. RFC 8010 requires out-of-band values to have length 0.
func (t ValueTag) IsOutOfBand() bool {
	return t >= TagUnsupported && t <= TagNoValue
}

// Message holds the fields shared by requests and responses.
type Message struct {
	Version   Version
	RequestID int32
	Groups    []*Group
}

// Group returns the first attribute group with the given delimiter tag, or
// nil if the message has no such group.
func (m *Message) Group(tag DelimiterTag) *Group {
	if m == nil {
		return nil
	}
	for _, g := range m.Groups {
		if g != nil && g.Tag == tag {
			return g
		}
	}
	return nil
}

// Request is an IPP operation request.
type Request struct {
	Message
	Operation OperationID
}

// Response is an IPP operation response.
type Response struct {
	Message
	Status StatusCode
}

// Header is the 8-byte header of an IPP request or response. Valid reports
// whether all eight header bytes could be read; when it is false the other
// fields are zero.
type Header struct {
	Version   Version
	Code      uint16
	RequestID int32
	Valid     bool
}

// ReadRequest reads an IPP request from r. The returned reader yields the
// document data that follows the end-of-attributes tag; that data is never
// copied into the attribute buffer. On success the caller owns the returned
// reader and must drain it or close the underlying connection.
func ReadRequest(r io.Reader) (*Request, io.Reader, error) {
	req, doc, _, err := ReadRequestWithHeader(r)
	return req, doc, err
}

// ReadRequestWithHeader is like ReadRequest but also returns the message
// header whenever its eight bytes could be read, including when the request
// is refused afterwards for an unsupported version, an invalid request-id or
// a malformed attribute section. A server uses the header to answer with the
// caller's request-id and a supported version. When the header itself is
// truncated, Header.Valid is false and the other header fields are zero.
func ReadRequestWithHeader(r io.Reader) (*Request, io.Reader, Header, error) {
	br := newReader(r)
	ver, code, requestID, err := readHeader(br)
	if err != nil {
		return nil, nil, Header{}, err
	}
	hdr := Header{Version: ver, Code: code, RequestID: requestID, Valid: true}
	if !ver.Supported() {
		return nil, nil, hdr, ErrUnsupportedVersion
	}
	if requestID <= 0 {
		return nil, nil, hdr, ErrInvalidRequestID
	}
	groups, err := readGroups(br)
	if err != nil {
		return nil, nil, hdr, err
	}
	req := &Request{
		Message:   Message{Version: ver, RequestID: requestID, Groups: groups},
		Operation: OperationID(code),
	}
	return req, br, hdr, nil
}

// ReadResponse reads an IPP response from r. The returned reader yields any
// data after the end-of-attributes tag.
func ReadResponse(r io.Reader) (*Response, io.Reader, error) {
	br := newReader(r)
	ver, code, requestID, err := readHeader(br)
	if err != nil {
		return nil, nil, err
	}
	if !ver.Supported() {
		return nil, nil, ErrUnsupportedVersion
	}
	if requestID <= 0 {
		return nil, nil, ErrInvalidRequestID
	}
	groups, err := readGroups(br)
	if err != nil {
		return nil, nil, err
	}
	resp := &Response{
		Message: Message{Version: ver, RequestID: requestID, Groups: groups},
		Status:  StatusCode(code),
	}
	return resp, br, nil
}

// WriteRequest writes an IPP request, including the end-of-attributes tag, to
// w. Document data is not part of the request value and must be written by
// the caller after WriteRequest returns.
func WriteRequest(w io.Writer, req *Request) error {
	if req == nil {
		return ErrMalformed
	}
	return writeMessage(w, req.Version, uint16(req.Operation), req.RequestID, req.Groups)
}

// WriteResponse writes an IPP response, including the end-of-attributes tag,
// to w.
func WriteResponse(w io.Writer, resp *Response) error {
	if resp == nil {
		return ErrMalformed
	}
	return writeMessage(w, resp.Version, uint16(resp.Status), resp.RequestID, resp.Groups)
}

// newReader returns a buffered reader with at least 4 bytes of buffer so that
// Peek(3) cannot fail with ErrBufferFull. The same reader is handed back as
// the document reader, so any read-ahead stays with the caller.
func newReader(r io.Reader) *bufio.Reader {
	if br, ok := r.(*bufio.Reader); ok && br.Size() >= 4 {
		return br
	}
	return bufio.NewReaderSize(r, 4096)
}

func readHeader(br *bufio.Reader) (Version, uint16, int32, error) {
	var h [8]byte
	if _, err := io.ReadFull(br, h[:]); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return Version{}, 0, 0, ErrTruncated
		}
		return Version{}, 0, 0, err
	}
	ver := Version{Major: h[0], Minor: h[1]}
	code := binary.BigEndian.Uint16(h[2:4])
	requestID := int32(binary.BigEndian.Uint32(h[4:8]))
	return ver, code, requestID, nil
}

// sectionReader reads the attribute section while enforcing MaxSectionBytes.
// rem is the number of bytes still allowed in the section.
type sectionReader struct {
	br  *bufio.Reader
	rem int64
}

func newSectionReader(br *bufio.Reader) *sectionReader {
	return &sectionReader{br: br, rem: MaxSectionBytes}
}

func (s *sectionReader) readByte() (byte, error) {
	if s.rem <= 0 {
		return 0, ErrSectionTooLarge
	}
	b, err := s.br.ReadByte()
	if err != nil {
		if err == io.EOF {
			return 0, ErrTruncated
		}
		return 0, err
	}
	s.rem--
	return b, nil
}

func (s *sectionReader) readFull(buf []byte) error {
	if int64(len(buf)) > s.rem {
		return ErrSectionTooLarge
	}
	if _, err := io.ReadFull(s.br, buf); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return ErrTruncated
		}
		return err
	}
	s.rem -= int64(len(buf))
	return nil
}

func (s *sectionReader) readUint16() (uint16, error) {
	var b [2]byte
	if err := s.readFull(b[:]); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint16(b[:]), nil
}

// readLength reads a signed 16-bit length field. Negative values are
// returned as negative numbers so callers can reject them.
func (s *sectionReader) readLength() (int, error) {
	n, err := s.readUint16()
	if err != nil {
		return 0, err
	}
	return int(int16(n)), nil
}

// readBytes reads exactly n bytes. It checks n against the remaining section
// budget before allocating, so a declared length can never force a large
// allocation beyond the section limit.
func (s *sectionReader) readBytes(n int) ([]byte, error) {
	if n < 0 {
		return nil, ErrMalformed
	}
	if int64(n) > s.rem {
		return nil, ErrSectionTooLarge
	}
	if n == 0 {
		return []byte{}, nil
	}
	b := make([]byte, n)
	if err := s.readFull(b); err != nil {
		return nil, err
	}
	return b, nil
}

// peek looks ahead without consuming bytes or spending section budget. The
// returned slice has length n whenever the error is nil.
func (s *sectionReader) peek(n int) ([]byte, error) {
	b, err := s.br.Peek(n)
	if err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil, ErrTruncated
		}
		return nil, err
	}
	return b, nil
}

// discard consumes n bytes of the attribute section without storing them. It
// charges the bytes against the section budget before reading anything, so a
// declared length can never force an allocation or an over-budget read.
func (s *sectionReader) discard(n int) error {
	if n < 0 {
		return ErrMalformed
	}
	if int64(n) > s.rem {
		return ErrSectionTooLarge
	}
	if n == 0 {
		return nil
	}
	if _, err := io.CopyN(io.Discard, s.br, int64(n)); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return ErrTruncated
		}
		return err
	}
	s.rem -= int64(n)
	return nil
}

func readGroups(br *bufio.Reader) ([]*Group, error) {
	s := newSectionReader(br)
	var groups []*Group
	var cur *Group
	skipping := false
	var names map[string]struct{}
	groupCount := 0
	attrs := 0
	for {
		head, err := s.peek(1)
		if err != nil {
			return nil, err
		}
		if head[0] < 0x10 {
			if _, err := s.readByte(); err != nil {
				return nil, err
			}
			tag := DelimiterTag(head[0])
			if tag == DelimiterEndOfAttributes {
				return groups, nil
			}
			if tag < 0x01 || tag > 0x0F {
				// 0x00 is reserved and is not a group delimiter.
				return nil, ErrBadDelimiter
			}
			groupCount++
			if groupCount > MaxGroups {
				return nil, ErrTooManyGroups
			}
			names = make(map[string]struct{})
			switch tag {
			case DelimiterOperation, DelimiterJob, DelimiterPrinter, DelimiterUnsupported:
				cur = &Group{Tag: tag}
				groups = append(groups, cur)
				skipping = false
			default:
				// Unknown group delimiter tags 0x06 through 0x0F are skipped
				// whole: the framing and limits are still checked, but the
				// group is not stored and is not an error.
				cur = nil
				skipping = true
			}
			continue
		}
		if cur == nil && !skipping {
			return nil, ErrBadDelimiter
		}
		if attrs >= MaxAttributes {
			return nil, ErrTooManyAttributes
		}
		attrs++
		if skipping {
			name, err := s.skipAttribute(&attrs)
			if err != nil {
				return nil, err
			}
			// RFC 8010 section 3.6: attribute names within a group are unique.
			if _, dup := names[name]; dup {
				return nil, ErrMalformed
			}
			names[name] = struct{}{}
			continue
		}
		attr, err := s.readAttribute(&attrs)
		if err != nil {
			return nil, err
		}
		// RFC 8010 section 3.6: attribute names within a group are unique.
		if _, dup := names[attr.Name]; dup {
			return nil, ErrMalformed
		}
		names[attr.Name] = struct{}{}
		cur.Attributes = append(cur.Attributes, attr)
	}
}

// skipAttribute reads and discards one attribute, including its additional
// values, applying the same framing checks as readAttribute. It returns the
// attribute name so the caller can still reject duplicates. No value bytes
// are retained.
func (s *sectionReader) skipAttribute(attrs *int) (string, error) {
	tagByte, err := s.readByte()
	if err != nil {
		return "", err
	}
	tag := ValueTag(tagByte)
	if tag == TagEndCollection {
		return "", ErrMalformed
	}
	nameLen, err := s.readLength()
	if err != nil {
		return "", err
	}
	if nameLen <= 0 || nameLen > MaxNameLength {
		return "", ErrBadNameLength
	}
	name, err := s.readBytes(nameLen)
	if err != nil {
		return "", err
	}
	if tag == TagBegCollection {
		if err := s.skipCollectionBody(); err != nil {
			return "", err
		}
	} else if err := s.skipValue(tag); err != nil {
		return "", err
	}
	for {
		next, err := s.peek(1)
		if err != nil {
			return "", err
		}
		if next[0] < 0x10 {
			return string(name), nil
		}
		p, err := s.peek(3)
		if err != nil {
			return "", err
		}
		if binary.BigEndian.Uint16(p[1:3]) != 0 {
			return string(name), nil
		}
		// Additional value of the current attribute: name-length is 0.
		if *attrs >= MaxAttributes {
			return "", ErrTooManyAttributes
		}
		*attrs++
		addTagByte, err := s.readByte()
		if err != nil {
			return "", err
		}
		addTag := ValueTag(addTagByte)
		if _, err := s.readLength(); err != nil {
			return "", err
		}
		if addTag == TagEndCollection {
			return "", ErrMalformed
		}
		if tag == TagBegCollection {
			if addTag != TagBegCollection {
				return "", ErrMalformed
			}
			if err := s.skipCollectionBody(); err != nil {
				return "", err
			}
			continue
		}
		if addTag == TagBegCollection {
			return "", ErrMalformed
		}
		if err := s.skipValue(addTag); err != nil {
			return "", err
		}
	}
}

// skipValue mirrors readValue without keeping the value bytes.
func (s *sectionReader) skipValue(tag ValueTag) error {
	n, err := s.readLength()
	if err != nil {
		return err
	}
	if n < 0 || n > MaxValueLength {
		return ErrBadValueLength
	}
	if tag.IsOutOfBand() && n != 0 {
		return ErrBadValueLength
	}
	if tag == TagEndCollection {
		return ErrMalformed
	}
	return s.discard(n)
}

// skipCollectionBody mirrors readCollectionBody without building the body.
// It enforces the same value-length, name-length and nesting limits.
func (s *sectionReader) skipCollectionBody() error {
	n, err := s.readLength()
	if err != nil {
		return err
	}
	if n != 0 {
		return ErrBadValueLength
	}
	depth := 1
	for depth > 0 {
		tag, err := s.readByte()
		if err != nil {
			return err
		}
		if tag < 0x10 {
			return ErrMalformed
		}
		nameLen, err := s.readLength()
		if err != nil {
			return err
		}
		if nameLen < 0 || nameLen > MaxNameLength {
			return ErrBadNameLength
		}
		if err := s.discard(nameLen); err != nil {
			return err
		}
		valLen, err := s.readLength()
		if err != nil {
			return err
		}
		if valLen < 0 || valLen > MaxValueLength {
			return ErrBadValueLength
		}
		switch ValueTag(tag) {
		case TagEndCollection:
			if nameLen != 0 || valLen != 0 {
				return ErrMalformed
			}
			depth--
		case TagBegCollection:
			if valLen != 0 {
				return ErrBadValueLength
			}
			if depth >= MaxCollectionDepth {
				return ErrCollectionTooDeep
			}
			depth++
		default:
			if err := s.discard(valLen); err != nil {
				return err
			}
		}
	}
	return nil
}

// readAttribute reads one attribute, including any additional values that
// follow it. Additional values have a name-length of 0 and may carry their
// own value tag (RFC 8011 section 5.1). Each additional value counts against
// MaxAttributes through attrs.
func (s *sectionReader) readAttribute(attrs *int) (Attribute, error) {
	tagByte, err := s.readByte()
	if err != nil {
		return Attribute{}, err
	}
	tag := ValueTag(tagByte)
	if tag == TagEndCollection {
		return Attribute{}, ErrMalformed
	}
	nameLen, err := s.readLength()
	if err != nil {
		return Attribute{}, err
	}
	if nameLen <= 0 || nameLen > MaxNameLength {
		return Attribute{}, ErrBadNameLength
	}
	name, err := s.readBytes(nameLen)
	if err != nil {
		return Attribute{}, err
	}
	attr := Attribute{Tag: tag, Name: string(name)}
	if tag == TagBegCollection {
		body, err := s.readCollectionBody()
		if err != nil {
			return Attribute{}, err
		}
		attr.Values = [][]byte{body}
		attr.ValueTags = []ValueTag{TagBegCollection}
	} else {
		first, err := s.readValue(tag)
		if err != nil {
			return Attribute{}, err
		}
		attr.Values = [][]byte{first}
		attr.ValueTags = []ValueTag{tag}
	}
	for {
		next, err := s.peek(1)
		if err != nil {
			return Attribute{}, err
		}
		if next[0] < 0x10 {
			return attr, nil
		}
		p, err := s.peek(3)
		if err != nil {
			return Attribute{}, err
		}
		if binary.BigEndian.Uint16(p[1:3]) != 0 {
			return attr, nil
		}
		// Additional value of the current attribute: name-length is 0.
		if *attrs >= MaxAttributes {
			return Attribute{}, ErrTooManyAttributes
		}
		*attrs++
		addTagByte, err := s.readByte()
		if err != nil {
			return Attribute{}, err
		}
		addTag := ValueTag(addTagByte)
		if _, err := s.readLength(); err != nil {
			return Attribute{}, err
		}
		if addTag == TagEndCollection {
			return Attribute{}, ErrMalformed
		}
		if tag == TagBegCollection {
			// RFC 8010 section 3.1.6: another value of a collection
			// attribute starts with begCollection and name-length 0.
			if addTag != TagBegCollection {
				return Attribute{}, ErrMalformed
			}
			body, err := s.readCollectionBody()
			if err != nil {
				return Attribute{}, err
			}
			attr.Values = append(attr.Values, body)
			attr.ValueTags = append(attr.ValueTags, TagBegCollection)
			continue
		}
		if addTag == TagBegCollection {
			return Attribute{}, ErrMalformed
		}
		val, err := s.readValue(addTag)
		if err != nil {
			return Attribute{}, err
		}
		attr.Values = append(attr.Values, val)
		attr.ValueTags = append(attr.ValueTags, addTag)
	}
}

// readValue reads one length-prefixed value. Fixed-size value syntaxes such
// as integer and boolean are not rejected here when their length is wrong:
// they stay opaque and the typed accessors report false instead. Text is not
// checked for UTF-8 either; only the framing lengths are enforced.
func (s *sectionReader) readValue(tag ValueTag) ([]byte, error) {
	n, err := s.readLength()
	if err != nil {
		return nil, err
	}
	if n < 0 || n > MaxValueLength {
		return nil, ErrBadValueLength
	}
	if tag.IsOutOfBand() && n != 0 {
		return nil, ErrBadValueLength
	}
	if tag == TagEndCollection {
		return nil, ErrMalformed
	}
	if int64(n) > s.rem {
		return nil, ErrSectionTooLarge
	}
	return s.readBytes(n)
}

// readCollectionBody consumes a collection after the begCollection tag,
// name-length and name have been read. It returns the opaque bytes that
// follow the begCollection value-length field, including nested member
// attributes and the endCollection trailer, so the value round-trips
// unchanged.
func (s *sectionReader) readCollectionBody() ([]byte, error) {
	n, err := s.readLength()
	if err != nil {
		return nil, err
	}
	if n != 0 {
		return nil, ErrBadValueLength
	}
	var body []byte
	depth := 1
	for depth > 0 {
		tag, err := s.readByte()
		if err != nil {
			return nil, err
		}
		if tag < 0x10 {
			return nil, ErrMalformed
		}
		body = append(body, tag)

		nameLen, err := s.readLength()
		if err != nil {
			return nil, err
		}
		if nameLen < 0 || nameLen > MaxNameLength {
			return nil, ErrBadNameLength
		}
		body = append(body, byte(nameLen>>8), byte(nameLen))
		if nameLen > 0 {
			name, err := s.readBytes(nameLen)
			if err != nil {
				return nil, err
			}
			body = append(body, name...)
		}

		valLen, err := s.readLength()
		if err != nil {
			return nil, err
		}
		if valLen < 0 || valLen > MaxValueLength {
			return nil, ErrBadValueLength
		}
		body = append(body, byte(valLen>>8), byte(valLen))

		switch ValueTag(tag) {
		case TagEndCollection:
			if nameLen != 0 || valLen != 0 {
				return nil, ErrMalformed
			}
			depth--
		case TagBegCollection:
			if valLen != 0 {
				return nil, ErrBadValueLength
			}
			if depth >= MaxCollectionDepth {
				return nil, ErrCollectionTooDeep
			}
			depth++
		default:
			if valLen > 0 {
				val, err := s.readBytes(valLen)
				if err != nil {
					return nil, err
				}
				body = append(body, val...)
			}
		}
	}
	return body, nil
}

func writeMessage(w io.Writer, ver Version, code uint16, requestID int32, groups []*Group) error {
	if !ver.Supported() {
		return ErrUnsupportedVersion
	}
	if requestID <= 0 {
		return ErrInvalidRequestID
	}
	bw := bufio.NewWriter(w)
	var hdr [8]byte
	hdr[0] = ver.Major
	hdr[1] = ver.Minor
	binary.BigEndian.PutUint16(hdr[2:4], code)
	binary.BigEndian.PutUint32(hdr[4:8], uint32(requestID))
	if _, err := bw.Write(hdr[:]); err != nil {
		return err
	}
	if len(groups) > MaxGroups {
		return ErrTooManyGroups
	}
	attrs := 0
	for _, g := range groups {
		if g == nil {
			return ErrMalformed
		}
		if err := writeDelimiter(bw, g.Tag); err != nil {
			return err
		}
		names := make(map[string]struct{}, len(g.Attributes))
		for i := range g.Attributes {
			attrs++
			if attrs > MaxAttributes {
				return ErrTooManyAttributes
			}
			a := &g.Attributes[i]
			if a.Name != "" {
				if _, dup := names[a.Name]; dup {
					return ErrMalformed
				}
				names[a.Name] = struct{}{}
			}
			if err := writeAttribute(bw, a, &attrs); err != nil {
				return err
			}
		}
	}
	if err := bw.WriteByte(byte(DelimiterEndOfAttributes)); err != nil {
		return err
	}
	return bw.Flush()
}

func writeDelimiter(w *bufio.Writer, tag DelimiterTag) error {
	switch tag {
	case DelimiterOperation, DelimiterJob, DelimiterPrinter, DelimiterUnsupported:
		return w.WriteByte(byte(tag))
	default:
		return ErrBadDelimiter
	}
}

func writeAttribute(w *bufio.Writer, a *Attribute, attrs *int) error {
	if a == nil {
		return ErrMalformed
	}
	if len(a.Name) == 0 || len(a.Name) > MaxNameLength {
		return ErrBadNameLength
	}
	if len(a.Values) == 0 {
		return ErrMalformed
	}
	if a.Tag < 0x10 || a.Tag == TagEndCollection {
		return ErrMalformed
	}
	if len(a.ValueTags) > len(a.Values) {
		return ErrMalformed
	}
	if a.Tag == TagBegCollection {
		// RFC 8010 section 3.1.6: every value of a collection attribute is
		// a begCollection; additional values carry a zero-length name.
		for i, v := range a.Values {
			if a.tagAt(i) != TagBegCollection {
				return ErrMalformed
			}
			if i > 0 {
				if *attrs >= MaxAttributes {
					return ErrTooManyAttributes
				}
				*attrs++
			}
			if err := w.WriteByte(byte(TagBegCollection)); err != nil {
				return err
			}
			if i == 0 {
				if err := writeName(w, a.Name); err != nil {
					return err
				}
			} else if err := writeUint16(w, 0); err != nil {
				return err
			}
			if err := writeUint16(w, 0); err != nil {
				return err
			}
			if _, err := w.Write(v); err != nil {
				return err
			}
		}
		return nil
	}
	for i, v := range a.Values {
		tag := a.tagAt(i)
		if tag < 0x10 || tag == TagEndCollection || tag == TagBegCollection {
			return ErrMalformed
		}
		if i > 0 {
			if *attrs >= MaxAttributes {
				return ErrTooManyAttributes
			}
			*attrs++
		}
		if err := w.WriteByte(byte(tag)); err != nil {
			return err
		}
		if i == 0 {
			if err := writeName(w, a.Name); err != nil {
				return err
			}
		} else if err := writeUint16(w, 0); err != nil {
			return err
		}
		if len(v) > MaxValueLength {
			return ErrBadValueLength
		}
		if tag.IsOutOfBand() && len(v) != 0 {
			return ErrBadValueLength
		}
		if err := writeUint16(w, uint16(len(v))); err != nil {
			return err
		}
		if _, err := w.Write(v); err != nil {
			return err
		}
	}
	return nil
}

func writeName(w *bufio.Writer, name string) error {
	if err := writeUint16(w, uint16(len(name))); err != nil {
		return err
	}
	_, err := w.WriteString(name)
	return err
}

func writeUint16(w *bufio.Writer, v uint16) error {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], v)
	_, err := w.Write(b[:])
	return err
}
