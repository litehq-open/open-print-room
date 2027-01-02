package main

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/litehq-open/open-print-room/internal/ipp"
)

// IPP probe mode is a small diagnostic build for the CTO to record what
// Windows 10, Windows 11 and macOS really send: the operation, the IPP
// version, the request id, the document format, the document size and the
// names of the attributes in the request. It never records attribute values,
// document data or the request path, and it never writes any file other than
// the probe log file named by the -ipp-probe switch.
const (
	// maxProbeDocumentBytes is the largest document accepted by the probe.
	// Anything larger is refused with request-entity-too-large.
	maxProbeDocumentBytes int64 = 64 << 20

	// probePrinterUUID is the fixed printer-uuid advertised by the probe.
	probePrinterUUID = "urn:uuid:7b6f0a1c-2d3e-4f50-8a6b-1c2d3e4f5a6b"

	probeCharset  = "utf-8"
	probeLanguage = "en"
)

// ippProbe is the HTTP handler for probe mode. It answers IPP requests on any
// /print/ path and appends one plain line per parsed request to logFile.
type ippProbe struct {
	logFile          *os.File
	logMu            sync.Mutex
	start            time.Time
	nextJobID        int64
	maxDocumentBytes int64
}

func newIPPProbe(logFile *os.File, maxDocumentBytes int64) *ippProbe {
	return &ippProbe{
		logFile:          logFile,
		start:            time.Now(),
		maxDocumentBytes: maxDocumentBytes,
	}
}

// probeListenIsLoopback reports whether a listen address is on the loopback
// interface. Plain HTTP is only allowed there.
func probeListenIsLoopback(listen string) bool {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.Equal(net.IPv4(127, 0, 0, 1)) || ip.Equal(net.IPv6loopback)
}

// validateProbeListen checks the probe TLS and listen settings before the log
// file is opened.
func validateProbeListen(listen, certPath, keyPath string) error {
	if (certPath == "") != (keyPath == "") {
		return errors.New("both -cert and -key are required for TLS")
	}
	if listen == "" {
		listen = "127.0.0.1:631"
	}
	if certPath == "" && !probeListenIsLoopback(listen) {
		return errors.New("plain HTTP is only allowed on a loopback listen address (127.0.0.1, ::1, localhost); use -cert and -key otherwise")
	}
	return nil
}

func openProbeLog(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	// Keep an existing file private as well. On platforms where this is not
	// meaningful it is a no-op or returns an error that does not matter.
	_ = f.Chmod(0600)
	return f, nil
}

// runIPPProbe starts the probe server and blocks until it stops.
func runIPPProbe(logPath, listen, certPath, keyPath string, stderr io.Writer) int {
	if logPath == "" {
		fmt.Fprintln(stderr, "service: a probe log file is required")
		return 1
	}
	if err := validateProbeListen(listen, certPath, keyPath); err != nil {
		fmt.Fprintln(stderr, "service:", err)
		return 1
	}
	if listen == "" {
		listen = "127.0.0.1:631"
	}
	logFile, err := openProbeLog(logPath)
	if err != nil {
		fmt.Fprintln(stderr, "service: the probe log file could not be opened")
		return 1
	}
	defer logFile.Close()

	probe := newIPPProbe(logFile, maxProbeDocumentBytes)
	srv := &http.Server{
		Addr:              listen,
		Handler:           probe,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	if certPath != "" {
		cert, err := tls.LoadX509KeyPair(certPath, keyPath)
		if err != nil {
			fmt.Fprintln(stderr, "service: the TLS certificate and key could not be loaded")
			return 1
		}
		srv.TLSConfig = &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
		}
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		fmt.Fprintln(stderr, "service: the listen address could not be opened")
		return 1
	}
	log.Printf("ipp probe listening on %s", ln.Addr().String())
	if srv.TLSConfig != nil {
		err = srv.ServeTLS(ln, "", "")
	} else {
		err = srv.Serve(ln)
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(stderr, "service: the probe server stopped")
		return 1
	}
	return 0
}

func (p *ippProbe) newJobID() int {
	return int(atomic.AddInt64(&p.nextJobID, 1))
}

func (p *ippProbe) uptime() int {
	seconds := int(time.Since(p.start).Seconds()) + 1
	if seconds < 1 {
		seconds = 1
	}
	return seconds
}

func (p *ippProbe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/print" && !strings.HasPrefix(r.URL.Path, "/print/") {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	br := bufio.NewReaderSize(r.Body, 4096)
	head, err := br.Peek(8)
	if err != nil {
		writeProbeError(w, ipp.Version{Major: 1, Minor: 1}, ipp.StatusClientErrorBadRequest, 1)
		return
	}
	ver := ipp.Version{Major: head[0], Minor: head[1]}
	rawID := int32(binary.BigEndian.Uint32(head[4:8]))
	headerOp := ipp.OperationID(binary.BigEndian.Uint16(head[2:4]))
	if !ver.Supported() {
		p.logHeader(headerOp, ver, rawID)
		rid := rawID
		if rid <= 0 {
			rid = 1
		}
		writeProbeError(w, ipp.Version{Major: 1, Minor: 1}, ipp.StatusServerErrorVersionNotSupported, rid)
		return
	}

	req, doc, err := ipp.ReadRequest(br)
	if err != nil {
		p.logHeader(headerOp, ver, rawID)
		rid := rawID
		if rid <= 0 {
			rid = 1
		}
		writeProbeError(w, ipp.Version{Major: 1, Minor: 1}, ipp.StatusClientErrorBadRequest, rid)
		return
	}

	format := requestDocumentFormat(req)
	var size int64
	var oversized bool
	var docErr error
	if req.Operation == ipp.OpPrintJob || req.Operation == ipp.OpSendDocument {
		size, oversized, docErr = countAndDiscard(doc, p.maxDocumentBytes)
	}
	p.logRequest(req, format, size)

	if oversized {
		writeProbeError(w, req.Version, ipp.StatusClientErrorRequestEntityTooLarge, req.RequestID)
		return
	}
	if docErr != nil {
		writeProbeError(w, req.Version, ipp.StatusClientErrorBadRequest, req.RequestID)
		return
	}

	okGroup := probeOperationGroup(probeStatusMessage(ipp.StatusSuccessfulOK))
	switch req.Operation {
	case ipp.OpGetPrinterAttributes:
		attrs := p.printerAttributes(r, req)
		groups := []*ipp.Group{okGroup}
		if len(attrs) > 0 {
			groups = append(groups, &ipp.Group{Tag: ipp.DelimiterPrinter, Attributes: attrs})
		}
		writeProbeResponse(w, req.Version, ipp.StatusSuccessfulOK, req.RequestID, groups)
	case ipp.OpValidateJob:
		writeProbeResponse(w, req.Version, ipp.StatusSuccessfulOK, req.RequestID, []*ipp.Group{okGroup})
	case ipp.OpPrintJob:
		jobID := p.newJobID()
		job := p.jobGroup(req, r, jobID, 9, "job-completed-successfully")
		writeProbeResponse(w, req.Version, ipp.StatusSuccessfulOK, req.RequestID, []*ipp.Group{okGroup, job})
	case ipp.OpCreateJob:
		jobID := p.newJobID()
		job := p.jobGroup(req, r, jobID, 3, "job-incoming")
		writeProbeResponse(w, req.Version, ipp.StatusSuccessfulOK, req.RequestID, []*ipp.Group{okGroup, job})
	case ipp.OpSendDocument:
		jobID := jobIDFromRequest(req, 0)
		if jobID <= 0 {
			jobID = p.newJobID()
		}
		job := p.jobGroup(req, r, jobID, 9, "job-completed-successfully")
		writeProbeResponse(w, req.Version, ipp.StatusSuccessfulOK, req.RequestID, []*ipp.Group{okGroup, job})
	case ipp.OpGetJobAttributes:
		jobID := jobIDFromRequest(req, 1)
		job := p.jobGroup(req, r, jobID, 9, "job-completed-successfully")
		writeProbeResponse(w, req.Version, ipp.StatusSuccessfulOK, req.RequestID, []*ipp.Group{okGroup, job})
	case ipp.OpGetJobs:
		groups := []*ipp.Group{okGroup}
		if probeWantsCompletedJobs(req) {
			groups = append(groups, p.jobGroup(req, r, 1, 9, "job-completed-successfully"))
		}
		writeProbeResponse(w, req.Version, ipp.StatusSuccessfulOK, req.RequestID, groups)
	case ipp.OpCancelJob:
		writeProbeResponse(w, req.Version, ipp.StatusSuccessfulOK, req.RequestID, []*ipp.Group{okGroup})
	default:
		status := ipp.StatusServerErrorOperationNotSupported
		writeProbeError(w, req.Version, status, req.RequestID)
	}
}

// countAndDiscard reads the document in fixed-size chunks, counting bytes and
// discarding them. It never stores or hashes the document.
func countAndDiscard(r io.Reader, limit int64) (int64, bool, error) {
	buf := make([]byte, 32*1024)
	var total int64
	for {
		n, err := r.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > limit {
				return total, true, nil
			}
		}
		if err == io.EOF {
			return total, false, nil
		}
		if err != nil {
			return total, false, err
		}
	}
}

func probeOperationName(op ipp.OperationID) string {
	switch op {
	case ipp.OpPrintJob:
		return "Print-Job"
	case ipp.OpValidateJob:
		return "Validate-Job"
	case ipp.OpCreateJob:
		return "Create-Job"
	case ipp.OpSendDocument:
		return "Send-Document"
	case ipp.OpCancelJob:
		return "Cancel-Job"
	case ipp.OpGetJobAttributes:
		return "Get-Job-Attributes"
	case ipp.OpGetJobs:
		return "Get-Jobs"
	case ipp.OpGetPrinterAttributes:
		return "Get-Printer-Attributes"
	default:
		return fmt.Sprintf("0x%04x", uint16(op))
	}
}

// sanitizeLogToken keeps a log field on one line and free of separators. It
// is applied to attribute names and to the document format value.
func sanitizeLogToken(s string) string {
	if len(s) > 128 {
		s = s[:128]
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			c == '.', c == '+', c == '-', c == '_', c == '/', c == ':':
			b.WriteByte(c)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

func requestDocumentFormat(req *ipp.Request) string {
	if opg := req.Group(ipp.DelimiterOperation); opg != nil {
		if a := opg.Get("document-format"); a != nil {
			if v, ok := a.MimeMediaType(); ok && v != "" {
				return sanitizeLogToken(v)
			}
			if v, ok := a.StringValue(); ok && v != "" {
				return sanitizeLogToken(v)
			}
		}
	}
	return "none"
}

func requestAttributeNames(req *ipp.Request) string {
	var names []string
	for _, g := range req.Groups {
		if g == nil {
			continue
		}
		switch g.Tag {
		case ipp.DelimiterOperation, ipp.DelimiterJob, ipp.DelimiterPrinter:
			for _, a := range g.Attributes {
				name := sanitizeLogToken(a.Name)
				if name != "" {
					names = append(names, name)
				}
			}
		}
	}
	return strings.Join(names, ",")
}

func (p *ippProbe) logRequest(req *ipp.Request, format string, size int64) {
	p.writeLogLine(fmt.Sprintf("ipp probe: op=%s ipp=%d.%d request-id=%d format=%s size=%d attrs=%s\n",
		probeOperationName(req.Operation),
		req.Version.Major,
		req.Version.Minor,
		req.RequestID,
		format,
		size,
		requestAttributeNames(req),
	))
}

// logHeader records a request whose header was readable but whose attributes
// could not be parsed (or whose version is not supported). Only the header
// numbers are written, never any attribute value.
func (p *ippProbe) logHeader(op ipp.OperationID, ver ipp.Version, requestID int32) {
	p.writeLogLine(fmt.Sprintf("ipp probe: op=%s ipp=%d.%d request-id=%d format=none size=0 attrs=\n",
		probeOperationName(op),
		ver.Major,
		ver.Minor,
		requestID,
	))
}

func (p *ippProbe) writeLogLine(line string) {
	p.logMu.Lock()
	if p.logFile != nil {
		_, _ = p.logFile.WriteString(line)
	}
	p.logMu.Unlock()
}

func jobIDFromRequest(req *ipp.Request, fallback int) int {
	opg := req.Group(ipp.DelimiterOperation)
	if opg == nil {
		return fallback
	}
	if id, ok := opg.Int("job-id"); ok && id > 0 {
		return id
	}
	if u, ok := opg.URI("job-uri"); ok {
		last := u[strings.LastIndexByte(u, '/')+1:]
		if n, err := strconv.Atoi(last); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}

func probeWantsCompletedJobs(req *ipp.Request) bool {
	opg := req.Group(ipp.DelimiterOperation)
	if opg == nil {
		return true
	}
	if which, ok := opg.Keyword("which-jobs"); ok {
		switch which {
		case "completed", "all":
			return true
		default:
			return false
		}
	}
	return true
}

func probeStatusMessage(status ipp.StatusCode) string {
	switch status {
	case ipp.StatusSuccessfulOK:
		return "successful-ok"
	case ipp.StatusClientErrorBadRequest:
		return "client-error-bad-request"
	case ipp.StatusClientErrorRequestEntityTooLarge:
		return "client-error-request-entity-too-large"
	case ipp.StatusServerErrorOperationNotSupported:
		return "server-error-operation-not-supported"
	case ipp.StatusServerErrorVersionNotSupported:
		return "server-error-version-not-supported"
	default:
		return ""
	}
}

func probeOperationGroup(message string) *ipp.Group {
	return &ipp.Group{
		Tag: ipp.DelimiterOperation,
		Attributes: []ipp.Attribute{
			strAttr(ipp.TagCharset, "attributes-charset", probeCharset),
			strAttr(ipp.TagNaturalLanguage, "attributes-natural-language", probeLanguage),
			strAttr(ipp.TagTextWithoutLanguage, "status-message", message),
		},
	}
}

func writeProbeError(w http.ResponseWriter, ver ipp.Version, status ipp.StatusCode, requestID int32) {
	writeProbeResponse(w, ver, status, requestID, []*ipp.Group{probeOperationGroup(probeStatusMessage(status))})
}

func writeProbeResponse(w http.ResponseWriter, ver ipp.Version, status ipp.StatusCode, requestID int32, groups []*ipp.Group) {
	if requestID <= 0 {
		requestID = 1
	}
	if !ver.Supported() {
		ver = ipp.Version{Major: 1, Minor: 1}
	}
	resp := &ipp.Response{
		Message: ipp.Message{Version: ver, RequestID: requestID, Groups: groups},
		Status:  status,
	}
	var buf bytes.Buffer
	if err := ipp.WriteResponse(&buf, resp); err != nil {
		http.Error(w, "ipp probe error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/ipp")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func printerURIFor(r *http.Request, req *ipp.Request) string {
	if opg := req.Group(ipp.DelimiterOperation); opg != nil {
		if u, ok := opg.URI("printer-uri"); ok && u != "" {
			return u
		}
	}
	scheme := "ipp"
	if r.TLS != nil {
		scheme = "ipps"
	}
	host := r.Host
	if host == "" {
		host = "localhost"
	}
	path := r.URL.Path
	if path == "" {
		path = "/print"
	}
	return scheme + "://" + host + path
}

func printerIconURI(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	if host == "" {
		host = "localhost"
	}
	path := r.URL.Path
	if path == "" {
		path = "/print"
	}
	return scheme + "://" + host + path + "/icon.png"
}

func (p *ippProbe) jobGroup(req *ipp.Request, r *http.Request, jobID, state int, reasons string) *ipp.Group {
	now := time.Now()
	printerURI := printerURIFor(r, req)
	jobURI := printerURI + "/" + strconv.Itoa(jobID)
	attrs := []ipp.Attribute{
		intAttr("job-id", jobID),
		strAttr(ipp.TagURI, "job-uri", jobURI),
		enumAttr("job-state", state),
		keywordAttr("job-state-reasons", reasons),
		strAttr(ipp.TagTextWithoutLanguage, "job-state-message", ""),
		strAttr(ipp.TagNameWithoutLanguage, "job-name", "probe"),
		strAttr(ipp.TagNameWithoutLanguage, "job-originating-user-name", "probe"),
		strAttr(ipp.TagURI, "job-printer-uri", printerURI),
		intAttr("job-printer-up-time", p.uptime()),
		strAttr(ipp.TagURI, "job-uuid", fmt.Sprintf("urn:uuid:7b6f0a1c-2d3e-4f50-8a6b-%012x", jobID)),
		dateTimeAttr("date-time-at-creation", now),
		intAttr("time-at-creation", int(now.Unix())),
		intAttr("job-impressions", 0),
		intAttr("job-impressions-completed", 0),
	}
	if state == 9 {
		attrs = append(attrs,
			dateTimeAttr("date-time-at-processing", now),
			intAttr("time-at-processing", int(now.Unix())),
			dateTimeAttr("date-time-at-completed", now),
			intAttr("time-at-completed", int(now.Unix())),
		)
	}
	return &ipp.Group{Tag: ipp.DelimiterJob, Attributes: attrs}
}

// printerAttributes builds the IPP Everywhere printer description and status
// attributes. The required set follows PWG 5100.14-2020 Table 5 (Required
// IPP Everywhere Printer Description Attributes) and Table 7 (IPP Everywhere
// Printer Status Attributes); conditional attributes that do not apply to
// this logical probe (finishers, paid imaging, recipient printing, long-edge
// feed, ICC profiles, marker supplies) are omitted. The document formats are
// the three named in the probe spec: application/pdf, image/pwg-raster and
// image/urf. Requested-attributes is honoured, including the group keywords
// "all", "printer-description" and "job-template".
func (p *ippProbe) printerAttributes(r *http.Request, req *ipp.Request) []ipp.Attribute {
	all := p.allPrinterAttributes(r, req)
	opg := req.Group(ipp.DelimiterOperation)
	if opg == nil {
		return all
	}
	requested, ok := opg.Strings("requested-attributes")
	if !ok || len(requested) == 0 {
		return all
	}
	includeAll := false
	includePrinterDescription := false
	includeJobTemplate := false
	wanted := make(map[string]struct{}, len(requested))
	for _, name := range requested {
		switch name {
		case "all":
			includeAll = true
		case "printer-description":
			includePrinterDescription = true
		case "job-template":
			includeJobTemplate = true
		default:
			wanted[name] = struct{}{}
		}
	}
	if includeAll {
		return all
	}
	out := make([]ipp.Attribute, 0, len(all))
	for _, a := range all {
		if _, ok := wanted[a.Name]; ok {
			out = append(out, a)
			continue
		}
		isTemplate := isJobTemplatePrinterAttribute(a.Name)
		if includeJobTemplate && isTemplate {
			out = append(out, a)
		}
		if includePrinterDescription && !isTemplate {
			out = append(out, a)
		}
	}
	return out
}

func isJobTemplatePrinterAttribute(name string) bool {
	switch name {
	case "copies-default", "copies-supported",
		"finishings-default", "finishings-ready", "finishings-supported",
		"media-bottom-margin-supported", "media-col-database", "media-col-default",
		"media-col-ready", "media-col-supported", "media-default",
		"media-left-margin-supported", "media-ready", "media-right-margin-supported",
		"media-size-supported", "media-source-supported", "media-supported",
		"media-top-margin-supported", "media-type-supported",
		"orientation-requested-default", "orientation-requested-supported",
		"output-bin-default", "output-bin-supported", "overrides-supported",
		"page-ranges-supported", "print-color-mode-default", "print-color-mode-supported",
		"print-quality-default", "print-quality-supported",
		"print-rendering-intent-default", "print-rendering-intent-supported",
		"printer-resolution-default", "printer-resolution-supported",
		"sides-default", "sides-supported":
		return true
	}
	return false
}

func (p *ippProbe) allPrinterAttributes(r *http.Request, req *ipp.Request) []ipp.Attribute {
	now := time.Now()
	printerURI := printerURIFor(r, req)
	security := "none"
	if r.TLS != nil {
		security = "tls"
	}
	mediaColA4 := mediaColBody(21000, 29700)
	mediaColA3 := mediaColBody(29700, 42000)
	mediaSizeA4 := mediaSizeBody(21000, 29700)
	mediaSizeA3 := mediaSizeBody(29700, 42000)

	return []ipp.Attribute{
		// PWG 5100.14 Table 5, printer description attributes.
		strAttr(ipp.TagCharset, "charset-configured", probeCharset),
		strAttr(ipp.TagCharset, "charset-supported", probeCharset),
		boolAttr("color-supported", true),
		keywordAttr("compression-supported", "none"),
		intAttr("copies-default", 1),
		rangeAttr("copies-supported", 1, 99),
		strAttr(ipp.TagMimeMediaType, "document-format-default", "application/pdf"),
		strAttr(ipp.TagMimeMediaType, "document-format-supported",
			"application/pdf", "image/pwg-raster", "image/urf"),
		intAttr("document-password-supported", 0),
		enumAttr("finishings-default", 3),
		enumAttr("finishings-ready", 3),
		enumAttr("finishings-supported", 3),
		strAttr(ipp.TagNaturalLanguage, "generated-natural-language-supported", probeLanguage),
		keywordAttr("identify-actions-default", "none"),
		keywordAttr("identify-actions-supported", "none"),
		keywordAttr("ipp-features-supported", "ipp-everywhere"),
		keywordAttr("ipp-versions-supported", "1.1", "2.0"),
		noValueAttr("job-constraints-supported"),
		keywordAttr("job-creation-attributes-supported",
			"copies", "finishings", "media", "media-col", "multiple-document-handling",
			"orientation-requested", "output-bin", "page-ranges", "print-color-mode",
			"print-quality", "printer-resolution", "sides", "job-name", "document-format"),
		boolAttr("job-ids-supported", false),
		noValueAttr("job-resolvers-supported"),
		intAttr("media-bottom-margin-supported", 0),
		collectionAttr("media-col-database", mediaColA4, mediaColA3),
		collectionAttr("media-col-default", mediaColA4),
		collectionAttr("media-col-ready", mediaColA4, mediaColA3),
		keywordAttr("media-col-supported",
			"media-bottom-margin", "media-left-margin", "media-right-margin",
			"media-size", "media-source", "media-top-margin", "media-type"),
		keywordAttr("media-default", "iso_a4_210x297mm"),
		intAttr("media-left-margin-supported", 0),
		keywordAttr("media-ready", "iso_a4_210x297mm", "iso_a3_297x420mm"),
		intAttr("media-right-margin-supported", 0),
		collectionAttr("media-size-supported", mediaSizeA4, mediaSizeA3),
		keywordAttr("media-source-supported", "auto"),
		keywordAttr("media-supported", "iso_a4_210x297mm", "iso_a3_297x420mm"),
		intAttr("media-top-margin-supported", 0),
		keywordAttr("media-type-supported", "stationery"),
		boolAttr("multiple-document-jobs-supported", false),
		intAttr("multiple-operation-timeout", 300),
		keywordAttr("multiple-operation-timeout-action", "process-job"),
		strAttr(ipp.TagNaturalLanguage, "natural-language-configured", probeLanguage),
		enumAttr("operations-supported",
			int(ipp.OpPrintJob), int(ipp.OpValidateJob), int(ipp.OpCreateJob),
			int(ipp.OpSendDocument), int(ipp.OpCancelJob), int(ipp.OpGetJobAttributes),
			int(ipp.OpGetJobs), int(ipp.OpGetPrinterAttributes)),
		enumAttr("orientation-requested-default", 3),
		enumAttr("orientation-requested-supported", 3, 4, 5, 6),
		keywordAttr("output-bin-default", "auto"),
		keywordAttr("output-bin-supported", "auto"),
		noValueAttr("overrides-supported"),
		boolAttr("page-ranges-supported", true),
		keywordAttr("pdl-override-supported", "attempted"),
		boolAttr("preferred-attributes-supported", false),
		keywordAttr("print-color-mode-default", "color"),
		keywordAttr("print-color-mode-supported", "auto", "color", "monochrome"),
		enumAttr("print-quality-default", 4),
		enumAttr("print-quality-supported", 3, 4, 5),
		keywordAttr("print-rendering-intent-default", "auto"),
		keywordAttr("print-rendering-intent-supported", "auto"),
		dateTimeAttr("printer-current-time", now),
		unknownAttr("printer-geo-location"),
		keywordAttr("printer-get-attributes-supported", "document-format"),
		strAttr(ipp.TagURI, "printer-icons", printerIconURI(r)),
		strAttr(ipp.TagTextWithoutLanguage, "printer-info", "Open Print Room probe"),
		strAttr(ipp.TagTextWithoutLanguage, "printer-location", "Harbour House"),
		strAttr(ipp.TagTextWithoutLanguage, "printer-make-and-model", "Open Print Room"),
		strAttr(ipp.TagNameWithoutLanguage, "printer-name", "Open Print Room probe"),
		strAttr(ipp.TagTextWithoutLanguage, "printer-organization", "Open Print Room"),
		strAttr(ipp.TagTextWithoutLanguage, "printer-organizational-unit", "Probe"),
		resolutionAttr("printer-resolution-default", 300, 300),
		resolutionAttr("printer-resolution-supported", 300, 300),
		resolutionAttr("pwg-raster-document-resolution-supported", 300, 300),
		keywordAttr("pwg-raster-document-sheet-back", "normal"),
		keywordAttr("pwg-raster-document-type-supported", "sgray_8", "srgb_8"),
		keywordAttr("sides-default", "one-sided"),
		keywordAttr("sides-supported", "one-sided", "two-sided-long-edge"),
		keywordAttr("uri-authentication-supported", "none"),
		keywordAttr("uri-security-supported", security),
		keywordAttr("which-jobs-supported",
			"all", "completed", "not-completed", "aborted", "canceled",
			"pending", "pending-held", "processing", "processing-stopped"),

		// PWG 5100.14 Table 7, printer status attributes.
		intAttr("pages-per-minute", 1),
		intAttr("pages-per-minute-color", 1),
		dateTimeAttr("printer-config-change-date-time", p.start),
		intAttr("printer-config-change-time", int(p.start.Unix())),
		boolAttr("printer-is-accepting-jobs", true),
		strAttr(ipp.TagURI, "printer-more-info", printerURI),
		enumAttr("printer-state", 3),
		dateTimeAttr("printer-state-change-date-time", p.start),
		intAttr("printer-state-change-time", int(p.start.Unix())),
		strAttr(ipp.TagTextWithoutLanguage, "printer-state-message", "Ready"),
		keywordAttr("printer-state-reasons", "none"),
		strAttr(ipp.TagNaturalLanguage, "printer-strings-languages-supported", probeLanguage),
		intAttr("printer-up-time", p.uptime()),
		strAttr(ipp.TagURI, "printer-uri-supported", printerURI),
		strAttr(ipp.TagURI, "printer-uuid", probePrinterUUID),
		intAttr("queued-job-count", 0),
	}
}

// Attribute value helpers.

func be32(v int) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, uint32(int32(v)))
	return b
}

func rangeValue(lo, hi int) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint32(b[0:4], uint32(int32(lo)))
	binary.BigEndian.PutUint32(b[4:8], uint32(int32(hi)))
	return b
}

func resolutionValue(x, y int) []byte {
	b := make([]byte, 9)
	binary.BigEndian.PutUint32(b[0:4], uint32(int32(x)))
	binary.BigEndian.PutUint32(b[4:8], uint32(int32(y)))
	b[8] = 3 // dots per inch
	return b
}

func dateTimeValue(t time.Time) []byte {
	t = t.UTC()
	b := make([]byte, 11)
	binary.BigEndian.PutUint16(b[0:2], uint16(t.Year()))
	b[2] = byte(t.Month())
	b[3] = byte(t.Day())
	b[4] = byte(t.Hour())
	b[5] = byte(t.Minute())
	b[6] = byte(t.Second())
	b[7] = byte(t.Nanosecond() / 100000000)
	b[8] = '+'
	b[9] = 0
	b[10] = 0
	return b
}

func strAttr(tag ipp.ValueTag, name string, values ...string) ipp.Attribute {
	vals := make([][]byte, len(values))
	for i, v := range values {
		vals[i] = []byte(v)
	}
	return ipp.Attribute{Tag: tag, Name: name, Values: vals}
}

func intAttr(name string, values ...int) ipp.Attribute {
	vals := make([][]byte, len(values))
	for i, v := range values {
		vals[i] = be32(v)
	}
	return ipp.Attribute{Tag: ipp.TagInteger, Name: name, Values: vals}
}

func enumAttr(name string, values ...int) ipp.Attribute {
	vals := make([][]byte, len(values))
	for i, v := range values {
		vals[i] = be32(v)
	}
	return ipp.Attribute{Tag: ipp.TagEnum, Name: name, Values: vals}
}

func keywordAttr(name string, values ...string) ipp.Attribute {
	return strAttr(ipp.TagKeyword, name, values...)
}

func boolAttr(name string, v bool) ipp.Attribute {
	var b byte
	if v {
		b = 1
	}
	return ipp.Attribute{Tag: ipp.TagBoolean, Name: name, Values: [][]byte{{b}}}
}

func rangeAttr(name string, lo, hi int) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagRangeOfInteger, Name: name, Values: [][]byte{rangeValue(lo, hi)}}
}

func resolutionAttr(name string, x, y int) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagResolution, Name: name, Values: [][]byte{resolutionValue(x, y)}}
}

func dateTimeAttr(name string, t time.Time) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagDateTime, Name: name, Values: [][]byte{dateTimeValue(t)}}
}

func noValueAttr(name string) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagNoValue, Name: name, Values: [][]byte{{}}}
}

func unknownAttr(name string) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagUnknown, Name: name, Values: [][]byte{{}}}
}

func collectionAttr(name string, bodies ...[]byte) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagBegCollection, Name: name, Values: bodies}
}

func collMemberName(name string) []byte {
	var b []byte
	b = append(b, byte(ipp.TagMemberAttrName), 0, 0)
	b = binary.BigEndian.AppendUint16(b, uint16(len(name)))
	b = append(b, name...)
	return b
}

func collMemberValue(name string, tag ipp.ValueTag, value []byte) []byte {
	b := collMemberName(name)
	b = append(b, byte(tag))
	b = binary.BigEndian.AppendUint16(b, 0)
	b = binary.BigEndian.AppendUint16(b, uint16(len(value)))
	b = append(b, value...)
	return b
}

func collMemberNested(name string, body []byte) []byte {
	b := collMemberName(name)
	b = append(b, byte(ipp.TagBegCollection), 0, 0, 0, 0)
	b = append(b, body...)
	b = append(b, byte(ipp.TagEndCollection), 0, 0, 0, 0)
	return b
}

func mediaSizeMembers(x, y int) []byte {
	body := collMemberValue("x-dimension", ipp.TagInteger, be32(x))
	body = append(body, collMemberValue("y-dimension", ipp.TagInteger, be32(y))...)
	return body
}

func mediaSizeBody(x, y int) []byte {
	body := mediaSizeMembers(x, y)
	body = append(body, byte(ipp.TagEndCollection), 0, 0, 0, 0)
	return body
}

func mediaColBody(x, y int) []byte {
	body := collMemberNested("media-size", mediaSizeMembers(x, y))
	body = append(body, collMemberValue("media-bottom-margin", ipp.TagInteger, be32(0))...)
	body = append(body, collMemberValue("media-left-margin", ipp.TagInteger, be32(0))...)
	body = append(body, collMemberValue("media-right-margin", ipp.TagInteger, be32(0))...)
	body = append(body, collMemberValue("media-top-margin", ipp.TagInteger, be32(0))...)
	body = append(body, collMemberValue("media-source", ipp.TagKeyword, []byte("auto"))...)
	body = append(body, collMemberValue("media-type", ipp.TagKeyword, []byte("stationery"))...)
	body = append(body, byte(ipp.TagEndCollection), 0, 0, 0, 0)
	return body
}
