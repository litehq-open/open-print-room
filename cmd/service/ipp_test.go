package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/litehq-open/open-print-room/internal/ipp"
	"github.com/litehq-open/open-print-room/internal/protocol"
)

// --- Environment and helpers -----------------------------------------------

// newIPPEnvInDir starts the service over plain HTTP (IPP over HTTP is what a
// phone or computer speaks to a personal printer address) in dir.
func newIPPEnvInDir(t *testing.T, dir string, modify func(*Config)) *testEnv {
	t.Helper()
	cfg := testConfig(t, dir)
	if modify != nil {
		modify(&cfg)
	}
	logs := &syncBuffer{}
	svc, err := NewService(cfg, log.New(logs, "", 0))
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	ts := httptest.NewServer(svc.Handler())
	client := ts.Client()
	// Redirects are answers to check (admin sign-in and form posts answer
	// 303), not something to follow.
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	t.Cleanup(func() {
		svc.Close()
		ts.Close()
		client.CloseIdleConnections()
	})
	return &testEnv{
		t:       t,
		svc:     svc,
		baseURL: ts.URL,
		client:  client,
		logs:    logs,
		cfg:     cfg,
		dir:     dir,
	}
}

func TestIPPStateSaveFailuresDoNotAcknowledgeJobs(t *testing.T) {
	env := newIPPEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	pdf := makeTestPDF(1)
	fail := func() error {
		return errors.New("save failed")
	}

	env.svc.saveIPPStateHook = fail
	_, _, resp := ippDoDoc(t, env, token, ippPrintJobRequest(31, "application/pdf"), pdf)
	ippExpectStatus(t, resp, ipp.StatusServerErrorInternalError)
	env.ippAssertNoStoredJob("Print-Job state save failure")
	if snap := env.ippSnapshot(); snap.replays != 0 || snap.pending != 0 || snap.nextID != 1 {
		t.Fatalf("after failed Print-Job state save = %+v", snap)
	}

	_, _, resp = ippDo(t, env, token, ippCreateJobRequest(32, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusServerErrorInternalError)
	if snap := env.ippSnapshot(); snap.replays != 0 || snap.pending != 0 || snap.nextID != 1 {
		t.Fatalf("after failed Create-Job state save = %+v", snap)
	}
	env.svc.saveIPPStateHook = nil
	_, _, resp = ippDo(t, env, token, ippCreateJobRequest(32, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 1 {
		t.Fatalf("Create-Job retry id = %d, want 1", id)
	}
	before := env.ippSnapshot()

	env.svc.saveIPPStateHook = fail
	_, _, resp = ippDoDoc(t, env, token, ippSendDocumentRequest(33, 1, true, ""), pdf)
	ippExpectStatus(t, resp, ipp.StatusServerErrorInternalError)
	if snap := env.ippSnapshot(); snap != before {
		t.Fatalf("after failed Send-Document state save = %+v, want %+v", snap, before)
	}
	env.ippAssertNoStoredJob("Send-Document state save failure")
	env.svc.saveIPPStateHook = nil
	_, _, resp = ippDoDoc(t, env, token, ippSendDocumentRequest(33, 1, true, ""), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 1 || len(env.ippJobs()) != 1 || len(env.jobFiles()) != 1 {
		t.Fatalf("Send-Document retry id/jobs/files = %d/%d/%d, want 1/1/1", id, len(env.ippJobs()), len(env.jobFiles()))
	}
	_, _, resp = ippDoDoc(t, env, token, ippPrintJobRequest(31, "application/pdf"), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 2 || len(env.ippJobs()) != 2 || len(env.jobFiles()) != 2 {
		t.Fatalf("Print-Job retry id/jobs/files = %d/%d/%d, want 2/2/2", id, len(env.ippJobs()), len(env.jobFiles()))
	}
}

func TestIPPJobsSnapshotCurrentCompany(t *testing.T) {
	env := newIPPEnv(t, func(cfg *Config) {
		cfg.Companies = map[string]string{"member-001": "Harbour House A"}
	})
	token := env.ippNewAddress("member-001", "harbour-front")
	pdf := makeTestPDF(1)
	_, _, resp := ippDo(t, env, token, ippCreateJobRequest(1, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	_, _, resp = ippDoDoc(t, env, token, ippSendDocumentRequest(2, 1, true, ""), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)

	env.svc.mu.Lock()
	env.svc.companyOverrides["member-001"] = "Harbour House B"
	env.svc.mu.Unlock()
	ippPrintJob(t, env, token, 3, pdf)

	jobs := env.ippJobs()
	if len(jobs) != 2 || jobs[0].Company != "Harbour House A" || jobs[1].Company != "Harbour House B" {
		t.Fatalf("IPP job company snapshots = %+v, want A then B", jobs)
	}
	printed := env.svc.now()
	env.svc.mu.Lock()
	for _, j := range env.svc.jobs {
		j.State = protocol.StatePrinted
		j.PrintedAt = &printed
	}
	env.svc.mu.Unlock()
	date := printed.UTC().Format("2006-01-02")
	counts, message := env.svc.pageCountsForPeriod(date, date, time.UTC)
	if message != "" || len(counts) != 1 || len(counts[0].Split) != 2 ||
		counts[0].Split[0].Company != "Harbour House A" || counts[0].Split[1].Company != "Harbour House B" {
		t.Fatalf("company page counts = %+v, message %q", counts, message)
	}
}

func TestIPPReplayWithoutJobRecordIsDiscarded(t *testing.T) {
	dir := t.TempDir()
	env := newIPPEnvInDir(t, dir, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	pdf := makeTestPDF(1)
	_, _, resp := ippDoDoc(t, env, token, ippPrintJobRequest(41, "application/pdf"), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)

	// Simulate a crash after replay state became durable but before the job
	// record was written.
	jobs := env.ippJobs()
	if len(jobs) != 1 {
		t.Fatalf("stored jobs = %d, want 1", len(jobs))
	}
	_ = os.Remove(env.svc.jobPath(jobs[0].ID))
	_ = os.Remove(env.svc.blobPath(jobs[0].FileID))

	env2 := newIPPEnvInDir(t, dir, nil)
	_, _, resp = ippDoDoc(t, env2, token, ippPrintJobRequest(41, "application/pdf"), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if len(env2.ippJobs()) != 1 || len(env2.jobFiles()) != 1 {
		t.Fatalf("after replay recovery jobs/files = %d/%d, want 1/1", len(env2.ippJobs()), len(env2.jobFiles()))
	}
}

func TestIPPPendingCreateJobExpiresAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	env := newIPPEnvInDir(t, dir, nil)
	clock := &ippClock{now: time.Now().UTC()}
	env.svc.now = clock.Now
	token := env.ippNewAddress("member-001", "harbour-front")
	_, _, resp := ippDo(t, env, token, ippCreateJobRequest(51, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 1 {
		t.Fatalf("Create-Job id = %d, want 1", id)
	}

	clock.Tick(ippPendingTTL + time.Second)
	env.svc.ippMu.Lock()
	env.svc.ippPending[1].ExpiresAt = clock.Now().Add(-time.Second)
	if err := env.svc.saveIPPStateLocked(); err != nil {
		env.svc.ippMu.Unlock()
		t.Fatalf("save expired pending state error = %v", err)
	}
	env.svc.ippMu.Unlock()
	env2 := newIPPEnvInDir(t, dir, nil)
	env2.svc.now = clock.Now
	ippExpectDocStatus(t, env2, token, ippSendDocumentRequest(52, 1, true, ""), makeTestPDF(1), ipp.StatusClientErrorNotFound)
	if snap := env2.ippSnapshot(); snap.pending != 0 || snap.jobs != 0 || snap.files != 0 {
		t.Fatalf("expired pending job left state behind: %+v", snap)
	}
}

func newIPPEnv(t *testing.T, modify func(*Config)) *testEnv {
	t.Helper()
	return newIPPEnvInDir(t, t.TempDir(), modify)
}

// ippClock is a settable clock for tests that need to cross the one-minute
// rate window, the five-minute pending timeout or the 24-hour replay window.
type ippClock struct {
	now time.Time
}

func (c *ippClock) Now() time.Time {
	return c.now
}

func (c *ippClock) Tick(d time.Duration) {
	c.now = c.now.Add(d)
}

func newIPPClockEnv(t *testing.T, modify func(*Config)) (*testEnv, *ippClock) {
	t.Helper()
	env := newIPPEnv(t, modify)
	clock := &ippClock{now: time.Now().UTC().Truncate(time.Second)}
	env.svc.now = clock.Now
	return env, clock
}

// ippCreateAddress makes a personal printer address of the given kind through
// the admin form and returns its record id and clear token.
func (e *testEnv) ippCreateAddress(adminCookie, adminCSRF, person, printer, kind string) (string, string) {
	e.t.Helper()
	resp, body := e.createAddressKind(adminCookie, adminCSRF, person, printer, kind)
	if resp.StatusCode != http.StatusCreated {
		e.t.Fatalf("create %s address status = %d, want 201 (body %s)", kind, resp.StatusCode, body)
	}
	token := extractAddressToken(e.t, body)
	rec := e.activeAddressKind(person, printer, kind)
	if rec == nil {
		e.t.Fatalf("created %s address for %s on %s not found", kind, person, printer)
	}
	return rec.ID, token
}

// ippNewAddress logs in as admin and creates one address. Color printers get a
// color address; monochrome printers get a monochrome address.
func (e *testEnv) ippNewAddress(person, printer string) string {
	e.t.Helper()
	adminCookie, adminCSRF := e.adminLogin()
	kind := "monochrome"
	e.svc.mu.Lock()
	if p, ok := e.svc.printersByID[printer]; ok && p.Color {
		kind = "color"
	}
	e.svc.mu.Unlock()
	_, token := e.ippCreateAddress(adminCookie, adminCSRF, person, printer, kind)
	return token
}

func ippEncodeRequest(t *testing.T, req *ipp.Request) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := ipp.WriteRequest(&buf, req); err != nil {
		t.Fatalf("WriteRequest() error = %v", err)
	}
	return buf.Bytes()
}

func ippPostWire(t *testing.T, e *testEnv, token string, wire []byte) (*http.Response, []byte) {
	t.Helper()
	return e.do(http.MethodPost, "/print/"+token, "", nil, bytes.NewReader(wire), "application/ipp")
}

func ippPost(t *testing.T, e *testEnv, token string, req *ipp.Request, doc []byte) (*http.Response, []byte) {
	t.Helper()
	wire := ippEncodeRequest(t, req)
	wire = append(wire, doc...)
	return ippPostWire(t, e, token, wire)
}

func ippReadResponse(t *testing.T, body []byte) *ipp.Response {
	t.Helper()
	resp, rest, err := ipp.ReadResponse(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("ReadResponse() error = %v (body %x)", err, body)
	}
	if rest != nil {
		if extra, _ := io.ReadAll(rest); len(extra) != 0 {
			t.Fatalf("response has %d trailing bytes", len(extra))
		}
	}
	return resp
}

func ippOpAttrs(extra ...ipp.Attribute) []ipp.Attribute {
	attrs := []ipp.Attribute{
		{Tag: ipp.TagCharset, Name: "attributes-charset", Values: [][]byte{[]byte("utf-8")}},
		{Tag: ipp.TagNaturalLanguage, Name: "attributes-natural-language", Values: [][]byte{[]byte("en")}},
	}
	return append(attrs, extra...)
}

func ippGroup(tag ipp.DelimiterTag, attrs ...ipp.Attribute) *ipp.Group {
	return &ipp.Group{Tag: tag, Attributes: attrs}
}

func ippRequest(op ipp.OperationID, reqID int32, groups ...*ipp.Group) *ipp.Request {
	return &ipp.Request{
		Message:   ipp.Message{Version: ipp.Version{Major: 1, Minor: 1}, RequestID: reqID, Groups: groups},
		Operation: op,
	}
}

func ippReqAttr(tag ipp.ValueTag, name string, values ...[]byte) ipp.Attribute {
	return ipp.Attribute{Tag: tag, Name: name, Values: values}
}

func ippReqKeyword(name string, values ...string) ipp.Attribute {
	list := make([][]byte, 0, len(values))
	for _, v := range values {
		list = append(list, []byte(v))
	}
	return ipp.Attribute{Tag: ipp.TagKeyword, Name: name, Values: list}
}

func ippReqName(name, value string) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagNameWithoutLanguage, Name: name, Values: [][]byte{[]byte(value)}}
}

func ippReqInteger(name string, v int32) ipp.Attribute {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, uint32(v))
	return ipp.Attribute{Tag: ipp.TagInteger, Name: name, Values: [][]byte{b}}
}

func ippReqBool(name string, v bool) ipp.Attribute {
	b := byte(0)
	if v {
		b = 1
	}
	return ipp.Attribute{Tag: ipp.TagBoolean, Name: name, Values: [][]byte{{b}}}
}

func ippReqMime(name, value string) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagMimeMediaType, Name: name, Values: [][]byte{[]byte(value)}}
}

func ippReqURI(name, value string) ipp.Attribute {
	return ipp.Attribute{Tag: ipp.TagURI, Name: name, Values: [][]byte{[]byte(value)}}
}

func ippReqResolution(name string, x, y int32, units byte) ipp.Attribute {
	b := make([]byte, 9)
	binary.BigEndian.PutUint32(b[0:4], uint32(x))
	binary.BigEndian.PutUint32(b[4:8], uint32(y))
	b[8] = units
	return ipp.Attribute{Tag: ipp.TagResolution, Name: name, Values: [][]byte{b}}
}

func ippGetPrinterRequest(reqID int32, requested ...string) *ipp.Request {
	op := ippOpAttrs()
	if len(requested) > 0 {
		op = append(op, ippReqKeyword("requested-attributes", requested...))
	}
	return ippRequest(ipp.OpGetPrinterAttributes, reqID, ippGroup(ipp.DelimiterOperation, op...))
}

func ippPrintJobRequest(reqID int32, format string, jobAttrs ...ipp.Attribute) *ipp.Request {
	op := ippOpAttrs()
	if format != "" {
		op = append(op, ippReqMime("document-format", format))
	}
	groups := []*ipp.Group{ippGroup(ipp.DelimiterOperation, op...)}
	if len(jobAttrs) > 0 {
		groups = append(groups, ippGroup(ipp.DelimiterJob, jobAttrs...))
	}
	return ippRequest(ipp.OpPrintJob, reqID, groups...)
}

func ippValidateJobRequest(reqID int32, format string, jobAttrs ...ipp.Attribute) *ipp.Request {
	op := ippOpAttrs()
	if format != "" {
		op = append(op, ippReqMime("document-format", format))
	}
	groups := []*ipp.Group{ippGroup(ipp.DelimiterOperation, op...)}
	if len(jobAttrs) > 0 {
		groups = append(groups, ippGroup(ipp.DelimiterJob, jobAttrs...))
	}
	return ippRequest(ipp.OpValidateJob, reqID, groups...)
}

func ippCreateJobRequest(reqID int32, format string, jobAttrs ...ipp.Attribute) *ipp.Request {
	op := ippOpAttrs()
	if format != "" {
		op = append(op, ippReqMime("document-format", format))
	}
	groups := []*ipp.Group{ippGroup(ipp.DelimiterOperation, op...)}
	if len(jobAttrs) > 0 {
		groups = append(groups, ippGroup(ipp.DelimiterJob, jobAttrs...))
	}
	return ippRequest(ipp.OpCreateJob, reqID, groups...)
}

func ippSendDocumentRequest(reqID int32, jobID int32, last bool, format string, jobAttrs ...ipp.Attribute) *ipp.Request {
	op := ippOpAttrs(
		ippReqInteger("job-id", jobID),
		ippReqBool("last-document", last),
	)
	if format != "" {
		op = append(op, ippReqMime("document-format", format))
	}
	groups := []*ipp.Group{ippGroup(ipp.DelimiterOperation, op...)}
	if len(jobAttrs) > 0 {
		groups = append(groups, ippGroup(ipp.DelimiterJob, jobAttrs...))
	}
	return ippRequest(ipp.OpSendDocument, reqID, groups...)
}

func ippGetJobRequest(reqID int32, jobID int32) *ipp.Request {
	return ippRequest(ipp.OpGetJobAttributes, reqID,
		ippGroup(ipp.DelimiterOperation, ippOpAttrs(ippReqInteger("job-id", jobID))...))
}

func ippGetJobsRequest(reqID int32, which string) *ipp.Request {
	op := ippOpAttrs()
	if which != "" {
		op = append(op, ippReqKeyword("which-jobs", which))
	}
	return ippRequest(ipp.OpGetJobs, reqID, ippGroup(ipp.DelimiterOperation, op...))
}

func ippCancelJobRequest(reqID int32, jobID int32) *ipp.Request {
	return ippRequest(ipp.OpCancelJob, reqID,
		ippGroup(ipp.DelimiterOperation, ippOpAttrs(ippReqInteger("job-id", jobID))...))
}

func ippExpectStatus(t *testing.T, resp *ipp.Response, want ipp.StatusCode) {
	t.Helper()
	if resp.Status != want {
		t.Fatalf("IPP status = 0x%04X, want 0x%04X", uint16(resp.Status), uint16(want))
	}
}

func ippPrinterGroup(t *testing.T, resp *ipp.Response) *ipp.Group {
	t.Helper()
	g := resp.Group(ipp.DelimiterPrinter)
	if g == nil {
		t.Fatalf("response has no printer group (status 0x%04X)", uint16(resp.Status))
	}
	return g
}

func ippJobGroup(t *testing.T, resp *ipp.Response) *ipp.Group {
	t.Helper()
	g := resp.Group(ipp.DelimiterJob)
	if g == nil {
		t.Fatalf("response has no job group (status 0x%04X)", uint16(resp.Status))
	}
	return g
}

func ippJobGroups(resp *ipp.Response) []*ipp.Group {
	var out []*ipp.Group
	for _, g := range resp.Groups {
		if g != nil && g.Tag == ipp.DelimiterJob {
			out = append(out, g)
		}
	}
	return out
}

func ippResponseJobID(t *testing.T, resp *ipp.Response) int32 {
	t.Helper()
	v, ok := ippJobGroup(t, resp).Int("job-id")
	if !ok {
		t.Fatal("job group has no integer job-id")
	}
	return int32(v)
}

func ippResponseJobURI(t *testing.T, resp *ipp.Response) string {
	t.Helper()
	u, ok := ippJobGroup(t, resp).URI("job-uri")
	if !ok {
		t.Fatal("job group has no job-uri")
	}
	return u
}

// ippDo sends a request with no document and decodes the response.
func ippDo(t *testing.T, e *testEnv, token string, req *ipp.Request) (*http.Response, []byte, *ipp.Response) {
	t.Helper()
	httpResp, body := ippPost(t, e, token, req, nil)
	ippResp := ippReadResponse(t, body)
	return httpResp, body, ippResp
}

// ippDoDoc sends a request with a document and decodes the response.
func ippDoDoc(t *testing.T, e *testEnv, token string, req *ipp.Request, doc []byte) (*http.Response, []byte, *ipp.Response) {
	t.Helper()
	httpResp, body := ippPost(t, e, token, req, doc)
	ippResp := ippReadResponse(t, body)
	return httpResp, body, ippResp
}

// ippPrintJob submits a PDF with Print-Job and returns the IPP job-id.
func ippPrintJob(t *testing.T, e *testEnv, token string, reqID int32, pdf []byte, jobAttrs ...ipp.Attribute) int32 {
	t.Helper()
	_, _, resp := ippDoDoc(t, e, token, ippPrintJobRequest(reqID, "application/pdf", jobAttrs...), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	return ippResponseJobID(t, resp)
}

func (e *testEnv) ippJobs() []JobRecord {
	e.t.Helper()
	e.svc.mu.Lock()
	defer e.svc.mu.Unlock()
	out := make([]JobRecord, 0, len(e.svc.jobs))
	for _, j := range e.svc.jobs {
		out = append(out, *j)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

func (e *testEnv) ippJobByID(id int32) JobRecord {
	e.t.Helper()
	e.svc.ippMu.Lock()
	recID, ok := e.svc.ippIDToRec[id]
	e.svc.ippMu.Unlock()
	if !ok {
		e.t.Fatalf("no stored job for IPP job-id %d", id)
	}
	e.svc.mu.Lock()
	defer e.svc.mu.Unlock()
	j := e.svc.jobs[recID]
	if j == nil {
		e.t.Fatalf("job record %q is missing", recID)
	}
	return *j
}

func (e *testEnv) ippTempFiles() []string {
	e.t.Helper()
	entries, err := os.ReadDir(e.dir)
	if err != nil {
		e.t.Fatalf("ReadDir(data dir) error = %v", err)
	}
	var out []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), ippTempPrefix) {
			out = append(out, entry.Name())
		}
	}
	return out
}

func (e *testEnv) ippAssertNoTempFiles() {
	e.t.Helper()
	if temp := e.ippTempFiles(); len(temp) != 0 {
		e.t.Fatalf("temporary document files left behind: %v", temp)
	}
}

type ippStateSnapshot struct {
	jobs    int
	files   int
	replays int
	pending int
	nextID  int32
}

func (e *testEnv) ippSnapshot() ippStateSnapshot {
	e.t.Helper()
	var snap ippStateSnapshot
	e.svc.mu.Lock()
	snap.jobs = len(e.svc.jobs)
	e.svc.mu.Unlock()
	snap.files = len(e.jobFiles())
	e.svc.ippMu.Lock()
	snap.replays = len(e.svc.ippReplays)
	snap.pending = len(e.svc.ippPending)
	snap.nextID = e.svc.ippNextJobID
	e.svc.ippMu.Unlock()
	return snap
}

func (e *testEnv) ippAssertSnapshotUnchanged(before ippStateSnapshot, what string) {
	e.t.Helper()
	after := e.ippSnapshot()
	if after != before {
		e.t.Fatalf("%s changed stored state: before %+v, after %+v", what, before, after)
	}
	e.ippAssertNoTempFiles()
}

func (e *testEnv) ippAssertNoStoredJob(what string) {
	e.t.Helper()
	if jobs := e.ippJobs(); len(jobs) != 0 {
		e.t.Fatalf("%s stored %d jobs, want 0", what, len(jobs))
	}
	if files := e.jobFiles(); len(files) != 0 {
		e.t.Fatalf("%s stored files %v, want none", what, files)
	}
	e.ippAssertNoTempFiles()
}

func ippSHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// --- PWG Raster fixtures ---------------------------------------------------

func ippRasterHeader(colorSpace, width, height, resX, resY, bytesPerLine, bitsPerColor, bitsPerPixel, numColors, totalPages uint32) []byte {
	h := make([]byte, 1796)
	copy(h, "PwgRaster")
	put := func(off int, v uint32) {
		binary.BigEndian.PutUint32(h[off:off+4], v)
	}
	put(276, resX)
	put(280, resY)
	put(372, width)
	put(376, height)
	put(384, bitsPerColor)
	put(388, bitsPerPixel)
	put(392, bytesPerLine)
	put(396, 0)
	put(400, colorSpace)
	put(420, numColors)
	put(452, totalPages)
	return h
}

func ippRasterTinySRGBPage(totalPages uint32) []byte {
	h := ippRasterHeader(19, 1, 1, 72, 72, 3, 8, 24, 3, totalPages)
	return append(h, 0x00, 0x00, 0x10, 0x20, 0x30)
}

func ippRasterTinySgrayPage(totalPages uint32) []byte {
	h := ippRasterHeader(18, 1, 1, 72, 72, 1, 8, 8, 1, totalPages)
	return append(h, 0x00, 0x00, 0x80)
}

func ippRasterStream(pages ...[]byte) []byte {
	out := []byte("RaS2")
	for _, p := range pages {
		out = append(out, p...)
	}
	return out
}

// --- Tests -----------------------------------------------------------------

func TestIPPAddressPageLinksBackToAdminAndNoStore(t *testing.T) {
	env := newIPPEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()

	resp, body := env.createAddress(adminCookie, adminCSRF, "member-001", "harbour-front")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201", resp.StatusCode)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("create address Cache-Control = %q, want no-store", got)
	}
	if !strings.Contains(string(body), `<a href="/admin">`) {
		t.Errorf("address page has no link back to /admin: %s", body)
	}
	if !strings.Contains(string(body), "Back to admin") {
		t.Errorf("address page has no back link text: %s", body)
	}
	token := extractAddressToken(t, body)
	rec := env.activeAddress("member-001", "harbour-front")
	if rec == nil {
		t.Fatal("address record not found")
	}

	resp, body = env.replaceAddress(adminCookie, adminCSRF, "member-001", rec.ID)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("replace address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("replace address Cache-Control = %q, want no-store", got)
	}
	if !strings.Contains(string(body), `<a href="/admin">`) {
		t.Errorf("replaced address page has no link back to /admin: %s", body)
	}
	newToken := extractAddressToken(t, body)
	if newToken == token {
		t.Error("replace address kept the same token")
	}
}

func TestIPPBadTokenIndistinguishable(t *testing.T) {
	dir := t.TempDir()
	env := newIPPEnvInDir(t, dir, nil)
	adminCookie, adminCSRF := env.adminLogin()
	_, activeToken := env.ippCreateAddress(adminCookie, adminCSRF, "member-001", "harbour-front", "color")
	withdrawnID, withdrawnToken := env.ippCreateAddress(adminCookie, adminCSRF, "member-002", "harbour-front", "color")
	resp, body := env.withdrawAddress(adminCookie, adminCSRF, "member-002", withdrawnID)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("withdraw address status = %d, want 303 (body %s)", resp.StatusCode, body)
	}

	badTokens := []string{
		strings.Repeat("a", 32),
		strings.Repeat("0", 32),
		withdrawnToken,
		"nope",
		"",
		strings.Repeat("f", 64),
	}
	var firstBody []byte
	for i, tok := range badTokens {
		httpResp, respBody, ippResp := ippDo(t, env, tok, ippGetPrinterRequest(5))
		if httpResp.StatusCode != http.StatusOK {
			t.Errorf("bad token %d: HTTP status = %d, want 200", i, httpResp.StatusCode)
		}
		if ct := httpResp.Header.Get("Content-Type"); ct != "application/ipp" {
			t.Errorf("bad token %d: Content-Type = %q, want application/ipp", i, ct)
		}
		ippExpectStatus(t, ippResp, ipp.StatusClientErrorNotAuthorized)
		if ippResp.RequestID != 5 || ippResp.Version != (ipp.Version{Major: 1, Minor: 1}) {
			t.Errorf("bad token %d: response version %d.%d id %d, want 1.1 id 5",
				i, ippResp.Version.Major, ippResp.Version.Minor, ippResp.RequestID)
		}
		if len(ippResp.Groups) != 1 || ippResp.Groups[0].Tag != ipp.DelimiterOperation {
			t.Errorf("bad token %d: groups = %d, want only the operation group", i, len(ippResp.Groups))
		}
		if i == 0 {
			firstBody = respBody
		} else if !bytes.Equal(firstBody, respBody) {
			t.Errorf("bad token %d: response body differs from the unknown-token body", i)
		}
		if tok != "" && bytes.Contains(respBody, []byte(tok)) {
			t.Errorf("bad token %d: response body echoes the token", i)
		}
	}
	env.ippAssertNoStoredJob("bad tokens")
	if snap := env.ippSnapshot(); snap.replays != 0 || snap.pending != 0 || snap.nextID != 1 {
		t.Errorf("bad tokens changed IPP state: %+v", snap)
	}

	// A job sent to a bad token is refused the same way and stores nothing.
	_, _, resp2 := ippDoDoc(t, env, strings.Repeat("a", 32), ippPrintJobRequest(6, "application/pdf"), makeTestPDF(1))
	ippExpectStatus(t, resp2, ipp.StatusClientErrorNotAuthorized)
	env.ippAssertNoStoredJob("Print-Job to unknown token")

	// The active token still works.
	_, _, okResp := ippDo(t, env, activeToken, ippGetPrinterRequest(7))
	ippExpectStatus(t, okResp, ipp.StatusSuccessfulOK)
	ippPrinterGroup(t, okResp)

	// Addresses whose person or printer is no longer in the settings are
	// refused exactly like an unknown token.
	_, personGoneToken := env.ippCreateAddress(adminCookie, adminCSRF, "member-002", "harbour-copy", "monochrome")
	_, printerGoneToken := env.ippCreateAddress(adminCookie, adminCSRF, "member-001", "harbour-copy", "monochrome")
	env2 := newIPPEnvInDir(t, dir, func(cfg *Config) {
		cfg.People = []string{"member-001"}
		cfg.Printers = []protocol.Printer{
			{ID: "harbour-front", Name: "Front office", Paper: []string{"A4", "A3"}, Color: true, Duplex: true, PDFDirect: true},
		}
		cfg.PrintPCs = []PrintPCConfig{
			{ID: "harbour-front-pc", Printer: "harbour-front", TokenSHA256: protocol.HashToken(testPCFrontToken)},
		}
	})
	_, unknownBody, unknownResp := ippDo(t, env2, strings.Repeat("a", 32), ippGetPrinterRequest(9))
	ippExpectStatus(t, unknownResp, ipp.StatusClientErrorNotAuthorized)
	for name, tok := range map[string]string{
		"person removed":  personGoneToken,
		"printer removed": printerGoneToken,
	} {
		_, respBody, ippResp := ippDo(t, env2, tok, ippGetPrinterRequest(9))
		ippExpectStatus(t, ippResp, ipp.StatusClientErrorNotAuthorized)
		if !bytes.Equal(respBody, unknownBody) {
			t.Errorf("%s: response differs from the unknown-token response", name)
		}
		if bytes.Contains(respBody, []byte(tok)) {
			t.Errorf("%s: response echoes the token", name)
		}
	}
	_, _, stillOK := ippDo(t, env2, activeToken, ippGetPrinterRequest(9))
	ippExpectStatus(t, stillOK, ipp.StatusSuccessfulOK)
}

// ippRequiredPrinterAttributeNames is the union of PWG 5100.14-2013 Table 6
// (Required Printer Description Attributes), Table 8 (Required Job Template
// Attributes) and the IPP Everywhere 1.1 job template additions, minus the
// Table 6 attributes the service omits. ipp-features-supported is answered
// with the keyword none because the service does not claim the IPP Everywhere
// profile.
var ippRequiredPrinterAttributeNames = []string{
	// PWG 5100.14 Table 6.
	"charset-configured",
	"charset-supported",
	"color-supported",
	"compression-supported",
	"copies-default",
	"copies-supported",
	"document-format-default",
	"document-format-supported",
	"document-password-supported",
	"finishings-default",
	"finishings-supported",
	"generated-natural-language-supported",
	"identify-actions-default",
	"identify-actions-supported",
	"ipp-features-supported",
	"ipp-versions-supported",
	"job-constraints-supported",
	"job-creation-attributes-supported",
	"job-ids-supported",
	"job-preferred-attributes-supported",
	"job-resolvers-supported",
	"media-bottom-margin-supported",
	"media-col-database",
	"media-col-default",
	"media-col-ready",
	"media-col-supported",
	"media-default",
	"media-left-margin-supported",
	"media-ready",
	"media-right-margin-supported",
	"media-size-supported",
	"media-source-supported",
	"media-supported",
	"media-top-margin-supported",
	"media-type-supported",
	"multiple-document-jobs-supported",
	"multiple-operation-timeout",
	"multiple-operation-timeout-action",
	"natural-language-configured",
	"operations-supported",
	"orientation-requested-default",
	"orientation-requested-supported",
	"output-bin-default",
	"output-bin-supported",
	"overrides-supported",
	"page-ranges-supported",
	"pages-per-minute",
	"pages-per-minute-color",
	"print-color-mode-default",
	"print-color-mode-supported",
	"print-content-optimize-default",
	"print-content-optimize-supported",
	"print-rendering-intent-default",
	"print-rendering-intent-supported",
	"print-quality-default",
	"print-quality-supported",
	"printer-alert",
	"printer-alert-description",
	"printer-config-change-date-time",
	"printer-config-change-time",
	"printer-device-id",
	"printer-geo-location",
	"printer-get-attributes-supported",
	"printer-icc-profiles",
	"printer-icons",
	"printer-info",
	"printer-is-accepting-jobs",
	"printer-location",
	"printer-make-and-model",
	"printer-more-info",
	"printer-name",
	"printer-organization",
	"printer-organizational-unit",
	"printer-resolution-default",
	"printer-resolution-supported",
	"printer-state",
	"printer-state-change-date-time",
	"printer-state-change-time",
	"printer-state-message",
	"printer-state-reasons",
	"printer-supply",
	"printer-supply-description",
	"printer-supply-info-uri",
	"printer-up-time",
	"printer-uri-supported",
	"printer-uuid",
	"pwg-raster-document-resolution-supported",
	"pwg-raster-document-sheet-back",
	"pwg-raster-document-type-supported",
	"queued-job-count",
	"sides-default",
	"sides-supported",
	"uri-security-supported",
	"uri-authentication-supported",
	"which-jobs-supported",
	// PWG 5100.14 Table 8 job template attributes.
	"media-col.media-bottom-margin",
	"media-col.media-left-margin",
	"media-col.media-right-margin",
	"media-col.media-size",
	"media-col.media-source",
	"media-col.media-top-margin",
	"media-col.media-type",
	"multiple-document-handling-default",
	"multiple-document-handling-supported",
	// IPP Everywhere 1.1 additions.
	"job-hold-until-default",
	"job-hold-until-supported",
	"job-priority-default",
	"job-priority-supported",
	"job-sheets-default",
	"job-sheets-supported",
	"number-up-default",
	"number-up-supported",
	"print-scaling-default",
	"print-scaling-supported",
	"pdl-override-supported",
	"printer-current-time",
	"multiple-operation-time-out",
}

func ippStringsAttr(t *testing.T, g *ipp.Group, name string) []string {
	t.Helper()
	a := g.Get(name)
	if a == nil {
		t.Fatalf("printer group has no %s", name)
	}
	vals, ok := a.Strings()
	if !ok {
		t.Fatalf("%s is not a string-like attribute", name)
	}
	return vals
}

func ippContainsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestIPPGetPrinterAttributes(t *testing.T) {
	env, clock := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	monoToken := env.ippNewAddress("member-001", "harbour-copy")
	adminCookie, adminCSRF := env.adminLogin()
	_, bwFrontToken := env.ippCreateAddress(adminCookie, adminCSRF, "member-001", "harbour-front", "monochrome")
	basePrinterURI := "https://prints.harbour-house.example/print/" + token

	httpResp, body, resp := ippDo(t, env, token, ippGetPrinterRequest(1))
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("Get-Printer-Attributes HTTP status = %d, want 200", httpResp.StatusCode)
	}
	if ct := httpResp.Header.Get("Content-Type"); ct != "application/ipp" {
		t.Errorf("Content-Type = %q, want application/ipp", ct)
	}
	if cc := httpResp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	if nosniff := httpResp.Header.Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", nosniff)
	}
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if resp.Version != (ipp.Version{Major: 1, Minor: 1}) || resp.RequestID != 1 {
		t.Errorf("response version %d.%d id %d, want 1.1 id 1", resp.Version.Major, resp.Version.Minor, resp.RequestID)
	}
	op := resp.Group(ipp.DelimiterOperation)
	if op == nil {
		t.Fatal("response has no operation group")
	}
	if v, ok := op.Charset("attributes-charset"); !ok || v != "utf-8" {
		t.Errorf("attributes-charset = (%q, %v), want (utf-8, true)", v, ok)
	}
	if v, ok := op.Get("attributes-natural-language").StringValue(); !ok || v != "en" {
		t.Errorf("attributes-natural-language = (%q, %v), want (en, true)", v, ok)
	}

	g := ippPrinterGroup(t, resp)
	mediaColMembers := map[string]bool{}
	for _, name := range ippRequiredPrinterAttributeNames {
		if member, ok := strings.CutPrefix(name, "media-col."); ok {
			// Table 8 names media-col members in dotted form; they live
			// inside media-col-supported and the media-col collections.
			mediaColMembers[member] = true
			continue
		}
		if g.Get(name) == nil {
			t.Errorf("Get-Printer-Attributes is missing required attribute %q", name)
		}
	}

	// The service does not claim the IPP Everywhere profile, so the required
	// ipp-features-supported attribute carries the keyword none and no
	// ipp-everywhere feature keyword.
	features := g.Get("ipp-features-supported")
	if features == nil {
		t.Fatal("Get-Printer-Attributes has no ipp-features-supported")
	}
	if features.Tag != ipp.TagKeyword {
		t.Errorf("ipp-features-supported tag = 0x%02x, want keyword (0x%02x)", features.Tag, ipp.TagKeyword)
	}
	if v, ok := features.Keyword(); !ok || v != "none" {
		t.Errorf("ipp-features-supported = (%q, %v), want keyword none", v, ok)
	}
	if bytes.Contains(body, []byte("ipp-everywhere")) {
		t.Error("Get-Printer-Attributes advertises ipp-everywhere")
	}
	if v, ok := g.Int("document-password-supported"); !ok || v != 0 {
		t.Errorf("document-password-supported = (%d, %v), want 0", v, ok)
	}
	// Attributes the service does not implement are not named, so re-adding
	// any of them fails here.
	for _, name := range []string{
		"feed-orientation-default",
		"feed-orientation-supported",
		"job-password-supported",
		"job-account-id-default",
		"job-account-id-supported",
		"job-accounting-user-id-default",
		"job-accounting-user-id-supported",
		"job-password-encryption-supported",
		"job-retention-period",
		"printer-charge-info",
		"printer-charge-info-uri",
		"printer-mandatory-job-attributes",
	} {
		if g.Get(name) != nil {
			t.Errorf("Get-Printer-Attributes names removed attribute %q", name)
		}
	}
	// The media-col collections carry no media-source-properties member.
	for _, attrName := range []string{"media-col-database", "media-col-ready"} {
		attr := g.Get(attrName)
		if attr == nil || attr.Tag != ipp.TagBegCollection {
			t.Fatalf("%s = %+v, want collection", attrName, attr)
		}
		for _, colBody := range attr.Values {
			members, ok := parseIPPCollection(colBody)
			if !ok {
				t.Errorf("%s value does not parse", attrName)
				continue
			}
			for _, member := range members {
				if member.name == "media-source-properties" {
					t.Errorf("%s contains media-source-properties", attrName)
				}
			}
		}
	}

	if v, ok := g.Charset("charset-configured"); !ok || v != "utf-8" {
		t.Errorf("charset-configured = (%q, %v), want utf-8", v, ok)
	}
	if v, ok := g.Charset("charset-supported"); !ok || v != "utf-8" {
		t.Errorf("charset-supported = (%q, %v), want utf-8", v, ok)
	}
	if v, ok := g.Get("natural-language-configured").StringValue(); !ok || v != "en" {
		t.Errorf("natural-language-configured = (%q, %v), want en", v, ok)
	}
	if v, ok := g.Get("generated-natural-language-supported").StringValue(); !ok || v != "en" {
		t.Errorf("generated-natural-language-supported = (%q, %v), want en", v, ok)
	}
	if v, ok := g.Bool("color-supported"); !ok || !v {
		t.Errorf("color-supported = (%v, %v), want true", v, ok)
	}
	if v, ok := g.Get("printer-name").StringValue(); !ok || v != "Front office color" {
		t.Errorf("color printer-name = (%q, %v), want Front office color", v, ok)
	}
	_, _, bwResp := ippDo(t, env, bwFrontToken, ippGetPrinterRequest(10))
	ippExpectStatus(t, bwResp, ipp.StatusSuccessfulOK)
	bwGroup := ippPrinterGroup(t, bwResp)
	if v, ok := bwGroup.Bool("color-supported"); !ok || v {
		t.Errorf("monochrome address color-supported = (%v, %v), want false", v, ok)
	}
	if v, ok := bwGroup.Get("printer-name").StringValue(); !ok || v != "Front office" {
		t.Errorf("monochrome printer-name = (%q, %v), want Front office", v, ok)
	}
	_, _, bwColorResp := ippDoDoc(t, env, bwFrontToken, ippPrintJobRequest(11, "application/pdf",
		ippReqKeyword("print-color-mode", "color")), makeTestPDF(1))
	ippExpectStatus(t, bwColorResp, ipp.StatusSuccessfulOK)
	if j := env.ippJobByID(ippResponseJobID(t, bwColorResp)); j.Options.Color {
		t.Errorf("monochrome address color request stored options = %+v, want monochrome", j.Options)
	}
	if v, ok := g.MimeMediaType("document-format-default"); !ok || v != "application/pdf" {
		t.Errorf("document-format-default = (%q, %v), want application/pdf", v, ok)
	}
	formats := ippStringsAttr(t, g, "document-format-supported")
	if !ippContainsString(formats, "application/pdf") || !ippContainsString(formats, "image/pwg-raster") {
		t.Errorf("document-format-supported = %v, want application/pdf and image/pwg-raster", formats)
	}
	rasterTypes := ippStringsAttr(t, g, "pwg-raster-document-type-supported")
	for _, want := range []string{"sgray_8", "srgb_8", "cmyk_8"} {
		if !ippContainsString(rasterTypes, want) {
			t.Errorf("pwg-raster-document-type-supported = %v, missing %q", rasterTypes, want)
		}
	}
	if v, ok := g.Keyword("pwg-raster-document-sheet-back"); !ok || v != "normal" {
		t.Errorf("pwg-raster-document-sheet-back = (%q, %v), want normal", v, ok)
	}
	if v, ok := g.Int("copies-default"); !ok || v != 1 {
		t.Errorf("copies-default = (%d, %v), want 1", v, ok)
	}
	copiesRange := g.Get("copies-supported")
	if copiesRange == nil || copiesRange.Tag != ipp.TagRangeOfInteger || len(copiesRange.Raw()) != 8 {
		t.Fatalf("copies-supported = %+v, want rangeOfInteger of 8 bytes", copiesRange)
	}
	lo := int32(binary.BigEndian.Uint32(copiesRange.Raw()[0:4]))
	hi := int32(binary.BigEndian.Uint32(copiesRange.Raw()[4:8]))
	if lo != 1 || hi != protocol.MaxCopies {
		t.Errorf("copies-supported = %d..%d, want 1..%d", lo, hi, protocol.MaxCopies)
	}
	sides := ippStringsAttr(t, g, "sides-supported")
	if !ippContainsString(sides, "one-sided") || !ippContainsString(sides, "two-sided-long-edge") || !ippContainsString(sides, "two-sided-short-edge") {
		t.Errorf("sides-supported = %v, want one-sided and two-sided-long-edge", sides)
	}
	if v, ok := g.Keyword("sides-default"); !ok || v != "one-sided" {
		t.Errorf("sides-default = (%q, %v), want one-sided", v, ok)
	}
	colorModes := ippStringsAttr(t, g, "print-color-mode-supported")
	for _, want := range []string{"color", "monochrome"} {
		if !ippContainsString(colorModes, want) {
			t.Errorf("print-color-mode-supported = %v, missing %q", colorModes, want)
		}
	}
	if ippContainsString(colorModes, "auto") {
		t.Errorf("print-color-mode-supported = %v, must not advertise auto", colorModes)
	}
	if v, ok := g.Keyword("print-color-mode-default"); !ok || v != "monochrome" {
		t.Errorf("print-color-mode-default = (%q, %v), want monochrome", v, ok)
	}
	media := ippStringsAttr(t, g, "media-supported")
	if !ippContainsString(media, "iso_a4_210x297mm") || !ippContainsString(media, "iso_a3_297x420mm") {
		t.Errorf("media-supported = %v, want standard A4 and A3 names", media)
	}
	if v, ok := g.Keyword("media-default"); !ok || v != "iso_a4_210x297mm" {
		t.Errorf("media-default = (%q, %v), want standard A4 name", v, ok)
	}
	colSupported := ippStringsAttr(t, g, "media-col-supported")
	for member := range mediaColMembers {
		if !ippContainsString(colSupported, member) {
			t.Errorf("media-col-supported = %v, missing required member %q", colSupported, member)
		}
	}
	colDefault := g.Get("media-col-default")
	if colDefault == nil || colDefault.Tag != ipp.TagBegCollection {
		t.Fatalf("media-col-default = %+v, want collection", colDefault)
	}
	if paper, ok := parseMediaColPaper(colDefault.Raw()); !ok || paper != "A4" {
		t.Errorf("media-col-default paper = (%q, %v), want A4", paper, ok)
	}
	defaultMembers, ok := parseIPPCollection(colDefault.Raw())
	if !ok {
		t.Fatalf("media-col-default is not a parsable collection")
	}
	defaultMemberNames := map[string]bool{}
	defaultMembersByName := map[string]ippColMember{}
	for _, m := range defaultMembers {
		defaultMemberNames[m.name] = true
		defaultMembersByName[m.name] = m
	}
	for _, member := range []string{"media-size", "media-size-name", "media-source", "media-type", "media-bottom-margin", "media-left-margin", "media-right-margin", "media-top-margin"} {
		if !defaultMemberNames[member] {
			t.Errorf("media-col-default members = %v, missing %q", defaultMemberNames, member)
		}
	}
	for _, margin := range []string{"media-bottom-margin", "media-left-margin", "media-right-margin", "media-top-margin"} {
		m := defaultMembersByName[margin]
		if len(m.val) != 4 || int32(binary.BigEndian.Uint32(m.val)) != 423 {
			t.Errorf("media-col-default %s = %v, want 423", margin, m.val)
		}
	}
	for _, attr := range []string{"media-bottom-margin-supported", "media-left-margin-supported", "media-right-margin-supported", "media-top-margin-supported"} {
		if values := g.Get(attr); values == nil || len(values.Values) != 1 || len(values.Values[0]) != 4 || int32(binary.BigEndian.Uint32(values.Values[0])) != 423 {
			t.Errorf("%s = %+v, want only 423", attr, values)
		}
	}
	colDB := g.Get("media-col-database")
	if colDB == nil || colDB.Tag != ipp.TagBegCollection || len(colDB.Values) != 2 {
		t.Fatalf("media-col-database = %+v, want 2 collection values", colDB)
	}
	var dbPapers []string
	for _, body := range colDB.Values {
		paper, ok := parseMediaColPaper(body)
		if !ok {
			t.Errorf("media-col-database value is not a media-col we can read")
			continue
		}
		dbPapers = append(dbPapers, paper)
		members, ok := parseIPPCollection(body)
		if !ok {
			t.Errorf("media-col-database value does not parse")
			continue
		}
		for _, margin := range []string{"media-bottom-margin", "media-left-margin", "media-right-margin", "media-top-margin"} {
			found := false
			for _, m := range members {
				if m.name == margin {
					found = len(m.val) == 4 && int32(binary.BigEndian.Uint32(m.val)) == 423
				}
			}
			if !found {
				t.Errorf("media-col-database %s missing value 423", margin)
			}
		}
	}
	if !ippContainsString(dbPapers, "A4") || !ippContainsString(dbPapers, "A3") {
		t.Errorf("media-col-database papers = %v, want A4 and A3", dbPapers)
	}
	sizeSupported := g.Get("media-size-supported")
	if sizeSupported == nil || sizeSupported.Tag != ipp.TagBegCollection || len(sizeSupported.Values) != 2 {
		t.Fatalf("media-size-supported = %+v, want 2 collection values", sizeSupported)
	}
	for _, body := range sizeSupported.Values {
		members, ok := parseIPPCollection(body)
		if !ok {
			t.Fatalf("media-size-supported value does not parse")
		}
		seen := map[string]int32{}
		for _, m := range members {
			if len(m.val) == 4 {
				seen[m.name] = int32(binary.BigEndian.Uint32(m.val))
			}
		}
		if _, ok := paperFromDimensions(seen["x-dimension"], seen["y-dimension"]); !ok {
			t.Errorf("media-size-supported value = %v, want A4 or A3 dimensions", seen)
		}
	}
	opsAttr := g.Get("operations-supported")
	if opsAttr == nil {
		t.Fatal("operations-supported is missing")
	}
	ops, ok := opsAttr.Enums()
	if !ok {
		t.Fatal("operations-supported is not an enum list")
	}
	for _, want := range []int{0x0002, 0x0004, 0x0005, 0x0006, 0x0008, 0x0009, 0x000A, 0x000B} {
		found := false
		for _, got := range ops {
			if got == want {
				found = true
			}
		}
		if !found {
			t.Errorf("operations-supported = %v, missing 0x%04X", ops, want)
		}
	}
	if v := ippStringsAttr(t, g, "ipp-versions-supported"); !ippContainsString(v, "1.1") || !ippContainsString(v, "2.0") {
		t.Errorf("ipp-versions-supported = %v, want 1.1 and 2.0", v)
	}
	which := ippStringsAttr(t, g, "which-jobs-supported")
	for _, want := range []string{"completed", "not-completed", "all"} {
		if !ippContainsString(which, want) {
			t.Errorf("which-jobs-supported = %v, missing %q", which, want)
		}
	}
	if v, ok := g.Get("printer-name").StringValue(); !ok || v != "Front office color" {
		t.Errorf("printer-name = (%q, %v), want Front office color", v, ok)
	}
	if v, ok := g.Text("printer-info"); !ok || v != "Front office color" {
		t.Errorf("printer-info = (%q, %v), want Front office color", v, ok)
	}
	if v, ok := g.Text("printer-make-and-model"); !ok || v != "Front office color" {
		t.Errorf("printer-make-and-model = (%q, %v), want Front office color", v, ok)
	}
	if v, ok := g.Bool("printer-is-accepting-jobs"); !ok || !v {
		t.Errorf("printer-is-accepting-jobs = (%v, %v), want true", v, ok)
	}
	if v, ok := g.Enum("printer-state"); !ok || v != 3 {
		t.Errorf("printer-state = (%d, %v), want 3 (idle)", v, ok)
	}
	if v, ok := g.Keyword("printer-state-reasons"); !ok || v != "none" {
		t.Errorf("printer-state-reasons = (%q, %v), want none", v, ok)
	}
	if v, ok := g.URI("printer-uri-supported"); !ok || v != basePrinterURI {
		t.Errorf("printer-uri-supported = (%q, %v), want %q", v, ok, basePrinterURI)
	}
	if v, ok := g.URI("printer-uuid"); !ok || !strings.HasPrefix(v, "urn:uuid:") || len(v) != len("urn:uuid:")+36 {
		t.Errorf("printer-uuid = (%q, %v), want urn:uuid with 36 hex groups", v, ok)
	}
	if v, ok := g.Int("printer-up-time"); !ok || v != int(clock.Now().Unix()) {
		t.Errorf("printer-up-time = (%d, %v), want current Unix time %d", v, ok, clock.Now().Unix())
	}
	if v, ok := g.Int("queued-job-count"); !ok || v != 0 {
		t.Errorf("queued-job-count = (%d, %v), want 0", v, ok)
	}
	if v, ok := g.Int("pages-per-minute-color"); !ok || v != 1 {
		t.Errorf("pages-per-minute-color = (%d, %v), want 1 on a color printer", v, ok)
	}
	if a := g.Get("printer-current-time"); a == nil || a.Tag != ipp.TagDateTime || len(a.Raw()) != 11 {
		t.Errorf("printer-current-time = %+v, want an 11-byte dateTime", a)
	}

	// A monochrome single-sided A4 printer advertises only what it can do.
	_, _, monoResp := ippDo(t, env, monoToken, ippGetPrinterRequest(2))
	ippExpectStatus(t, monoResp, ipp.StatusSuccessfulOK)
	mono := ippPrinterGroup(t, monoResp)
	if v, ok := mono.Bool("color-supported"); !ok || v {
		t.Errorf("mono color-supported = (%v, %v), want false", v, ok)
	}
	monoColor := ippStringsAttr(t, mono, "print-color-mode-supported")
	if ippContainsString(monoColor, "color") {
		t.Errorf("mono print-color-mode-supported = %v, must not offer color", monoColor)
	}
	if len(monoColor) != 1 || monoColor[0] != "monochrome" {
		t.Errorf("mono print-color-mode-supported = %v, want only monochrome", monoColor)
	}
	if v, ok := mono.Keyword("print-color-mode-default"); !ok || v != "monochrome" {
		t.Errorf("mono print-color-mode-default = (%q, %v), want monochrome", v, ok)
	}
	monoSides := ippStringsAttr(t, mono, "sides-supported")
	if len(monoSides) != 1 || monoSides[0] != "one-sided" {
		t.Errorf("mono sides-supported = %v, want only one-sided", monoSides)
	}
	if v, ok := mono.Keyword("sides-default"); !ok || v != "one-sided" {
		t.Errorf("mono sides-default = (%q, %v), want one-sided", v, ok)
	}
	monoTypes := ippStringsAttr(t, mono, "pwg-raster-document-type-supported")
	if len(monoTypes) != 1 || monoTypes[0] != "sgray_8" {
		t.Errorf("mono pwg-raster-document-type-supported = %v, want only sgray_8", monoTypes)
	}
	if monoMedia := ippStringsAttr(t, mono, "media-supported"); len(monoMedia) != 1 || monoMedia[0] != "iso_a4_210x297mm" {
		t.Errorf("mono media-supported = %v, want only A4", monoMedia)
	}
	if mono.Get("pages-per-minute-color") != nil {
		t.Error("mono printer advertises pages-per-minute-color")
	}

	// requested-attributes: individual names.
	_, _, subResp := ippDo(t, env, token, ippGetPrinterRequest(3, "printer-name", "queued-job-count"))
	ippExpectStatus(t, subResp, ipp.StatusSuccessfulOK)
	sub := ippPrinterGroup(t, subResp)
	if len(sub.Attributes) != 2 || sub.Get("printer-name") == nil || sub.Get("queued-job-count") == nil {
		t.Errorf("requested two names returned %d attributes: %+v", len(sub.Attributes), sub.Attributes)
	}

	// printer-description excludes job template attributes.
	_, _, descResp := ippDo(t, env, token, ippGetPrinterRequest(4, "printer-description"))
	ippExpectStatus(t, descResp, ipp.StatusSuccessfulOK)
	desc := ippPrinterGroup(t, descResp)
	if desc.Get("printer-name") == nil || desc.Get("color-supported") == nil || desc.Get("operations-supported") == nil {
		t.Error("printer-description is missing printer description attributes")
	}
	for _, name := range []string{"copies-default", "copies-supported", "sides-default", "sides-supported", "media-default", "media-supported", "media-col-default", "print-color-mode-default"} {
		if desc.Get(name) != nil {
			t.Errorf("printer-description includes job template attribute %q", name)
		}
	}

	// job-template excludes printer description attributes.
	_, _, tmplResp := ippDo(t, env, token, ippGetPrinterRequest(5, "job-template"))
	ippExpectStatus(t, tmplResp, ipp.StatusSuccessfulOK)
	tmpl := ippPrinterGroup(t, tmplResp)
	for _, name := range []string{"copies-default", "copies-supported", "sides-default", "sides-supported", "media-default", "media-supported", "media-col-default", "print-color-mode-default", "print-color-mode-supported"} {
		if tmpl.Get(name) == nil {
			t.Errorf("job-template is missing %q", name)
		}
	}
	for _, name := range []string{"printer-name", "color-supported", "operations-supported", "queued-job-count", "document-format-default"} {
		if tmpl.Get(name) != nil {
			t.Errorf("job-template includes printer description attribute %q", name)
		}
	}

	// all returns the full set.
	_, _, allResp := ippDo(t, env, token, ippGetPrinterRequest(6, "all"))
	ippExpectStatus(t, allResp, ipp.StatusSuccessfulOK)
	all := ippPrinterGroup(t, allResp)
	if len(all.Attributes) != len(g.Attributes) {
		t.Errorf("requested-attributes=all returned %d attributes, want %d", len(all.Attributes), len(g.Attributes))
	}

	// A mix of a group name and an individual name.
	_, _, mixResp := ippDo(t, env, token, ippGetPrinterRequest(7, "printer-description", "printer-name", "copies-default"))
	ippExpectStatus(t, mixResp, ipp.StatusSuccessfulOK)
	mix := ippPrinterGroup(t, mixResp)
	if mix.Get("printer-name") == nil || mix.Get("copies-default") == nil || mix.Get("color-supported") == nil {
		t.Error("mixed requested-attributes is missing attributes")
	}

	// Unknown requested name yields an empty printer group, not an error.
	_, _, noneResp := ippDo(t, env, token, ippGetPrinterRequest(8, "no-such-attribute"))
	ippExpectStatus(t, noneResp, ipp.StatusSuccessfulOK)
	if none := ippPrinterGroup(t, noneResp); len(none.Attributes) != 0 {
		t.Errorf("unknown requested-attributes returned %d attributes, want 0", len(none.Attributes))
	}

	// A requested-attributes value with the wrong syntax is a bad request.
	badReq := ippRequest(ipp.OpGetPrinterAttributes, 9, ippGroup(ipp.DelimiterOperation,
		ippOpAttrs(ippReqInteger("requested-attributes", 1))...))
	_, _, badResp := ippDo(t, env, token, badReq)
	ippExpectStatus(t, badResp, ipp.StatusClientErrorBadRequest)

	// queued-job-count counts this person's jobs on this printer only. The
	// monochrome-address colour request above is member-001's job on
	// harbour-front too.
	clock.Tick(2 * time.Minute)
	ippPrintJob(t, env, token, 20, makeTestPDF(1))
	clock.Tick(2 * time.Minute)
	ippPrintJob(t, env, token, 21, makeTestPDF(1))
	clock.Tick(2 * time.Minute)
	otherToken := env.ippNewAddress("member-002", "harbour-front")
	ippPrintJob(t, env, otherToken, 22, makeTestPDF(1))
	clock.Tick(2 * time.Minute)
	ippPrintJob(t, env, monoToken, 23, makeTestPDF(1))

	_, _, countResp := ippDo(t, env, token, ippGetPrinterRequest(24, "queued-job-count"))
	ippExpectStatus(t, countResp, ipp.StatusSuccessfulOK)
	if v, ok := ippPrinterGroup(t, countResp).Int("queued-job-count"); !ok || v != 3 {
		t.Errorf("queued-job-count for member-001 on harbour-front = (%d, %v), want 3", v, ok)
	}
	_, _, countResp = ippDo(t, env, otherToken, ippGetPrinterRequest(25, "queued-job-count"))
	if v, ok := ippPrinterGroup(t, countResp).Int("queued-job-count"); !ok || v != 1 {
		t.Errorf("queued-job-count for member-002 on harbour-front = (%d, %v), want 1", v, ok)
	}
	_, _, countResp = ippDo(t, env, monoToken, ippGetPrinterRequest(26, "queued-job-count"))
	if v, ok := ippPrinterGroup(t, countResp).Int("queued-job-count"); !ok || v != 1 {
		t.Errorf("queued-job-count for member-001 on harbour-copy = (%d, %v), want 1", v, ok)
	}
	env.ippAssertNoTempFiles()
}

// ippPrinterUUIDAttr reads printer-uuid from one Get-Printer-Attributes answer
// for token, optionally with requested-attributes.
func ippPrinterUUIDAttr(t *testing.T, env *testEnv, token string, reqID int32, requested ...string) string {
	t.Helper()
	_, _, resp := ippDo(t, env, token, ippGetPrinterRequest(reqID, requested...))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	g := ippPrinterGroup(t, resp)
	v, ok := g.URI("printer-uuid")
	if !ok {
		t.Fatalf("Get-Printer-Attributes (requested %v) has no printer-uuid", requested)
	}
	return v
}

func TestIPPPrinterUUIDFromAddressRecordID(t *testing.T) {
	env := newIPPEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()

	colorID, colorToken := env.ippCreateAddress(adminCookie, adminCSRF, "member-001", "harbour-front", "color")
	_, bwToken := env.ippCreateAddress(adminCookie, adminCSRF, "member-001", "harbour-front", "monochrome")
	_, otherToken := env.ippCreateAddress(adminCookie, adminCSRF, "member-002", "harbour-front", "color")
	_, sameKindToken := env.ippCreateAddress(adminCookie, adminCSRF, "member-001", "harbour-front", "color")

	colorUUID := ippPrinterUUIDAttr(t, env, colorToken, 1)
	bwUUID := ippPrinterUUIDAttr(t, env, bwToken, 2)
	otherUUID := ippPrinterUUIDAttr(t, env, otherToken, 3)
	sameKindUUID := ippPrinterUUIDAttr(t, env, sameKindToken, 4)

	// Every answer is urn:uuid with a version 4 RFC 4122 UUID body.
	for name, u := range map[string]string{
		"color":        colorUUID,
		"B&W":          bwUUID,
		"other person": otherUUID,
		"same kind":    sameKindUUID,
	} {
		body, ok := strings.CutPrefix(u, "urn:uuid:")
		if !ok || !isUUIDv4(body) {
			t.Errorf("%s printer-uuid = %q, want urn:uuid with a version 4 UUID", name, u)
		}
	}

	// Two addresses of one printer have different uuids, whether they differ
	// by kind, by person, or in neither.
	if colorUUID == bwUUID {
		t.Errorf("color and B&W addresses of one printer share printer-uuid %q", colorUUID)
	}
	if colorUUID == otherUUID {
		t.Errorf("two people's color addresses of one printer share printer-uuid %q", colorUUID)
	}
	if colorUUID == sameKindUUID {
		t.Errorf("two color addresses for one person and printer share printer-uuid %q", colorUUID)
	}

	// The same address answers with the same uuid every time and in every
	// requested-attributes answer that includes it.
	if again := ippPrinterUUIDAttr(t, env, colorToken, 5); again != colorUUID {
		t.Errorf("second answer printer-uuid = %q, want %q", again, colorUUID)
	}
	for i, requested := range [][]string{
		{"printer-uuid"},
		{"all"},
		{"printer-description"},
		{"printer-description", "job-template"},
	} {
		if got := ippPrinterUUIDAttr(t, env, colorToken, int32(10+i), requested...); got != colorUUID {
			t.Errorf("requested-attributes %v printer-uuid = %q, want %q", requested, got, colorUUID)
		}
	}
	_, _, tmplResp := ippDo(t, env, colorToken, ippGetPrinterRequest(20, "job-template"))
	ippExpectStatus(t, tmplResp, ipp.StatusSuccessfulOK)
	if ippPrinterGroup(t, tmplResp).Get("printer-uuid") != nil {
		t.Error("job-template requested-attributes includes printer-uuid")
	}

	// The uuid is not built from the token or the public address.
	for name, pair := range map[string]struct {
		uuid  string
		token string
	}{
		"color": {uuid: colorUUID, token: colorToken},
		"B&W":   {uuid: bwUUID, token: bwToken},
	} {
		if strings.Contains(pair.uuid, pair.token) {
			t.Errorf("%s printer-uuid contains the token", name)
		}
		if strings.Contains(pair.uuid, "prints.harbour-house.example") || strings.Contains(pair.uuid, "/print/") {
			t.Errorf("%s printer-uuid contains the public address", name)
		}
	}

	// Changing only the address record id, with the same token, changes the
	// uuid: the record id is the only input.
	env.svc.mu.Lock()
	rec := env.svc.addrByHash[protocol.HashToken(colorToken)]
	if rec == nil || rec.ID != colorID {
		env.svc.mu.Unlock()
		t.Fatalf("stored address record for the color token = %+v, want id %q", rec, colorID)
	}
	rec.ID = "addr-changed-only"
	env.svc.mu.Unlock()
	if changed := ippPrinterUUIDAttr(t, env, colorToken, 30); changed == colorUUID {
		t.Errorf("printer-uuid did not change when only the address record id changed: %q", changed)
	}
}

func TestIPPPrinterNameAndInfoMatchAddressKind(t *testing.T) {
	env := newIPPEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()
	_, colorToken := env.ippCreateAddress(adminCookie, adminCSRF, "member-001", "harbour-front", "color")
	_, bwToken := env.ippCreateAddress(adminCookie, adminCSRF, "member-001", "harbour-front", "monochrome")
	_, monoToken := env.ippCreateAddress(adminCookie, adminCSRF, "member-001", "harbour-copy", "monochrome")

	for _, tc := range []struct {
		name  string
		token string
		want  string
	}{
		{"color address of a color printer", colorToken, "Front office color"},
		{"B&W address of a color printer", bwToken, "Front office"},
		{"B&W address of a B&W printer", monoToken, "Copy room"},
	} {
		_, _, resp := ippDo(t, env, tc.token, ippGetPrinterRequest(1))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		g := ippPrinterGroup(t, resp)
		nameAttr := g.Get("printer-name")
		if nameAttr == nil {
			t.Errorf("%s has no printer-name", tc.name)
		} else if v, ok := nameAttr.StringValue(); !ok || v != tc.want {
			t.Errorf("%s printer-name = (%q, %v), want %q", tc.name, v, ok, tc.want)
		}
		if v, ok := g.Text("printer-info"); !ok || v != tc.want {
			t.Errorf("%s printer-info = (%q, %v), want %q", tc.name, v, ok, tc.want)
		}
	}
}

func TestIPPPrinterUUIDStableAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	env1 := newTestEnvInDir(t, dir, nil)
	adminCookie, adminCSRF := env1.adminLogin()
	resp, body := env1.createAddressNamed(adminCookie, adminCSRF, "member-001", "harbour-front", "color", "Office laptop")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create address status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractAddressToken(t, body)
	rec := env1.activeAddressKind("member-001", "harbour-front", "color")
	if rec == nil {
		t.Fatal("created color address was not stored")
	}
	before := ippPrinterUUIDAttr(t, env1, token, 1)

	env1.svc.Close()
	_ = env1.srv.Close()
	_ = env1.ln.Close()

	env2 := newTestEnvInDir(t, dir, nil)
	after := ippPrinterUUIDAttr(t, env2, token, 1)
	if after != before {
		t.Errorf("printer-uuid after restart = %q, want %q (address record id %q)", after, before, rec.ID)
	}
	recs := env2.addressRecords()
	if len(recs) != 1 || recs[0].ID != rec.ID {
		t.Fatalf("address records after restart = %+v, want id %q", recs, rec.ID)
	}
}

func TestIPPCollectionRFC8010MemberEncodingAndMacOSA3Fixture(t *testing.T) {
	wantMember := []byte{0x4a, 0, 0, 0, 15}
	wantMember = append(wantMember, []byte("media-size-name")...)
	wantMember = append(wantMember, 0x44, 0, 0, 0, 2, 'A', '3')
	if got := ippCollectionMember(ipp.TagKeyword, "media-size-name", []byte("A3")); !bytes.Equal(got, wantMember) {
		t.Fatalf("member encoding = %v, want RFC 8010 memberAttrName then empty-named value %v", got, wantMember)
	}
	// macOS media-col bytes: memberAttrName value "media-size-name", then
	// keyword value with an empty attribute name.
	a3 := []byte{0x4a, 0, 0, 0, 15, 'm', 'e', 'd', 'i', 'a', '-', 's', 'i', 'z', 'e', '-', 'n', 'a', 'm', 'e',
		0x44, 0, 0, 0, 16, 'i', 's', 'o', '_', 'a', '3', '_', '2', '9', '7', 'x', '4', '2', '0', 'm', 'm',
		0x37, 0, 0, 0, 0}
	if paper, ok := parseMediaColPaper(a3); !ok || paper != protocol.PaperA3 {
		t.Fatalf("macOS A3 media-col = (%q, %v), want A3", paper, ok)
	}
}

// readIPPResponseCollections is a small independent RFC 8010 wire reader used
// only to check that an entire response contains well-formed collections.
func readIPPResponseCollections(wire []byte) (int, bool) {
	if len(wire) < 8 {
		return 0, false
	}
	pos, collections := 8, 0
	for pos < len(wire) {
		tag := wire[pos]
		if tag < 0x10 {
			pos++
			continue
		}
		pos++
		if len(wire)-pos < 2 {
			return 0, false
		}
		nameLen := int(binary.BigEndian.Uint16(wire[pos:]))
		pos += 2
		if nameLen > len(wire)-pos {
			return 0, false
		}
		pos += nameLen
		if len(wire)-pos < 2 {
			return 0, false
		}
		valueLen := int(binary.BigEndian.Uint16(wire[pos:]))
		pos += 2
		if valueLen > len(wire)-pos {
			return 0, false
		}
		if tag == byte(ipp.TagBegCollection) {
			if valueLen != 0 {
				return 0, false
			}
			var ok bool
			pos, ok = readIPPCollectionWire(wire, pos, &collections, 0)
			if !ok {
				return 0, false
			}
		} else {
			pos += valueLen
		}
	}
	return collections, pos == len(wire)
}

func readIPPCollectionWire(wire []byte, pos int, count *int, depth int) (int, bool) {
	if depth > 16 {
		return pos, false
	}
	for pos < len(wire) {
		tag := wire[pos]
		pos++
		if len(wire)-pos < 4 {
			return pos, false
		}
		nameLen := int(binary.BigEndian.Uint16(wire[pos:]))
		pos += 2
		if nameLen > len(wire)-pos {
			return pos, false
		}
		pos += nameLen
		valueLen := int(binary.BigEndian.Uint16(wire[pos:]))
		pos += 2
		if valueLen > len(wire)-pos {
			return pos, false
		}
		pos += valueLen
		if tag == byte(ipp.TagEndCollection) {
			return pos, nameLen == 0 && valueLen == 0
		}
		if tag != byte(ipp.TagMemberAttrName) || nameLen != 0 || valueLen == 0 || pos >= len(wire) {
			return pos, false
		}
		if len(wire)-pos < 3 {
			return pos, false
		}
		valueTag := wire[pos]
		pos++
		memberNameLen := int(binary.BigEndian.Uint16(wire[pos:]))
		pos += 2
		if memberNameLen != 0 || len(wire)-pos < 2 {
			return pos, false
		}
		memberValueLen := int(binary.BigEndian.Uint16(wire[pos:]))
		pos += 2
		if memberValueLen > len(wire)-pos {
			return pos, false
		}
		pos += memberValueLen
		*count++
		if valueTag == byte(ipp.TagBegCollection) {
			if memberValueLen != 0 {
				return pos, false
			}
			var ok bool
			pos, ok = readIPPCollectionWire(wire, pos, count, depth+1)
			if !ok {
				return pos, false
			}
		}
	}
	return pos, false
}

func TestIPPGetPrinterAttributesCollectionsIndependentRFCReader(t *testing.T) {
	env := newTestEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	_, wire := ippPostWire(t, env, token, ippEncodeRequest(t, ippGetPrinterRequest(1)))
	count, ok := readIPPResponseCollections(wire)
	if !ok || count < 10 {
		t.Fatalf("independent RFC 8010 reader found %d collection members, valid=%v", count, ok)
	}
}

// TestIPPToolEndpoint is an opt-in bounded CI fixture for the CUPS ipptool
// conformance files. It is not run by the normal Go test suite.
func TestIPPToolEndpoint(t *testing.T) {
	path := os.Getenv("OPR_IPPTOOL_URL_FILE")
	if path == "" {
		t.Skip("ipptool fixture is opt-in")
	}
	env := newTestEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	if err := os.WriteFile(path, []byte(env.baseURL+"/print/"+token), 0o600); err != nil {
		t.Fatal("write ipptool endpoint")
	}
	select {}
}

func ippExpectDocStatus(t *testing.T, env *testEnv, token string, req *ipp.Request, doc []byte, want ipp.StatusCode) []byte {
	t.Helper()
	httpResp, body, resp := ippDoDoc(t, env, token, req, doc)
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("IPP request HTTP status = %d, want 200", httpResp.StatusCode)
	}
	if ct := httpResp.Header.Get("Content-Type"); ct != "application/ipp" {
		t.Errorf("Content-Type = %q, want application/ipp", ct)
	}
	if cc := httpResp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	ippExpectStatus(t, resp, want)
	if token != "" && bytes.Contains(body, []byte(token)) {
		t.Errorf("IPP response body echoes the address token")
	}
	return body
}

func TestIPPPrintJobPDFAndOptions(t *testing.T) {
	env, clock := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	monoToken := env.ippNewAddress("member-001", "harbour-copy")
	printerURI := "https://prints.harbour-house.example/print/" + token
	pdf := makeTestPDF(2)

	// Rate-limit bookkeeping for this test: tick the clock whenever a batch of
	// eight job requests has been sent, so the one-minute window never fills
	// up unless a test asks for it.
	sent := 0
	rateSafe := func() {
		if sent >= 8 {
			clock.Tick(2 * time.Minute)
			sent = 0
		}
		sent++
	}

	// Default format is application/pdf, and with no job template attributes
	// the printer defaults apply: A4, 1 copy, monochrome, one-sided.
	rateSafe()
	httpResp, body, resp := ippDoDoc(t, env, token, ippPrintJobRequest(1, ""), pdf)
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("Print-Job HTTP status = %d, want 200", httpResp.StatusCode)
	}
	if ct := httpResp.Header.Get("Content-Type"); ct != "application/ipp" {
		t.Errorf("Print-Job Content-Type = %q, want application/ipp", ct)
	}
	if cc := httpResp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Print-Job Cache-Control = %q, want no-store", cc)
	}
	if nosniff := httpResp.Header.Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Errorf("Print-Job X-Content-Type-Options = %q, want nosniff", nosniff)
	}
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if resp.Version != (ipp.Version{Major: 1, Minor: 1}) || resp.RequestID != 1 {
		t.Errorf("response version %d.%d id %d, want 1.1 id 1", resp.Version.Major, resp.Version.Minor, resp.RequestID)
	}
	// The address token appears only inside job-uri (the printer URI plus the
	// job id), never anywhere else in the response.
	if rest := bytes.ReplaceAll(body, []byte(printerURI), nil); bytes.Contains(rest, []byte(token)) {
		t.Error("Print-Job response echoes the address token outside job-uri")
	}
	jobID := ippResponseJobID(t, resp)
	if jobID != 1 {
		t.Errorf("first job-id = %d, want 1", jobID)
	}
	if uri := ippResponseJobURI(t, resp); uri != printerURI+"/1" {
		t.Errorf("first job-uri = %q, want %q", uri, printerURI+"/1")
	}
	jg := ippJobGroup(t, resp)
	if st, ok := jg.Enum("job-state"); !ok || st != 3 {
		t.Errorf("Print-Job job-state = (%d, %v), want 3 (pending)", st, ok)
	}
	if reasons, ok := jg.Keyword("job-state-reasons"); !ok || reasons != "none" {
		t.Errorf("Print-Job job-state-reasons = (%q, %v), want none", reasons, ok)
	}

	j := env.ippJobByID(1)
	wantOpts := protocol.Options{Paper: protocol.PaperA4, Copies: 1, Color: false}
	if j.Options != wantOpts {
		t.Errorf("stored options = %+v, want %+v", j.Options, wantOpts)
	}
	if j.Person != "member-001" || j.Printer != "harbour-front" {
		t.Errorf("stored job owner/printer = %q/%q, want member-001/harbour-front", j.Person, j.Printer)
	}
	if j.Pages != 2 || j.TotalPages != 2 {
		t.Errorf("stored pages = %d total %d, want 2/2", j.Pages, j.TotalPages)
	}
	if j.State != protocol.StateQueued {
		t.Errorf("stored state = %q, want queued", j.State)
	}
	if j.Detail != "" {
		t.Errorf("stored detail = %q, want empty", j.Detail)
	}
	if j.Size != int64(len(pdf)) || j.SHA256 != ippSHA256Hex(pdf) {
		t.Errorf("stored size/sha = %d/%s, want %d/%s", j.Size, j.SHA256, len(pdf), ippSHA256Hex(pdf))
	}
	files := env.jobFiles()
	if len(files) != 1 {
		t.Fatalf("stored job files = %v, want 1", files)
	}
	blob, err := os.ReadFile(filepath.Join(env.dir, "files", j.FileID+".pdf"))
	if err != nil {
		t.Fatalf("read stored blob error = %v", err)
	}
	if !bytes.Equal(blob, pdf) {
		t.Error("stored blob does not match the sent PDF")
	}
	env.ippAssertNoTempFiles()

	// job-name and document-name are ignored: never stored, echoed or logged.
	const (
		markerName = "Harbour-House-private-file-name.pdf"
		markerDoc  = "Harbour-House-private-document-marker"
	)
	rateSafe()
	_, body, resp = ippDoDoc(t, env, token, ippPrintJobRequest(2, "application/pdf",
		ippReqName("job-name", markerName),
		ippReqName("document-name", markerName),
	), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if bytes.Contains(body, []byte(markerName)) {
		t.Error("Print-Job response echoes the document name")
	}
	if ippResponseJobID(t, resp) != 2 {
		t.Errorf("second job-id = %d, want 2", ippResponseJobID(t, resp))
	}
	j = env.ippJobByID(2)
	if j.Options != wantOpts || j.Pages != 2 {
		t.Errorf("job with job-name stored %+v pages %d, want defaults", j.Options, j.Pages)
	}

	// Explicit job template attributes.
	rateSafe()
	_, _, resp = ippDoDoc(t, env, token, ippPrintJobRequest(3, "application/pdf",
		ippReqInteger("copies", 3),
		ippReqKeyword("sides", "two-sided-short-edge"),
		ippReqKeyword("print-color-mode", "monochrome"),
		ippReqKeyword("media", "A3"),
	), makeTestPDF(1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if got := ippResponseJobID(t, resp); got != 3 {
		t.Errorf("third job-id = %d, want 3", got)
	}
	j = env.ippJobByID(3)
	wantOpts = protocol.Options{Paper: protocol.PaperA3, Copies: 3, Color: false, Duplex: true, DuplexBinding: "short-edge"}
	if j.Options != wantOpts {
		t.Errorf("explicit options = %+v, want %+v", j.Options, wantOpts)
	}
	if j.Pages != 1 || j.TotalPages != 3 {
		t.Errorf("explicit job pages = %d total %d, want 1/3", j.Pages, j.TotalPages)
	}

	// media-col with a media-size-name keyword. print-color-mode auto is not
	// advertised and is treated as monochrome.
	rateSafe()
	colName := ippCollectionBody(
		ippCollectionMember(ipp.TagKeyword, "media-size-name", []byte("iso_a3_297x420mm")),
	)
	_, _, resp = ippDoDoc(t, env, token, ippPrintJobRequest(4, "application/pdf",
		ippReqKeyword("print-color-mode", "auto"),
		ipp.Attribute{Tag: ipp.TagBegCollection, Name: "media-col", Values: [][]byte{colName}},
	), makeTestPDF(1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	j = env.ippJobByID(ippResponseJobID(t, resp))
	wantOpts = protocol.Options{Paper: protocol.PaperA3, Copies: 1, Color: false}
	if j.Options != wantOpts {
		t.Errorf("media-col name options = %+v, want %+v", j.Options, wantOpts)
	}

	// media-col with explicit A4 dimensions.
	rateSafe()
	colDims := ippMediaSizeBody(protocol.PaperA4)
	_, _, resp = ippDoDoc(t, env, token, ippPrintJobRequest(5, "application/pdf",
		ipp.Attribute{Tag: ipp.TagBegCollection, Name: "media-col", Values: [][]byte{
			ippCollectionBody(ippCollectionMemberCollection("media-size", colDims)),
		}},
	), makeTestPDF(1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	j = env.ippJobByID(ippResponseJobID(t, resp))
	wantOpts = protocol.Options{Paper: protocol.PaperA4, Copies: 1, Color: false}
	if j.Options != wantOpts {
		t.Errorf("media-col dimensions options = %+v, want %+v", j.Options, wantOpts)
	}

	// Both standard paper names and short paper names are accepted. Client
	// media-col sources, types and margins are tolerated; a size-less
	// collection resolves to the printer's default paper.
	rateSafe()
	_, _, resp = ippDoDoc(t, env, token, ippPrintJobRequest(39, "application/pdf",
		ippReqKeyword("media", "iso_a3_297x420mm")), makeTestPDF(1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if got := env.ippJobByID(ippResponseJobID(t, resp)).Options.Paper; got != protocol.PaperA3 {
		t.Errorf("standard media keyword mapped to %q, want A3", got)
	}
	rateSafe()
	colDefault := ippCollectionBody(
		ippCollectionMember(ipp.TagKeyword, "media-source", []byte("main")),
		ippCollectionMember(ipp.TagKeyword, "media-type", []byte("stationery")),
		ippCollectionMember(ipp.TagInteger, "media-left-margin", ippIntValue(0)),
	)
	_, _, resp = ippDoDoc(t, env, token, ippPrintJobRequest(40, "application/pdf",
		ipp.Attribute{Tag: ipp.TagBegCollection, Name: "media-col", Values: [][]byte{colDefault}}), makeTestPDF(1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if got := env.ippJobByID(ippResponseJobID(t, resp)).Options.Paper; got != protocol.PaperA4 {
		t.Errorf("media-col without size mapped to %q, want default A4", got)
	}
	rateSafe()
	badPaperCol := ippCollectionBody(ippCollectionMember(ipp.TagKeyword, "media-size-name", []byte("na_letter_8.5x11in")))
	ippExpectDocStatus(t, env, token, ippPrintJobRequest(41, "application/pdf",
		ipp.Attribute{Tag: ipp.TagBegCollection, Name: "media-col", Values: [][]byte{badPaperCol}}), makeTestPDF(1), ipp.StatusClientErrorAttributesOrValuesNotSupported)

	// Explicit one-sided and colour on a duplex colour printer.
	rateSafe()
	_, _, resp = ippDoDoc(t, env, token, ippPrintJobRequest(6, "application/pdf",
		ippReqKeyword("sides", "one-sided"),
		ippReqKeyword("print-color-mode", "color"),
	), makeTestPDF(1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	j = env.ippJobByID(ippResponseJobID(t, resp))
	wantOpts = protocol.Options{Paper: protocol.PaperA4, Copies: 1, Color: true}
	if j.Options != wantOpts {
		t.Errorf("one-sided colour options = %+v, want %+v", j.Options, wantOpts)
	}

	// A document carrying a marker in its bytes must never appear in logs.
	rateSafe()
	markerPDF := append(makeTestPDF(1), []byte("\n%"+markerDoc+"\n")...)
	_, _, resp = ippDoDoc(t, env, token, ippPrintJobRequest(7, "application/pdf"), markerPDF)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	// The marker PDF parses with the same page count as the plain one.
	if j := env.ippJobByID(ippResponseJobID(t, resp)); j.Pages != 1 {
		t.Errorf("marker PDF pages = %d, want 1", j.Pages)
	}

	// print-color-mode auto is not advertised, is accepted, and is treated
	// as monochrome, also on the monochrome printer.
	rateSafe()
	_, _, resp = ippDoDoc(t, env, monoToken, ippPrintJobRequest(8, "application/pdf",
		ippReqKeyword("print-color-mode", "auto"),
	), makeTestPDF(1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if j := env.ippJobByID(ippResponseJobID(t, resp)); j.Options.Color {
		t.Errorf("auto print-color-mode stored options = %+v, want monochrome", j.Options)
	}

	// print-color-mode color on the monochrome printer is accepted and
	// printed in monochrome.
	rateSafe()
	_, _, resp = ippDoDoc(t, env, monoToken, ippPrintJobRequest(32, "application/pdf",
		ippReqKeyword("print-color-mode", "color"),
	), makeTestPDF(1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if j := env.ippJobByID(ippResponseJobID(t, resp)); j.Options.Color {
		t.Errorf("mono color print-color-mode stored options = %+v, want monochrome", j.Options)
	}

	before := env.ippSnapshot()

	// Refusals: every one returns the documented IPP status and stores
	// nothing. Refused documents are never queued, saved or left in a temp
	// file.
	rateSafe()
	ippExpectDocStatus(t, env, token, ippPrintJobRequest(20, "image/urf"), pdf, ipp.StatusClientErrorDocumentFormatNotSupported)
	rateSafe()
	ippExpectDocStatus(t, env, token, ippPrintJobRequest(21, "text/plain"), pdf, ipp.StatusClientErrorDocumentFormatNotSupported)
	rateSafe()
	ippExpectDocStatus(t, env, token, ippPrintJobRequest(22, "application/pdf", ippReqInteger("copies", 0)), pdf, ipp.StatusClientErrorAttributesOrValuesNotSupported)
	rateSafe()
	ippExpectDocStatus(t, env, token, ippPrintJobRequest(23, "application/pdf", ippReqInteger("copies", 1000)), pdf, ipp.StatusClientErrorAttributesOrValuesNotSupported)
	rateSafe()
	ippExpectDocStatus(t, env, token, ippPrintJobRequest(24, "application/pdf", ippReqKeyword("copies", "two")), pdf, ipp.StatusClientErrorBadRequest)
	rateSafe()
	ippExpectDocStatus(t, env, token, ippPrintJobRequest(26, "application/pdf", ippReqInteger("sides", 1)), pdf, ipp.StatusClientErrorBadRequest)
	rateSafe()
	ippExpectDocStatus(t, env, token, ippPrintJobRequest(27, "application/pdf", ippReqKeyword("print-color-mode", "bi-level")), pdf, ipp.StatusClientErrorAttributesOrValuesNotSupported)
	rateSafe()
	ippExpectDocStatus(t, env, token, ippPrintJobRequest(28, "application/pdf", ippReqInteger("print-color-mode", 1)), pdf, ipp.StatusClientErrorBadRequest)
	rateSafe()
	ippExpectDocStatus(t, env, token, ippPrintJobRequest(29, "application/pdf", ippReqKeyword("media", "Letter")), pdf, ipp.StatusClientErrorAttributesOrValuesNotSupported)
	rateSafe()
	ippExpectDocStatus(t, env, token, ippPrintJobRequest(30, "application/pdf", ippReqKeyword("media", "A5")), makeTestPDF(1), ipp.StatusClientErrorAttributesOrValuesNotSupported)
	// A3 is not available on the monochrome A4 printer.
	rateSafe()
	ippExpectDocStatus(t, env, monoToken, ippPrintJobRequest(31, "application/pdf", ippReqKeyword("media", "A3")), makeTestPDF(1), ipp.StatusClientErrorAttributesOrValuesNotSupported)
	rateSafe()
	ippExpectDocStatus(t, env, token, ippPrintJobRequest(33, "application/pdf", ippReqKeyword("media-col", "A4")), pdf, ipp.StatusClientErrorBadRequest)
	rateSafe()
	badCol := ippCollectionBody(ippCollectionMemberCollection("media-size", ippCollectionBody(
		ippCollectionMember(ipp.TagInteger, "x-dimension", ippIntValue(100)),
		ippCollectionMember(ipp.TagInteger, "y-dimension", ippIntValue(200)),
	)))
	ippExpectDocStatus(t, env, token, ippPrintJobRequest(34, "application/pdf",
		ipp.Attribute{Tag: ipp.TagBegCollection, Name: "media-col", Values: [][]byte{badCol}}), pdf, ipp.StatusClientErrorAttributesOrValuesNotSupported)
	rateSafe()
	ippExpectDocStatus(t, env, token, ippPrintJobRequest(35, "application/pdf"), []byte("not a pdf at all"), ipp.StatusClientErrorDocumentFormatError)
	rateSafe()
	ippExpectDocStatus(t, env, token, ippPrintJobRequest(36, "image/pwg-raster"), []byte("not a raster at all"), ipp.StatusClientErrorDocumentFormatError)
	rateSafe()
	ippExpectDocStatus(t, env, token, ippPrintJobRequest(37, "application/pdf"), nil, ipp.StatusClientErrorDocumentFormatError)

	// The document size limit is enforced while streaming, and the temp file
	// is removed when the limit is crossed.
	rateSafe()
	oldMax := env.svc.maxPDFSize
	env.svc.maxPDFSize = 64
	rateSafe()
	ippExpectDocStatus(t, env, token, ippPrintJobRequest(38, "application/pdf"), makeTestPDF(1), ipp.StatusClientErrorRequestEntityTooLarge)
	env.svc.maxPDFSize = oldMax

	// The converted PDF from a PWG Raster job is held to the same limit.
	oldMax = env.svc.maxPDFSize
	env.svc.maxPDFSize = 16
	if _, _, st := env.svc.prepareIPPDocument("image/pwg-raster", ippRasterStream(ippRasterTinySRGBPage(1))); st != ipp.StatusClientErrorRequestEntityTooLarge {
		t.Errorf("converted raster over the PDF limit status = 0x%04X, want 0x%04X", uint16(st), uint16(ipp.StatusClientErrorRequestEntityTooLarge))
	}
	env.svc.maxPDFSize = oldMax

	if after := env.ippSnapshot(); after.jobs != before.jobs || after.files != before.files || after.pending != before.pending || after.nextID != before.nextID {
		t.Errorf("refused Print-Job requests changed job state: before %+v, after %+v", before, after)
	}

	logs := env.logs.String()
	for _, secret := range []string{token, markerName, markerDoc, "member-001"} {
		if strings.Contains(logs, secret) {
			t.Errorf("service logs contain private value %q", secret)
		}
	}
}

func TestIPPRasterTypesPerAddressKind(t *testing.T) {
	env := newIPPEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()
	_, colorToken := env.ippCreateAddress(adminCookie, adminCSRF, "member-001", "harbour-front", "color")
	_, monoToken := env.ippCreateAddress(adminCookie, adminCSRF, "member-001", "harbour-front", "monochrome")

	_, _, colorResp := ippDo(t, env, colorToken, ippGetPrinterRequest(1))
	ippExpectStatus(t, colorResp, ipp.StatusSuccessfulOK)
	colorTypes := ippStringsAttr(t, ippPrinterGroup(t, colorResp), "pwg-raster-document-type-supported")
	if got := strings.Join(colorTypes, ","); got != "sgray_8,srgb_8,cmyk_8" {
		t.Errorf("color pwg-raster-document-type-supported = %v, want sgray_8, srgb_8, cmyk_8", colorTypes)
	}

	_, _, monoResp := ippDo(t, env, monoToken, ippGetPrinterRequest(2))
	ippExpectStatus(t, monoResp, ipp.StatusSuccessfulOK)
	monoTypes := ippStringsAttr(t, ippPrinterGroup(t, monoResp), "pwg-raster-document-type-supported")
	if len(monoTypes) != 1 || monoTypes[0] != "sgray_8" {
		t.Errorf("monochrome pwg-raster-document-type-supported = %v, want only sgray_8", monoTypes)
	}
}

func TestIPPPrintColorModeOnMonoAndColorPrinters(t *testing.T) {
	env := newIPPEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()
	_, colorToken := env.ippCreateAddress(adminCookie, adminCSRF, "member-001", "harbour-front", "color")
	_, monoToken := env.ippCreateAddress(adminCookie, adminCSRF, "member-001", "harbour-copy", "monochrome")

	_, _, colorResp := ippDoDoc(t, env, colorToken, ippPrintJobRequest(1, "application/pdf",
		ippReqKeyword("print-color-mode", "color"),
	), makeTestPDF(1))
	ippExpectStatus(t, colorResp, ipp.StatusSuccessfulOK)
	if j := env.ippJobByID(ippResponseJobID(t, colorResp)); !j.Options.Color {
		t.Errorf("color printer print-color-mode=color stored options = %+v, want color", j.Options)
	}

	_, _, monoResp := ippDoDoc(t, env, monoToken, ippPrintJobRequest(2, "application/pdf",
		ippReqKeyword("print-color-mode", "color"),
	), makeTestPDF(1))
	ippExpectStatus(t, monoResp, ipp.StatusSuccessfulOK)
	if j := env.ippJobByID(ippResponseJobID(t, monoResp)); j.Options.Color {
		t.Errorf("monochrome printer print-color-mode=color stored options = %+v, want monochrome", j.Options)
	}
	env.ippAssertNoTempFiles()
}

func TestIPPPrintJobPWGRaster(t *testing.T) {
	env, clock := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	monoToken := env.ippNewAddress("member-001", "harbour-copy")

	// One sRGB page.
	_, _, resp := ippDoDoc(t, env, token, ippPrintJobRequest(1, "image/pwg-raster"), ippRasterStream(ippRasterTinySRGBPage(1)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	jobID := ippResponseJobID(t, resp)
	j := env.ippJobByID(jobID)
	if j.Pages != 1 || j.TotalPages != 1 {
		t.Errorf("sRGB raster pages = %d total %d, want 1/1", j.Pages, j.TotalPages)
	}
	if j.Options != (protocol.Options{Paper: protocol.PaperA4, Copies: 1, Color: false}) {
		t.Errorf("sRGB raster options = %+v, want A4 1 monochrome", j.Options)
	}
	blob, err := os.ReadFile(filepath.Join(env.dir, "files", j.FileID+".pdf"))
	if err != nil {
		t.Fatalf("read converted blob error = %v", err)
	}
	if !bytes.HasPrefix(blob, []byte("%PDF-")) {
		t.Error("stored raster job blob is not a PDF")
	}
	if n, err := protocol.CountPages(blob); err != nil || n != 1 {
		t.Errorf("converted PDF pages = (%d, %v), want 1", n, err)
	}
	if j.Size != int64(len(blob)) || j.SHA256 != ippSHA256Hex(blob) {
		t.Errorf("stored raster size/sha do not match the converted PDF")
	}
	env.ippAssertNoTempFiles()

	// Two pages with two-sided printing: total pages counts copies too. The
	// second page is the back side, converted into the same PDF.
	clock.Tick(2 * time.Minute)
	twoPages := ippRasterStream(ippRasterTinySRGBPage(2), ippRasterTinySRGBPage(2))
	_, _, resp = ippDoDoc(t, env, token, ippPrintJobRequest(2, "image/pwg-raster",
		ippReqInteger("copies", 2),
		ippReqKeyword("sides", "two-sided-long-edge"),
	), twoPages)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	j = env.ippJobByID(ippResponseJobID(t, resp))
	if j.Pages != 2 || j.TotalPages != 4 {
		t.Errorf("two-page raster pages = %d total %d, want 2/4", j.Pages, j.TotalPages)
	}
	if !j.Options.Duplex || j.Options.Copies != 2 {
		t.Errorf("two-page raster options = %+v, want duplex and 2 copies", j.Options)
	}
	twoBlob, err := os.ReadFile(filepath.Join(env.dir, "files", j.FileID+".pdf"))
	if err != nil {
		t.Fatalf("read converted two-sided blob error = %v", err)
	}
	if n, err := protocol.CountPages(twoBlob); err != nil || n != 2 {
		t.Errorf("converted two-sided PDF pages = (%d, %v), want 2", n, err)
	}
	env.ippAssertNoTempFiles()

	// sGray on the monochrome printer.
	clock.Tick(2 * time.Minute)
	_, _, resp = ippDoDoc(t, env, monoToken, ippPrintJobRequest(3, "image/pwg-raster",
		ippReqKeyword("print-color-mode", "monochrome"),
	), ippRasterStream(ippRasterTinySgrayPage(1)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	j = env.ippJobByID(ippResponseJobID(t, resp))
	if j.Pages != 1 {
		t.Errorf("sGray raster pages = %d, want 1", j.Pages)
	}
	if j.Options.Color {
		t.Errorf("sGray raster options = %+v, want monochrome", j.Options)
	}
	if j.Printer != "harbour-copy" {
		t.Errorf("sGray raster printer = %q, want harbour-copy", j.Printer)
	}

	// A broken raster is a document format error and stores nothing.
	before := env.ippSnapshot()
	clock.Tick(2 * time.Minute)
	ippExpectDocStatus(t, env, token, ippPrintJobRequest(4, "image/pwg-raster"), []byte("RaS2garbage"), ipp.StatusClientErrorDocumentFormatError)
	if after := env.ippSnapshot(); after.jobs != before.jobs || after.files != before.files || after.pending != before.pending || after.nextID != before.nextID {
		t.Errorf("broken raster Print-Job changed job state: before %+v, after %+v", before, after)
	}

	// A raster with a page count above the shared limit is refused.
	before = env.ippSnapshot()
	clock.Tick(2 * time.Minute)
	over := ippRasterStream(ippRasterTinySRGBPage(uint32(protocol.MaxPages + 1)))
	ippExpectDocStatus(t, env, token, ippPrintJobRequest(5, "image/pwg-raster"), over, ipp.StatusClientErrorDocumentFormatError)
	env.ippAssertSnapshotUnchanged(before, "over-limit raster Print-Job")
	env.ippAssertNoTempFiles()
}

func TestIPPValidateJob(t *testing.T) {
	env, clock := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	before := env.ippSnapshot()

	_, _, resp := ippDo(t, env, token, ippValidateJobRequest(1, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if len(resp.Groups) != 1 || resp.Groups[0].Tag != ipp.DelimiterOperation {
		t.Errorf("Validate-Job groups = %d, want only the operation group", len(resp.Groups))
	}
	_, _, resp = ippDo(t, env, token, ippValidateJobRequest(2, "image/pwg-raster",
		ippReqInteger("copies", 2),
		ippReqKeyword("sides", "two-sided-long-edge"),
		ippReqKeyword("media", "A3"),
		ippReqKeyword("print-color-mode", "monochrome"),
	))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	// Default document format and default job attributes are valid too.
	_, _, resp = ippDo(t, env, token, ippValidateJobRequest(3, ""))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)

	_, _, resp = ippDo(t, env, token, ippValidateJobRequest(4, "image/urf"))
	ippExpectStatus(t, resp, ipp.StatusClientErrorDocumentFormatNotSupported)
	_, _, resp = ippDo(t, env, token, ippValidateJobRequest(5, "application/pdf", ippReqInteger("copies", 0)))
	ippExpectStatus(t, resp, ipp.StatusClientErrorAttributesOrValuesNotSupported)
	_, _, resp = ippDo(t, env, token, ippValidateJobRequest(6, "application/pdf", ippReqKeyword("copies", "one")))
	ippExpectStatus(t, resp, ipp.StatusClientErrorBadRequest)
	_, _, resp = ippDo(t, env, token, ippValidateJobRequest(7, "application/pdf", ippReqKeyword("media", "Letter")))
	ippExpectStatus(t, resp, ipp.StatusClientErrorAttributesOrValuesNotSupported)
	_, _, resp = ippDo(t, env, token, ippValidateJobRequest(8, "application/pdf", ippReqKeyword("sides", "two-sided-short-edge")))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)

	// Validate-Job never creates a job, a file, a pending job or a replay.
	env.ippAssertSnapshotUnchanged(before, "Validate-Job")
	env.ippAssertNoStoredJob("Validate-Job")

	// Validate-Job is not rate limited.
	for i := 0; i < 70; i++ {
		_, _, resp = ippDo(t, env, token, ippValidateJobRequest(int32(10+i), "application/pdf"))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	}
	clock.Tick(2 * time.Minute)
	_, _, resp = ippDo(t, env, token, ippValidateJobRequest(13, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
}

func TestIPPCreateJobSendDocument(t *testing.T) {
	env, clock := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	otherToken := env.ippNewAddress("member-002", "harbour-front")
	printerURI := "https://prints.harbour-house.example/print/" + token
	pdf := makeTestPDF(2)

	sent := 0
	rateSafe := func() {
		if sent >= 8 {
			clock.Tick(2 * time.Minute)
			sent = 0
		}
		sent++
	}

	// Create-Job reserves a job id and options but queues nothing.
	rateSafe()
	_, _, resp := ippDo(t, env, token, ippCreateJobRequest(1, "application/pdf",
		ippReqInteger("copies", 2),
		ippReqKeyword("sides", "two-sided-long-edge"),
	))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 1 {
		t.Errorf("Create-Job job-id = %d, want 1", id)
	}
	if uri := ippResponseJobURI(t, resp); uri != printerURI+"/1" {
		t.Errorf("Create-Job job-uri = %q, want %q", uri, printerURI+"/1")
	}
	if st, ok := ippJobGroup(t, resp).Enum("job-state"); !ok || st != 3 {
		t.Errorf("Create-Job job-state = (%d, %v), want 3 (pending)", st, ok)
	}
	env.ippAssertNoStoredJob("Create-Job")
	snap := env.ippSnapshot()
	if snap.pending != 1 || snap.nextID != 2 || snap.replays != 0 {
		t.Errorf("after Create-Job snapshot = %+v, want 1 pending, next id 2, no replay", snap)
	}

	// Send-Document completes the job with the Create-Job options and format.
	rateSafe()
	_, _, resp = ippDoDoc(t, env, token, ippSendDocumentRequest(2, 1, true, ""), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 1 {
		t.Errorf("Send-Document job-id = %d, want 1", id)
	}
	if uri := ippResponseJobURI(t, resp); uri != printerURI+"/1" {
		t.Errorf("Send-Document job-uri = %q, want %q", uri, printerURI+"/1")
	}
	jobs := env.ippJobs()
	if len(jobs) != 1 {
		t.Fatalf("stored jobs after Send-Document = %d, want 1", len(jobs))
	}
	j := env.ippJobByID(1)
	wantOpts := protocol.Options{Paper: protocol.PaperA4, Copies: 2, Color: false, Duplex: true}
	if j.Options != wantOpts {
		t.Errorf("Send-Document options = %+v, want %+v", j.Options, wantOpts)
	}
	if j.Pages != 2 || j.TotalPages != 4 {
		t.Errorf("Send-Document pages = %d total %d, want 2/4", j.Pages, j.TotalPages)
	}
	if j.State != protocol.StateQueued {
		t.Errorf("Send-Document job state = %q, want queued", j.State)
	}
	if len(env.jobFiles()) != 1 {
		t.Errorf("stored files after Send-Document = %v, want 1", env.jobFiles())
	}
	snap = env.ippSnapshot()
	if snap.pending != 0 || snap.replays != 1 {
		t.Errorf("after Send-Document snapshot = %+v, want 0 pending, 1 completed-send record", snap)
	}

	// Retrying the same Send-Document request-id and document returns the
	// same job and adds nothing.
	rateSafe()
	before := env.ippSnapshot()
	_, _, resp = ippDoDoc(t, env, token, ippSendDocumentRequest(2, 1, true, ""), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 1 {
		t.Errorf("Send-Document retry job-id = %d, want 1", id)
	}
	env.ippAssertSnapshotUnchanged(before, "Send-Document retry")

	// Request-id is ignored for a completed job; different content is not possible.
	rateSafe()
	ippExpectDocStatus(t, env, token, ippSendDocumentRequest(99, 1, true, ""), makeTestPDF(1), ipp.StatusClientErrorNotPossible)
	env.ippAssertSnapshotUnchanged(before, "conflicting Send-Document retry")
	_, _, resp = ippDoDoc(t, env, token, ippSendDocumentRequest(100, 1, true, "", ippReqInteger("copies", 3)), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	env.ippAssertSnapshotUnchanged(before, "Send-Document retry with changed options")

	// Send-Document completes by job-id regardless of request-id.
	rateSafe()
	_, _, resp = ippDo(t, env, token, ippCreateJobRequest(4, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 2 {
		t.Fatalf("second Create-Job job-id = %d, want 2", id)
	}
	rateSafe()
	_, _, resp = ippDoDoc(t, env, token, ippSendDocumentRequest(2, 2, true, ""), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if after := env.ippSnapshot(); after.pending != 0 || after.jobs != 2 || after.files != 2 {
		t.Fatalf("Send-Document completion state = %+v, want 0 pending and 2 jobs/files", after)
	}
	rateSafe()
	_, _, resp = ippDoDoc(t, env, token, ippSendDocumentRequest(5, 2, true, ""), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 2 {
		t.Errorf("second pending Send-Document job-id = %d, want 2", id)
	}

	// A completed job recognizes a retry regardless of request-id.
	rateSafe()
	_, _, resp = ippDoDoc(t, env, token, ippSendDocumentRequest(3, 1, true, ""), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)

	// Repeating Create-Job with the same request-id creates a new reservation.
	rateSafe()
	before = env.ippSnapshot()
	_, _, resp = ippDo(t, env, token, ippCreateJobRequest(1, "application/pdf",
		ippReqInteger("copies", 2),
		ippReqKeyword("sides", "two-sided-long-edge"),
	))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 3 {
		t.Errorf("Create-Job retry job-id = %d, want 3", id)
	}
	if after := env.ippSnapshot(); after.pending != before.pending+1 {
		t.Errorf("Create-Job retry snapshot = %+v, want one more pending job", after)
	}
	// Same request-id with different options creates another reservation.
	clock.Tick(2 * time.Minute)
	sent = 0
	_, _, resp = ippDo(t, env, token, ippCreateJobRequest(1, "application/pdf", ippReqInteger("copies", 5)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 4 {
		t.Errorf("Create-Job with changed options job-id = %d, want 4", id)
	}
	_, _, resp = ippDo(t, env, token, ippCancelJobRequest(30, 4))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	_, _, resp = ippDo(t, env, token, ippCancelJobRequest(31, 3))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)

	// Missing or false last-document is refused and drops the pending job.
	rateSafe()
	_, _, resp = ippDo(t, env, token, ippCreateJobRequest(10, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 5 {
		t.Errorf("Create-Job 10 job-id = %d, want 5", id)
	}
	rateSafe()
	missingLast := ippRequest(ipp.OpSendDocument, 11, ippGroup(ipp.DelimiterOperation,
		ippOpAttrs(ippReqInteger("job-id", 5))...))
	ippExpectDocStatus(t, env, token, missingLast, pdf, ipp.StatusClientErrorAttributesOrValuesNotSupported)
	if snap := env.ippSnapshot(); snap.pending != 0 || snap.jobs != 2 {
		t.Errorf("after missing last-document snapshot = %+v, want 0 pending and 2 jobs", snap)
	}
	rateSafe()
	ippExpectDocStatus(t, env, token, ippSendDocumentRequest(12, 5, true, ""), pdf, ipp.StatusClientErrorNotFound)

	rateSafe()
	_, _, resp = ippDo(t, env, token, ippCreateJobRequest(13, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 6 {
		t.Errorf("Create-Job 13 job-id = %d, want 6", id)
	}
	rateSafe()
	ippExpectDocStatus(t, env, token, ippSendDocumentRequest(14, 6, false, ""), pdf, ipp.StatusClientErrorAttributesOrValuesNotSupported)
	if snap := env.ippSnapshot(); snap.pending != 0 {
		t.Errorf("after last-document=false pending = %d, want 0", snap.pending)
	}

	// last-document with the wrong syntax is a bad request and drops pending.
	rateSafe()
	_, _, resp = ippDo(t, env, token, ippCreateJobRequest(15, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 7 {
		t.Errorf("Create-Job 15 job-id = %d, want 7", id)
	}
	rateSafe()
	badLast := ippRequest(ipp.OpSendDocument, 16, ippGroup(ipp.DelimiterOperation,
		ippOpAttrs(ippReqInteger("job-id", 7), ippReqKeyword("last-document", "true"))...))
	ippExpectDocStatus(t, env, token, badLast, pdf, ipp.StatusClientErrorBadRequest)
	if snap := env.ippSnapshot(); snap.pending != 0 {
		t.Errorf("after bad last-document pending = %d, want 0", snap.pending)
	}

	// A failed job attribute check drops the pending job too.
	rateSafe()
	_, _, resp = ippDo(t, env, token, ippCreateJobRequest(17, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 8 {
		t.Errorf("Create-Job 17 job-id = %d, want 8", id)
	}
	rateSafe()
	ippExpectDocStatus(t, env, token, ippSendDocumentRequest(18, 8, true, "", ippReqInteger("copies", 0)), pdf, ipp.StatusClientErrorAttributesOrValuesNotSupported)
	if snap := env.ippSnapshot(); snap.pending != 0 {
		t.Errorf("after invalid job attribute pending = %d, want 0", snap.pending)
	}

	// A document that cannot be read drops the pending job.
	rateSafe()
	_, _, resp = ippDo(t, env, token, ippCreateJobRequest(19, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 9 {
		t.Errorf("Create-Job 19 job-id = %d, want 9", id)
	}
	rateSafe()
	ippExpectDocStatus(t, env, token, ippSendDocumentRequest(20, 9, true, ""), []byte("broken"), ipp.StatusClientErrorDocumentFormatError)
	if snap := env.ippSnapshot(); snap.pending != 0 {
		t.Errorf("after unreadable document pending = %d, want 0", snap.pending)
	}
	env.ippAssertNoTempFiles()

	// Another address cannot finish someone else's pending job, and the
	// failed attempt leaves the pending job in place.
	rateSafe()
	_, _, resp = ippDo(t, env, token, ippCreateJobRequest(21, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 10 {
		t.Errorf("Create-Job 21 job-id = %d, want 10", id)
	}
	rateSafe()
	ippExpectDocStatus(t, env, otherToken, ippSendDocumentRequest(1, 10, true, ""), pdf, ipp.StatusClientErrorNotFound)
	if snap := env.ippSnapshot(); snap.pending != 1 || snap.jobs != 2 {
		t.Errorf("after other address Send-Document snapshot = %+v, want 1 pending and 2 jobs", snap)
	}
	rateSafe()
	_, _, resp = ippDoDoc(t, env, token, ippSendDocumentRequest(22, 10, true, ""), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 10 {
		t.Errorf("owner Send-Document job-id = %d, want 10", id)
	}
	j = env.ippJobByID(10)
	if j.Person != "member-001" || j.Printer != "harbour-front" {
		t.Errorf("Send-Document job owner = %q/%q, want member-001/harbour-front", j.Person, j.Printer)
	}
	if snap := env.ippSnapshot(); snap.pending != 0 || snap.jobs != 3 {
		t.Errorf("after owner Send-Document snapshot = %+v, want 0 pending and 3 jobs", snap)
	}
	env.ippAssertNoTempFiles()
}

func TestIPPMacTwoPrintSequenceRequestIDsRestartForEachJob(t *testing.T) {
	env, _ := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	pdf := makeTestPDF(1)

	// Each print starts request-ids over at 1. ID 4 creates the waiting job,
	// ID 6 asks for it while the document for ID 5 is still in flight. The
	// remaining IDs model the surrounding printer and queue attribute polls.
	printOnce := func(copies int32, wantID int32) {
		_, _, resp := ippDo(t, env, token, ippGetPrinterRequest(1))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		_, _, resp = ippDo(t, env, token, ippGetJobsRequest(2, ""))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		_, _, resp = ippDo(t, env, token, ippValidateJobRequest(3, "application/pdf"))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		attrs := []ipp.Attribute{ippReqInteger("copies", copies)}
		_, _, resp = ippDo(t, env, token, ippCreateJobRequest(4, "application/pdf", attrs...))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		id := ippResponseJobID(t, resp)
		if id != wantID {
			t.Fatalf("Create-Job request-id 4 returned %d, want %d", id, wantID)
		}
		_, _, resp = ippDo(t, env, token, ippGetJobRequest(6, id))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		if reasons := ippStringsAttr(t, ippJobGroup(t, resp), "job-state-reasons"); len(reasons) != 1 || reasons[0] != "job-incoming" {
			t.Fatalf("waiting Get-Job-Attributes reasons = %v, want job-incoming", reasons)
		}
		_, _, resp = ippDoDoc(t, env, token, ippSendDocumentRequest(5, id, true, ""), pdf)
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		_, _, resp = ippDo(t, env, token, ippGetJobRequest(6, id))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		if reasons := ippStringsAttr(t, ippJobGroup(t, resp), "job-state-reasons"); len(reasons) != 1 || reasons[0] != "none" {
			t.Fatalf("queued Get-Job-Attributes reasons = %v, want none", reasons)
		}
		_, _, resp = ippDo(t, env, token, ippGetJobsRequest(7, "not-completed"))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		_, _, resp = ippDo(t, env, token, ippGetPrinterRequest(8))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		_, _, resp = ippDo(t, env, token, ippGetJobsRequest(9, ""))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	}

	printOnce(1, 1)
	printOnce(1, 2)
	printOnce(2, 3)
	if got := len(env.ippJobs()); got != 3 {
		t.Fatalf("same request-id sequence queued %d jobs, want 3", got)
	}
	if env.ippJobByID(1).Options.Copies != 1 || env.ippJobByID(2).Options.Copies != 1 || env.ippJobByID(3).Options.Copies != 2 {
		t.Fatal("the two matching requests and changed-options request did not produce the expected three jobs")
	}
}

func TestIPPCreateJobPendingLimit(t *testing.T) {
	env, _ := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")

	for i := 0; i < ippMaxPendingPerAddress; i++ {
		_, _, resp := ippDo(t, env, token, ippCreateJobRequest(int32(i+1), "application/pdf"))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		if id := ippResponseJobID(t, resp); id != int32(i+1) {
			t.Errorf("Create-Job %d job-id = %d, want %d", i+1, id, i+1)
		}
	}
	if snap := env.ippSnapshot(); snap.pending != ippMaxPendingPerAddress || snap.jobs != 0 {
		t.Fatalf("after %d Create-Jobs snapshot = %+v, want %d pending and 0 jobs", ippMaxPendingPerAddress, snap, ippMaxPendingPerAddress)
	}
	// The next Create-Job is refused with server-error-busy.
	_, _, resp := ippDo(t, env, token, ippCreateJobRequest(int32(ippMaxPendingPerAddress+1), "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusServerErrorBusy)
	if snap := env.ippSnapshot(); snap.pending != ippMaxPendingPerAddress || snap.nextID != int32(ippMaxPendingPerAddress+1) {
		t.Errorf("after pending limit refusal snapshot = %+v", snap)
	}
	// Canceling a pending job frees a slot; the next Create-Job takes the
	// next job id.
	_, _, resp = ippDo(t, env, token, ippCancelJobRequest(20, 1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if snap := env.ippSnapshot(); snap.pending != ippMaxPendingPerAddress-1 {
		t.Errorf("after canceling pending job snapshot = %+v", snap)
	}
	_, _, resp = ippDo(t, env, token, ippCreateJobRequest(int32(ippMaxPendingPerAddress+2), "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != int32(ippMaxPendingPerAddress+1) {
		t.Errorf("Create-Job after cancel job-id = %d, want %d", id, ippMaxPendingPerAddress+1)
	}
	// The next job request is over the per-minute limit.
	_, _, resp = ippDo(t, env, token, ippCreateJobRequest(int32(ippMaxPendingPerAddress+3), "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusServerErrorBusy)
}

func TestIPPCreateJobPendingExpiry(t *testing.T) {
	env, clock := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	pdf := makeTestPDF(1)

	_, _, resp := ippDo(t, env, token, ippCreateJobRequest(1, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 1 {
		t.Errorf("Create-Job job-id = %d, want 1", id)
	}
	clock.Tick(ippPendingTTL + time.Minute)
	ippExpectDocStatus(t, env, token, ippSendDocumentRequest(2, 1, true, ""), pdf, ipp.StatusClientErrorNotFound)
	if snap := env.ippSnapshot(); snap.pending != 0 || snap.jobs != 0 {
		t.Errorf("after pending expiry snapshot = %+v, want 0 pending and 0 jobs", snap)
	}
	env.ippAssertNoTempFiles()

	// Expiry drops the Create-Job replay too, so a later request can reserve a
	// new pending job instead of returning an unusable old job-id.
	_, _, resp = ippDo(t, env, token, ippCreateJobRequest(1, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 2 {
		t.Errorf("Create-Job retry after expiry job-id = %d, want 2", id)
	}
	if snap := env.ippSnapshot(); snap.pending != 1 {
		t.Errorf("Create-Job retry after expiry pending state = %+v, want one new pending job", snap)
	}
}

func TestIPPPrintJobIdempotency(t *testing.T) {
	env, clock := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	pdfA := makeTestPDF(1)
	pdfB := makeTestPDF(2)

	_, _, resp := ippDoDoc(t, env, token, ippPrintJobRequest(1, "application/pdf"), pdfA)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 1 {
		t.Fatalf("first Print-Job job-id = %d, want 1", id)
	}
	afterFirst := env.ippSnapshot()
	if afterFirst.jobs != 1 || afterFirst.files != 1 || afterFirst.replays != 1 {
		t.Fatalf("after first Print-Job snapshot = %+v", afterFirst)
	}

	// Same request-id, same document, same options: same job, nothing new.
	_, _, resp = ippDoDoc(t, env, token, ippPrintJobRequest(1, "application/pdf"), pdfA)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 1 {
		t.Errorf("replayed Print-Job job-id = %d, want 1", id)
	}
	if uri := ippResponseJobURI(t, resp); uri != "https://prints.harbour-house.example/print/"+token+"/1" {
		t.Errorf("replayed Print-Job job-uri = %q", uri)
	}
	env.ippAssertSnapshotUnchanged(afterFirst, "replayed Print-Job")

	// Same request-id with changed content or options always creates a new job.
	_, _, resp = ippDoDoc(t, env, token, ippPrintJobRequest(1, "application/pdf", ippReqInteger("copies", 2)), pdfA)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 2 {
		t.Errorf("changed-options job-id = %d, want 2", id)
	}
	_, _, resp = ippDoDoc(t, env, token, ippPrintJobRequest(1, "application/pdf"), pdfB)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 3 {
		t.Errorf("changed-document job-id = %d, want 3", id)
	}

	// A new request-id is a new job even with the same document.
	_, _, resp = ippDoDoc(t, env, token, ippPrintJobRequest(2, "application/pdf"), pdfA)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 4 {
		t.Errorf("new request-id job-id = %d, want 4", id)
	}
	if snap := env.ippSnapshot(); snap.jobs != 4 || snap.replays != 2 {
		t.Errorf("after new request-id snapshot = %+v, want 4 jobs and 2 replays", snap)
	}
	clock.Tick(61 * time.Second)
	_, _, resp = ippDoDoc(t, env, token, ippPrintJobRequest(1, "application/pdf"), pdfA)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 5 {
		t.Errorf("request after replay expiry job-id = %d, want 5", id)
	}
	if snap := env.ippSnapshot(); snap.jobs != 5 {
		t.Errorf("after replay expiry snapshot = %+v, want 5 jobs", snap)
	}
	env.ippAssertNoTempFiles()

	// The replay table is bounded: the oldest entries are dropped.
	env.svc.ippMu.Lock()
	base := env.svc.now()
	for i := 0; i < ippMaxReplays+100; i++ {
		id := "replay-" + strconv.Itoa(i)
		env.svc.ippReplays[id] = &ippReplayRecord{
			Identity: id,
			Key:      "k",
			JobID:    int32(i + 1),
			Exp:      base.Add(time.Duration(i) * time.Second),
		}
	}
	env.svc.trimIPPReplaysLocked(base)
	n := len(env.svc.ippReplays)
	oldest := env.svc.ippReplays["replay-0"]
	env.svc.ippMu.Unlock()
	if n != ippMaxReplays {
		t.Errorf("replay table length = %d, want %d", n, ippMaxReplays)
	}
	if oldest != nil {
		t.Error("trimIPPReplaysLocked kept the oldest replay record")
	}
}

func TestIPPRateLimit(t *testing.T) {
	env, clock := newIPPClockEnv(t, nil)
	tokenA := env.ippNewAddress("member-001", "harbour-front")
	tokenB := env.ippNewAddress("member-002", "harbour-front")
	pdf := makeTestPDF(1)

	// Create a pending job, then use the remaining slots with Print-Job.
	_, _, resp := ippDo(t, env, tokenA, ippCreateJobRequest(1, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	for i := 1; i < ippRateLimit; i++ {
		_, _, resp = ippDoDoc(t, env, tokenA, ippPrintJobRequest(int32(i+1), "application/pdf"), pdf)
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	}
	_, _, resp = ippDo(t, env, tokenA, ippValidateJobRequest(100, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	before := env.ippSnapshot()
	ippExpectDocStatus(t, env, tokenA, ippPrintJobRequest(101, "application/pdf"), pdf, ipp.StatusServerErrorBusy)
	_, _, resp = ippDoDoc(t, env, tokenA, ippSendDocumentRequest(102, 1, true, ""), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if env.ippSnapshot().jobs != before.jobs+1 {
		t.Errorf("Send-Document after rate limit did not queue its pending job")
	}
	_, _, resp = ippDo(t, env, tokenB, ippCreateJobRequest(1, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)

	// After one minute the window resets.
	clock.Tick(ippRateWindow + time.Second)
	_, _, resp = ippDo(t, env, tokenA, ippCreateJobRequest(200, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	_, _, resp = ippDo(t, env, tokenB, ippCreateJobRequest(200, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if snap := env.ippSnapshot(); snap.jobs != 60 {
		t.Errorf("rate limit test stored %d jobs, want 60", snap.jobs)
	}
}

func TestIPPGetJobAttributes(t *testing.T) {
	env, clock := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	otherToken := env.ippNewAddress("member-002", "harbour-front")
	monoToken := env.ippNewAddress("member-001", "harbour-copy")
	printerURI := "https://prints.harbour-house.example/print/" + token
	const (
		markerDoc  = "Harbour-House-private-document-marker"
		markerName = "Harbour-House-private-file-name.pdf"
	)

	// A queued job with explicit options.
	markerPDF := append(makeTestPDF(2), []byte("\n%"+markerDoc+"\n")...)
	_, _, resp := ippDoDoc(t, env, token, ippPrintJobRequest(1, "application/pdf",
		ippReqInteger("copies", 2),
		ippReqKeyword("sides", "two-sided-long-edge"),
		ippReqKeyword("print-color-mode", "monochrome"),
		ippReqKeyword("media", "A3"),
		ippReqName("job-name", markerName),
	), markerPDF)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 1 {
		t.Fatalf("job-id = %d, want 1", id)
	}
	stored := env.ippJobByID(1)

	_, body, resp := ippDo(t, env, token, ippGetJobRequest(2, 1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if len(resp.Groups) != 2 || resp.Groups[0].Tag != ipp.DelimiterOperation || resp.Groups[1].Tag != ipp.DelimiterJob {
		t.Fatalf("Get-Job-Attributes groups = %d, want operation and job", len(resp.Groups))
	}
	g := ippJobGroup(t, resp)
	if v, ok := g.Int("job-id"); !ok || v != 1 {
		t.Errorf("job-id = (%d, %v), want 1", v, ok)
	}
	if v, ok := g.URI("job-uri"); !ok || v != printerURI+"/1" {
		t.Errorf("job-uri = (%q, %v), want %q", v, ok, printerURI+"/1")
	}
	if v, ok := g.URI("job-printer-uri"); !ok || v != printerURI {
		t.Errorf("job-printer-uri = (%q, %v), want %q", v, ok, printerURI)
	}
	if v, ok := g.Enum("job-state"); !ok || v != 3 {
		t.Errorf("queued job-state = (%d, %v), want 3", v, ok)
	}
	if v, ok := g.Keyword("job-state-reasons"); !ok || v != "none" {
		t.Errorf("job-state-reasons = (%q, %v), want none", v, ok)
	}
	if v, ok := g.Int("time-at-creation"); !ok || v != int(stored.CreatedAt.Unix()) {
		t.Errorf("time-at-creation = (%d, %v), want %d", v, ok, stored.CreatedAt.Unix())
	}
	if v, ok := g.Get("job-name").StringValue(); !ok || v != "job" {
		t.Errorf("job-name = (%q, %v), want job", v, ok)
	}
	if g.Get("time-at-processing") != nil {
		t.Error("queued job has time-at-processing")
	}
	if g.Get("job-impressions-completed") != nil {
		t.Error("queued job has job-impressions-completed")
	}
	for _, secret := range []string{markerDoc, markerName, "member-001"} {
		if bytes.Contains(body, []byte(secret)) {
			t.Errorf("Get-Job-Attributes response contains private value %q", secret)
		}
	}

	// job-uri works as the job selector, alone or matching job-id.
	_, _, resp = ippDo(t, env, token, ippRequest(ipp.OpGetJobAttributes, 3,
		ippGroup(ipp.DelimiterOperation, ippOpAttrs(ippReqURI("job-uri", printerURI+"/1"))...)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 1 {
		t.Errorf("job-uri selector job-id = %d, want 1", id)
	}
	_, _, resp = ippDo(t, env, token, ippRequest(ipp.OpGetJobAttributes, 4,
		ippGroup(ipp.DelimiterOperation, ippOpAttrs(
			ippReqInteger("job-id", 1),
			ippReqURI("job-uri", printerURI+"/1"),
		)...)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)

	// Bad job selectors.
	badSelectors := []*ipp.Request{
		ippRequest(ipp.OpGetJobAttributes, 10, ippGroup(ipp.DelimiterOperation, ippOpAttrs()...)),
		ippGetJobRequest(11, 0),
		ippGetJobRequest(12, -3),
		ippRequest(ipp.OpGetJobAttributes, 13, ippGroup(ipp.DelimiterOperation, ippOpAttrs(ippReqKeyword("job-id", "1"))...)),
		ippRequest(ipp.OpGetJobAttributes, 14, ippGroup(ipp.DelimiterOperation, ippOpAttrs(
			ippReqInteger("job-id", 1), ippReqURI("job-uri", printerURI+"/2"))...)),
		ippRequest(ipp.OpGetJobAttributes, 15, ippGroup(ipp.DelimiterOperation, ippOpAttrs(ippReqURI("job-uri", printerURI+"/0"))...)),
		ippRequest(ipp.OpGetJobAttributes, 16, ippGroup(ipp.DelimiterOperation, ippOpAttrs(ippReqURI("job-uri", printerURI+"/01"))...)),
		ippRequest(ipp.OpGetJobAttributes, 17, ippGroup(ipp.DelimiterOperation, ippOpAttrs(ippReqURI("job-uri", "https://prints.harbour-house.example/print/other/1"))...)),
		ippRequest(ipp.OpGetJobAttributes, 18, ippGroup(ipp.DelimiterOperation, ippOpAttrs(ippReqURI("job-uri", printerURI+"/x"))...)),
	}
	for i, req := range badSelectors {
		_, _, resp = ippDo(t, env, token, req)
		ippExpectStatus(t, resp, ipp.StatusClientErrorBadRequest)
		if resp.RequestID != req.RequestID {
			t.Errorf("bad selector %d: response id = %d, want %d", i, resp.RequestID, req.RequestID)
		}
	}

	// Unknown jobs and other people's or other printers' jobs are not found.
	_, _, resp = ippDo(t, env, token, ippGetJobRequest(20, 999))
	ippExpectStatus(t, resp, ipp.StatusClientErrorNotFound)
	_, _, resp = ippDo(t, env, otherToken, ippGetJobRequest(21, 1))
	ippExpectStatus(t, resp, ipp.StatusClientErrorNotFound)
	_, _, resp = ippDo(t, env, monoToken, ippGetJobRequest(22, 1))
	ippExpectStatus(t, resp, ipp.StatusClientErrorNotFound)

	// Claiming the job moves it to processing and sets time-at-processing.
	claimed := env.claimOK(testPCFrontToken, "harbour-front-pc")
	if claimed.JobID != stored.ID {
		t.Fatalf("claimed job %q, want %q", claimed.JobID, stored.ID)
	}
	stored = env.ippJobByID(1)
	if stored.State != protocol.StatePrinting || stored.OfferedAt == nil {
		t.Fatalf("claimed job state = %q offered = %v", stored.State, stored.OfferedAt)
	}
	_, _, resp = ippDo(t, env, token, ippGetJobRequest(23, 1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	g = ippJobGroup(t, resp)
	if v, ok := g.Enum("job-state"); !ok || v != 5 {
		t.Errorf("printing job-state = (%d, %v), want 5", v, ok)
	}
	if v, ok := g.Int("time-at-processing"); !ok || v != int(stored.OfferedAt.Unix()) {
		t.Errorf("printing time-at-processing = (%d, %v), want %d", v, ok, stored.OfferedAt.Unix())
	}
	if g.Get("job-impressions-completed") != nil {
		t.Error("printing job has job-impressions-completed")
	}
	// A printing job cannot be canceled.
	_, _, resp = ippDo(t, env, token, ippCancelJobRequest(24, 1))
	ippExpectStatus(t, resp, ipp.StatusClientErrorNotPossible)

	// Reporting printed completes the durable job and removes its IPP view.
	httpResp, repBody := env.report(testPCFrontToken, stored.ID, protocol.Report{
		Result:       protocol.ResultPrinted,
		PagesPrinted: stored.TotalPages,
	})
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("report printed status = %d (body %s)", httpResp.StatusCode, repBody)
	}
	_, _, resp = ippDo(t, env, token, ippGetJobRequest(25, 1))
	ippExpectStatus(t, resp, ipp.StatusClientErrorNotFound)
	_, _, resp = ippDo(t, env, token, ippCancelJobRequest(26, 1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)

	// A failed job reports zero impressions and can be canceled idempotently.
	clock.Tick(2 * time.Minute)
	_, _, resp = ippDoDoc(t, env, token, ippPrintJobRequest(30, "application/pdf"), makeTestPDF(1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 2 {
		t.Fatalf("second job-id = %d, want 2", id)
	}
	stored = env.ippJobByID(2)
	claimed = env.claimOK(testPCFrontToken, "harbour-front-pc")
	if claimed.JobID != stored.ID {
		t.Fatalf("claimed job %q, want %q", claimed.JobID, stored.ID)
	}
	httpResp, repBody = env.report(testPCFrontToken, stored.ID, protocol.Report{Result: protocol.ResultFailed, PagesPrinted: 0})
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("report failed status = %d (body %s)", httpResp.StatusCode, repBody)
	}
	_, _, resp = ippDo(t, env, token, ippGetJobRequest(31, 2))
	ippExpectStatus(t, resp, ipp.StatusClientErrorNotFound)
	_, _, resp = ippDo(t, env, token, ippCancelJobRequest(32, 2))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)

	// An unknown result leaves the job processing-stopped with no impressions.
	clock.Tick(2 * time.Minute)
	_, _, resp = ippDoDoc(t, env, token, ippPrintJobRequest(33, "application/pdf"), makeTestPDF(1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 3 {
		t.Fatalf("third job-id = %d, want 3", id)
	}
	stored = env.ippJobByID(3)
	claimed = env.claimOK(testPCFrontToken, "harbour-front-pc")
	if claimed.JobID != stored.ID {
		t.Fatalf("claimed job %q, want %q", claimed.JobID, stored.ID)
	}
	httpResp, repBody = env.report(testPCFrontToken, stored.ID, protocol.Report{Result: protocol.ResultUnknown, PagesPrinted: 0})
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("report unknown status = %d (body %s)", httpResp.StatusCode, repBody)
	}
	_, _, resp = ippDo(t, env, token, ippGetJobRequest(34, 3))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	g = ippJobGroup(t, resp)
	if v, ok := g.Enum("job-state"); !ok || v != 6 {
		t.Errorf("unknown-result job-state = (%d, %v), want 6", v, ok)
	}
	if g.Get("job-impressions-completed") != nil {
		t.Error("processing-stopped job has job-impressions-completed")
	}
	if g.Get("time-at-processing") == nil {
		t.Error("processing-stopped job has no time-at-processing")
	}
	_, _, resp = ippDo(t, env, token, ippCancelJobRequest(35, 3))
	ippExpectStatus(t, resp, ipp.StatusClientErrorNotPossible)

	// An expired job is reported canceled with zero impressions.
	clock.Tick(2 * time.Minute)
	_, _, resp = ippDoDoc(t, env, token, ippPrintJobRequest(36, "application/pdf"), makeTestPDF(1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 4 {
		t.Fatalf("fourth job-id = %d, want 4", id)
	}
	clock.Tick(25 * time.Hour)
	env.svc.Sweep()
	_, _, resp = ippDo(t, env, token, ippGetJobRequest(37, 4))
	ippExpectStatus(t, resp, ipp.StatusClientErrorNotFound)
	_, _, resp = ippDo(t, env, token, ippCancelJobRequest(38, 4))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)

	// Another address's job is only visible to its owner.
	_, _, resp = ippDoDoc(t, env, otherToken, ippPrintJobRequest(1, "application/pdf"), makeTestPDF(1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 5 {
		t.Fatalf("other address job-id = %d, want 5", id)
	}
	_, _, resp = ippDo(t, env, otherToken, ippGetJobRequest(2, 5))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	_, _, resp = ippDo(t, env, token, ippGetJobRequest(39, 5))
	ippExpectStatus(t, resp, ipp.StatusClientErrorNotFound)
	_, _, resp = ippDo(t, env, monoToken, ippGetJobRequest(40, 5))
	ippExpectStatus(t, resp, ipp.StatusClientErrorNotFound)
	env.ippAssertNoTempFiles()
}

func ippJobIDsInResponse(t *testing.T, resp *ipp.Response) []int32 {
	t.Helper()
	groups := ippJobGroups(resp)
	ids := make([]int32, 0, len(groups))
	for _, g := range groups {
		v, ok := g.Int("job-id")
		if !ok {
			t.Fatal("job group has no integer job-id")
		}
		ids = append(ids, int32(v))
	}
	return ids
}

func ippSameIDs(got, want []int32) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestIPPJobCreationTimesUsePrinterClock(t *testing.T) {
	env, clock := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	checkCreationTime := func(g *ipp.Group, label string) {
		t.Helper()
		created, ok := g.Int("time-at-creation")
		if !ok {
			t.Errorf("%s has no time-at-creation", label)
			return
		}
		_, _, printerResp := ippDo(t, env, token, ippGetPrinterRequest(20+int32(created)))
		ippExpectStatus(t, printerResp, ipp.StatusSuccessfulOK)
		up, ok := ippPrinterGroup(t, printerResp).Int("printer-up-time")
		if !ok || up != int(clock.Now().Unix()) {
			t.Errorf("%s printer-up-time = (%d, %v), want %d", label, up, ok, clock.Now().Unix())
		}
		if created > up {
			t.Errorf("%s time-at-creation %d is after printer-up-time %d", label, created, up)
		}
	}

	_, _, resp := ippDo(t, env, token, ippCreateJobRequest(2, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 1 {
		t.Fatalf("Create-Job returned job-id %d, want 1", id)
	}
	clock.Tick(2 * time.Second)
	_, _, resp = ippDo(t, env, token, ippGetJobRequest(3, 1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	checkCreationTime(ippJobGroup(t, resp), "waiting Get-Job-Attributes")
	_, _, resp = ippDo(t, env, token, ippGetJobsRequest(4, ""))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	checkCreationTime(ippJobGroups(resp)[0], "waiting Get-Jobs")

	_, _, resp = ippDoDoc(t, env, token, ippSendDocumentRequest(5, 1, true, "application/pdf"), makeTestPDF(1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	clock.Tick(2 * time.Second)
	_, _, resp = ippDo(t, env, token, ippGetJobRequest(6, 1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	checkCreationTime(ippJobGroup(t, resp), "queued Get-Job-Attributes")
	_, _, resp = ippDo(t, env, token, ippGetJobsRequest(7, ""))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	checkCreationTime(ippJobGroups(resp)[0], "queued Get-Jobs")
}

func TestIPPGetJobs(t *testing.T) {
	env, clock := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	otherToken := env.ippNewAddress("member-002", "harbour-front")
	monoToken := env.ippNewAddress("member-001", "harbour-copy")
	printerURI := "https://prints.harbour-house.example/print/" + token

	// Job 1: printed. Job 2: failed. Jobs 3 and 4: queued.
	ippPrintJob(t, env, token, 1, makeTestPDF(1))
	clock.Tick(2 * time.Minute)
	ippPrintJob(t, env, token, 2, makeTestPDF(1))
	j1 := env.ippJobByID(1)
	claimed := env.claimOK(testPCFrontToken, "harbour-front-pc")
	if claimed.JobID != j1.ID {
		t.Fatalf("claimed %q, want %q", claimed.JobID, j1.ID)
	}
	if resp, body := env.report(testPCFrontToken, j1.ID, protocol.Report{Result: protocol.ResultPrinted, PagesPrinted: j1.TotalPages}); resp.StatusCode != http.StatusOK {
		t.Fatalf("report printed status = %d (body %s)", resp.StatusCode, body)
	}
	clock.Tick(2 * time.Minute)
	ippPrintJob(t, env, token, 3, makeTestPDF(1))
	j2 := env.ippJobByID(2)
	claimed = env.claimOK(testPCFrontToken, "harbour-front-pc")
	if claimed.JobID != j2.ID {
		t.Fatalf("claimed %q, want %q", claimed.JobID, j2.ID)
	}
	if resp, body := env.report(testPCFrontToken, j2.ID, protocol.Report{Result: protocol.ResultFailed, PagesPrinted: 0}); resp.StatusCode != http.StatusOK {
		t.Fatalf("report failed status = %d (body %s)", resp.StatusCode, body)
	}
	clock.Tick(2 * time.Minute)
	ippPrintJob(t, env, token, 4, makeTestPDF(1))
	// Other people's and other printers' jobs.
	ippPrintJob(t, env, otherToken, 1, makeTestPDF(1))
	ippPrintJob(t, env, monoToken, 1, makeTestPDF(1))

	// Default lists all of this person's jobs on this printer, newest first.
	_, _, resp := ippDo(t, env, token, ippGetJobsRequest(10, ""))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if len(resp.Groups) != 1+2 {
		t.Fatalf("Get-Jobs groups = %d, want operation and 2 visible jobs", len(resp.Groups))
	}
	if got := ippJobIDsInResponse(t, resp); !ippSameIDs(got, []int32{4, 3}) {
		t.Errorf("Get-Jobs ids = %v, want [4 3]", got)
	}
	g := ippJobGroups(resp)[0]
	if v, ok := g.URI("job-uri"); !ok || v != printerURI+"/4" {
		t.Errorf("Get-Jobs job-uri = (%q, %v), want %q", v, ok, printerURI+"/4")
	}
	if v, ok := g.URI("job-printer-uri"); !ok || v != printerURI {
		t.Errorf("Get-Jobs job-printer-uri = (%q, %v), want %q", v, ok, printerURI)
	}
	if v, ok := g.Enum("job-state"); !ok || v != 3 {
		t.Errorf("Get-Jobs job-state = (%d, %v), want 3", v, ok)
	}
	if v, ok := g.Keyword("job-state-reasons"); !ok || v != "none" {
		t.Errorf("Get-Jobs job-state-reasons = (%q, %v), want none", v, ok)
	}
	if _, ok := g.Int("time-at-creation"); !ok {
		t.Error("Get-Jobs entry has no time-at-creation")
	}
	if v, ok := g.Get("job-name").StringValue(); !ok || v != "job" {
		t.Errorf("Get-Jobs job-name = (%q, %v), want job", v, ok)
	}
	if g.Get("time-at-processing") != nil || g.Get("job-impressions-completed") != nil {
		t.Error("Get-Jobs entry carries detailed-only attributes")
	}

	// which-jobs filters by completion.
	_, _, resp = ippDo(t, env, token, ippGetJobsRequest(11, "not-completed"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if got := ippJobIDsInResponse(t, resp); !ippSameIDs(got, []int32{4, 3}) {
		t.Errorf("Get-Jobs not-completed ids = %v, want [4 3]", got)
	}
	_, _, resp = ippDo(t, env, token, ippGetJobsRequest(12, "completed"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if got := ippJobIDsInResponse(t, resp); len(got) != 0 {
		t.Errorf("Get-Jobs completed ids = %v, want none after removal from the IPP view", got)
	}
	_, _, resp = ippDo(t, env, token, ippGetJobsRequest(13, "all"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if got := ippJobIDsInResponse(t, resp); !ippSameIDs(got, []int32{4, 3}) {
		t.Errorf("Get-Jobs all ids = %v, want [4 3]", got)
	}

	// Bad which-jobs values.
	_, _, resp = ippDo(t, env, token, ippRequest(ipp.OpGetJobs, 14, ippGroup(ipp.DelimiterOperation,
		ippOpAttrs(ippReqInteger("which-jobs", 1))...)))
	ippExpectStatus(t, resp, ipp.StatusClientErrorBadRequest)
	_, _, resp = ippDo(t, env, token, ippGetJobsRequest(15, "pending"))
	ippExpectStatus(t, resp, ipp.StatusClientErrorAttributesOrValuesNotSupported)

	// Ownership: each address sees only its own jobs.
	_, _, resp = ippDo(t, env, otherToken, ippGetJobsRequest(2, ""))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if got := ippJobIDsInResponse(t, resp); !ippSameIDs(got, []int32{5}) {
		t.Errorf("other person Get-Jobs ids = %v, want [5]", got)
	}
	_, _, resp = ippDo(t, env, monoToken, ippGetJobsRequest(2, ""))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if got := ippJobIDsInResponse(t, resp); !ippSameIDs(got, []int32{6}) {
		t.Errorf("other printer Get-Jobs ids = %v, want [6]", got)
	}

	// A pending Create-Job job appears as incoming in not-completed jobs.
	_, _, resp = ippDo(t, env, token, ippCreateJobRequest(20, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 7 {
		t.Errorf("pending Create-Job job-id = %d, want 7", id)
	}
	_, _, resp = ippDo(t, env, token, ippGetJobsRequest(21, ""))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if got := ippJobIDsInResponse(t, resp); !ippSameIDs(got, []int32{7, 4, 3}) {
		t.Errorf("Get-Jobs with a pending job ids = %v, want [7 4 3]", got)
	}
	_, _, resp = ippDo(t, env, token, ippGetJobRequest(22, 7))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if reasons := ippStringsAttr(t, ippJobGroup(t, resp), "job-state-reasons"); len(reasons) != 1 || reasons[0] != "job-incoming" {
		t.Errorf("waiting job reasons = %v, want job-incoming", reasons)
	}
	env.ippAssertNoTempFiles()
}

func TestIPPFinishedJobsLeaveOnlyTheIPPView(t *testing.T) {
	env, clock := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	makeFinal := func(reqID int32, result string, cancel bool) int32 {
		t.Helper()
		_, _, resp := ippDoDoc(t, env, token, ippPrintJobRequest(reqID, "application/pdf"), makeTestPDF(1))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		id := ippResponseJobID(t, resp)
		job := env.ippJobByID(id)
		if cancel {
			_, _, resp = ippDo(t, env, token, ippCancelJobRequest(reqID+100, id))
			ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		} else {
			claimed := env.claimOK(testPCFrontToken, "harbour-front-pc")
			if claimed.JobID != job.ID {
				t.Fatalf("claimed job %q, want %q", claimed.JobID, job.ID)
			}
			pages := 0
			if result == protocol.ResultPrinted {
				pages = job.TotalPages
			}
			if r, body := env.report(testPCFrontToken, job.ID, protocol.Report{Result: result, PagesPrinted: pages}); r.StatusCode != http.StatusOK {
				t.Fatalf("report %s status = %d (body %s)", result, r.StatusCode, body)
			}
		}
		return id
	}

	printedID := makeFinal(1, protocol.ResultPrinted, false)
	failedID := makeFinal(2, protocol.ResultFailed, false)
	canceledID := makeFinal(3, "", true)
	// One live job remains visible through time advances.
	_, _, resp := ippDoDoc(t, env, token, ippPrintJobRequest(4, "application/pdf"), makeTestPDF(1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	liveID := ippResponseJobID(t, resp)
	live := env.ippJobByID(liveID)
	if claim := env.claimOK(testPCFrontToken, "harbour-front-pc"); claim.JobID != live.ID {
		t.Fatalf("claimed live job %q, want %q", claim.JobID, live.ID)
	}
	clock.Tick(time.Second)

	for _, id := range []int32{printedID, failedID, canceledID} {
		_, _, resp = ippDo(t, env, token, ippGetJobRequest(20+id, id))
		ippExpectStatus(t, resp, ipp.StatusClientErrorNotFound)
		_, _, resp = ippDo(t, env, token, ippCancelJobRequest(30+id, id))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		_, _, resp = ippDo(t, env, token, ippCancelJobRequest(40+id, id))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	}
	for _, which := range []string{"", "all", "not-completed", "completed"} {
		_, _, resp = ippDo(t, env, token, ippGetJobsRequest(50, which))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		want := []int32{liveID}
		if which == "completed" {
			want = nil
		}
		if got := ippJobIDsInResponse(t, resp); !ippSameIDs(got, want) {
			t.Errorf("Get-Jobs which=%q ids = %v, want %v", which, got, want)
		}
	}
	before := env.ippSnapshot()
	if before.jobs != 4 {
		t.Fatalf("stored job count = %d, want 4 durable records", before.jobs)
	}
	adminCookie, _ := env.adminLogin()
	adminResp, adminBody := env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if adminResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin before late cancels status = %d", adminResp.StatusCode)
	}
	adminJobsBefore := adminJobsSection(t, adminBody)
	adminCountsBefore := adminPageCountsSection(t, adminBody)
	for _, id := range []int32{printedID, failedID, canceledID} {
		_, _, resp = ippDo(t, env, token, ippCancelJobRequest(60+id, id))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	}
	env.ippAssertSnapshotUnchanged(before, "late Cancel-Job on finished jobs")
	adminResp, adminBody = env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if adminResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin after late cancels status = %d", adminResp.StatusCode)
	}
	if got := adminJobsSection(t, adminBody); got != adminJobsBefore {
		t.Errorf("admin queue changed after late cancels")
	}
	if got := adminPageCountsSection(t, adminBody); got != adminCountsBefore {
		t.Errorf("admin page counts changed after late cancels")
	}
	for _, id := range []int32{printedID, failedID, canceledID} {
		j := env.ippJobByID(id)
		if j.ID == "" {
			t.Errorf("durable job %d was removed from storage", id)
		}
	}
	_, _, resp = ippDo(t, env, token, ippGetJobRequest(70, liveID))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if v, ok := ippJobGroup(t, resp).Enum("job-state"); !ok || v != 5 {
		t.Errorf("still-printing job state = (%d, %v), want processing", v, ok)
	}
}

func TestIPPCancelJob(t *testing.T) {
	env, clock := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	otherToken := env.ippNewAddress("member-002", "harbour-front")
	monoToken := env.ippNewAddress("member-001", "harbour-copy")
	pdf := makeTestPDF(2)

	// Cancel a queued job: it becomes failed with detail "canceled", the
	// stored document is deleted, and a repeat cancel succeeds.
	ippPrintJob(t, env, token, 1, pdf, ippReqInteger("copies", 2))
	j := env.ippJobByID(1)
	if j.State != protocol.StateQueued || len(env.jobFiles()) != 1 {
		t.Fatalf("job 1 before cancel = %q with files %v", j.State, env.jobFiles())
	}
	_, _, resp := ippDo(t, env, token, ippCancelJobRequest(2, 1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if len(resp.Groups) != 1 || resp.Groups[0].Tag != ipp.DelimiterOperation {
		t.Errorf("Cancel-Job groups = %d, want only the operation group", len(resp.Groups))
	}
	j = env.ippJobByID(1)
	if j.State != protocol.StateFailed || j.Detail != "canceled" {
		t.Errorf("canceled job state/detail = %q/%q, want failed/canceled", j.State, j.Detail)
	}
	if j.FileID != "" {
		t.Errorf("canceled job still has file id %q", j.FileID)
	}
	if j.Pages != 2 || j.TotalPages != 4 || j.Person != "member-001" || j.Printer != "harbour-front" {
		t.Errorf("canceled job lost fields: %+v", j)
	}
	if files := env.jobFiles(); len(files) != 0 {
		t.Errorf("files after cancel = %v, want none", files)
	}
	if !strings.Contains(env.logs.String(), "job "+j.ID+" canceled") {
		t.Error("logs have no canceled entry for the job")
	}
	if strings.Contains(env.logs.String(), token) {
		t.Error("logs contain the address token")
	}
	before := env.ippSnapshot()
	_, _, resp = ippDo(t, env, token, ippCancelJobRequest(3, 1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	env.ippAssertSnapshotUnchanged(before, "repeat Cancel-Job")
	_, _, resp = ippDo(t, env, token, ippGetJobRequest(4, 1))
	ippExpectStatus(t, resp, ipp.StatusClientErrorNotFound)

	// A printing job cannot be canceled; a printed one accepts late purge cancels.
	clock.Tick(2 * time.Minute)
	ippPrintJob(t, env, token, 5, makeTestPDF(1))
	j = env.ippJobByID(2)
	claimed := env.claimOK(testPCFrontToken, "harbour-front-pc")
	if claimed.JobID != j.ID {
		t.Fatalf("claimed %q, want %q", claimed.JobID, j.ID)
	}
	_, _, resp = ippDo(t, env, token, ippCancelJobRequest(6, 2))
	ippExpectStatus(t, resp, ipp.StatusClientErrorNotPossible)
	if env.ippJobByID(2).State != protocol.StatePrinting {
		t.Errorf("printing job changed state after refused cancel")
	}
	if r, b := env.report(testPCFrontToken, j.ID, protocol.Report{Result: protocol.ResultPrinted, PagesPrinted: 1}); r.StatusCode != http.StatusOK {
		t.Fatalf("report printed status = %d (body %s)", r.StatusCode, b)
	}
	_, _, resp = ippDo(t, env, token, ippCancelJobRequest(7, 2))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	_, _, resp = ippDo(t, env, token, ippCancelJobRequest(8, 2))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if env.ippJobByID(2).State != protocol.StatePrinted {
		t.Errorf("printed job changed state after late cancel")
	}

	// A failed job cancel is idempotent; an unknown-result job is not
	// cancelable.
	clock.Tick(2 * time.Minute)
	ippPrintJob(t, env, token, 8, makeTestPDF(1))
	j = env.ippJobByID(3)
	claimed = env.claimOK(testPCFrontToken, "harbour-front-pc")
	if claimed.JobID != j.ID {
		t.Fatalf("claimed %q, want %q", claimed.JobID, j.ID)
	}
	if r, b := env.report(testPCFrontToken, j.ID, protocol.Report{Result: protocol.ResultFailed, PagesPrinted: 0}); r.StatusCode != http.StatusOK {
		t.Fatalf("report failed status = %d (body %s)", r.StatusCode, b)
	}
	_, _, resp = ippDo(t, env, token, ippCancelJobRequest(9, 3))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)

	clock.Tick(2 * time.Minute)
	ippPrintJob(t, env, token, 10, makeTestPDF(1))
	j = env.ippJobByID(4)
	claimed = env.claimOK(testPCFrontToken, "harbour-front-pc")
	if claimed.JobID != j.ID {
		t.Fatalf("claimed %q, want %q", claimed.JobID, j.ID)
	}
	if r, b := env.report(testPCFrontToken, j.ID, protocol.Report{Result: protocol.ResultUnknown, PagesPrinted: 0}); r.StatusCode != http.StatusOK {
		t.Fatalf("report unknown status = %d (body %s)", r.StatusCode, b)
	}
	_, _, resp = ippDo(t, env, token, ippCancelJobRequest(11, 4))
	ippExpectStatus(t, resp, ipp.StatusClientErrorNotPossible)
	if env.ippJobByID(4).State != protocol.StateUnknown {
		t.Errorf("unknown-result job changed state after refused cancel")
	}

	// An expired job cancel is idempotent.
	clock.Tick(2 * time.Minute)
	ippPrintJob(t, env, token, 12, makeTestPDF(1))
	j = env.ippJobByID(5)
	clock.Tick(25 * time.Hour)
	env.svc.Sweep()
	if env.ippJobByID(5).State != protocol.StateExpired {
		t.Fatalf("job 5 state = %q, want expired", env.ippJobByID(5).State)
	}
	_, _, resp = ippDo(t, env, token, ippCancelJobRequest(13, 5))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)

	// Other people's and other printers' jobs are not found and stay queued.
	ippPrintJob(t, env, token, 14, makeTestPDF(1))
	j = env.ippJobByID(6)
	if j.State != protocol.StateQueued {
		t.Fatalf("job 6 state = %q, want queued", j.State)
	}
	_, _, resp = ippDo(t, env, otherToken, ippCancelJobRequest(1, 6))
	ippExpectStatus(t, resp, ipp.StatusClientErrorNotFound)
	_, _, resp = ippDo(t, env, monoToken, ippCancelJobRequest(2, 6))
	ippExpectStatus(t, resp, ipp.StatusClientErrorNotFound)
	if env.ippJobByID(6).State != protocol.StateQueued {
		t.Errorf("job 6 state = %q after refused cancels, want queued", env.ippJobByID(6).State)
	}
	_, _, resp = ippDo(t, env, token, ippCancelJobRequest(15, 6))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)

	// Bad or unknown job selectors.
	badSelectors := []*ipp.Request{
		ippRequest(ipp.OpCancelJob, 20, ippGroup(ipp.DelimiterOperation, ippOpAttrs()...)),
		ippCancelJobRequest(21, 0),
		ippRequest(ipp.OpCancelJob, 22, ippGroup(ipp.DelimiterOperation, ippOpAttrs(ippReqKeyword("job-id", "1"))...)),
		ippRequest(ipp.OpCancelJob, 23, ippGroup(ipp.DelimiterOperation, ippOpAttrs(ippReqURI("job-uri", "https://prints.harbour-house.example/print/other/1"))...)),
	}
	for i, req := range badSelectors {
		_, _, resp = ippDo(t, env, token, req)
		ippExpectStatus(t, resp, ipp.StatusClientErrorBadRequest)
		if resp.RequestID != req.RequestID {
			t.Errorf("bad selector %d: response id = %d, want %d", i, resp.RequestID, req.RequestID)
		}
	}
	_, _, resp = ippDo(t, env, token, ippCancelJobRequest(24, 999))
	ippExpectStatus(t, resp, ipp.StatusClientErrorNotFound)

	// Canceling a pending Create-Job job removes it; another address cannot
	// cancel it and the owner's next cancel finds nothing.
	_, _, resp = ippDo(t, env, token, ippCreateJobRequest(30, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 7 {
		t.Fatalf("pending Create-Job job-id = %d, want 7", id)
	}
	_, _, resp = ippDo(t, env, otherToken, ippCancelJobRequest(3, 7))
	ippExpectStatus(t, resp, ipp.StatusClientErrorNotFound)
	if snap := env.ippSnapshot(); snap.pending != 1 {
		t.Errorf("pending after other address cancel = %d, want 1", snap.pending)
	}
	_, _, resp = ippDo(t, env, token, ippCancelJobRequest(31, 7))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if snap := env.ippSnapshot(); snap.pending != 0 {
		t.Errorf("pending after owner cancel = %d, want 0", snap.pending)
	}
	_, _, resp = ippDo(t, env, token, ippCancelJobRequest(32, 7))
	ippExpectStatus(t, resp, ipp.StatusClientErrorNotFound)
	env.ippAssertNoTempFiles()
}

func ippRawHeader(major, minor byte, code uint16, requestID int32) []byte {
	b := make([]byte, 8)
	b[0] = major
	b[1] = minor
	binary.BigEndian.PutUint16(b[2:4], code)
	binary.BigEndian.PutUint32(b[4:8], uint32(requestID))
	return b
}

func TestIPPProtocolErrors(t *testing.T) {
	env, _ := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	validBody := ippEncodeRequest(t, ippGetPrinterRequest(1))[8:]

	// Unsupported operations are refused with server-error-operation-not-supported.
	unsupported := []ipp.OperationID{0x0001, 0x0003, 0x0007, 0x0010, 0x0039, 0xFFFF}
	for i, op := range unsupported {
		req := ippRequest(op, int32(i+1), ippGroup(ipp.DelimiterOperation, ippOpAttrs()...))
		_, _, resp := ippDo(t, env, token, req)
		ippExpectStatus(t, resp, ipp.StatusServerErrorOperationNotSupported)
		if resp.RequestID != int32(i+1) || resp.Version != (ipp.Version{Major: 1, Minor: 1}) {
			t.Errorf("op 0x%04X: response version %d.%d id %d", uint16(op), resp.Version.Major, resp.Version.Minor, resp.RequestID)
		}
	}

	// IPP/1.0 and IPP/2.1+ are refused with server-error-version-not-supported
	// and answered with version 1.1 and the caller's request-id.
	for i, ver := range []ipp.Version{{Major: 1, Minor: 0}, {Major: 2, Minor: 1}, {Major: 3, Minor: 0}} {
		req := ippGetPrinterRequest(int32(10 + i))
		req.Version = ver
		_, body, resp := ippDo(t, env, token, req)
		ippExpectStatus(t, resp, ipp.StatusServerErrorVersionNotSupported)
		if resp.Version != (ipp.Version{Major: 1, Minor: 1}) {
			t.Errorf("version %d.%d: response version = %d.%d, want 1.1", ver.Major, ver.Minor, resp.Version.Major, resp.Version.Minor)
		}
		if resp.RequestID != int32(10+i) {
			t.Errorf("version %d.%d: response id = %d, want %d", ver.Major, ver.Minor, resp.RequestID, 10+i)
		}
		if bytes.Contains(body, []byte(token)) {
			t.Errorf("version %d.%d: response echoes the token", ver.Major, ver.Minor)
		}
	}

	// Version 0.0 is refused by the codec with the same status, version 1.1
	// and the request-id from the header.
	wire := append(ippRawHeader(0, 0, uint16(ipp.OpGetPrinterAttributes), 17), validBody...)
	_, body := ippPostWire(t, env, token, wire)
	resp := ippReadResponse(t, body)
	ippExpectStatus(t, resp, ipp.StatusServerErrorVersionNotSupported)
	if resp.Version != (ipp.Version{Major: 1, Minor: 1}) || resp.RequestID != 17 {
		t.Errorf("version 0.0 response version %d.%d id %d, want 1.1 id 17", resp.Version.Major, resp.Version.Minor, resp.RequestID)
	}

	// IPP/2.0 is accepted and echoed.
	req20 := ippGetPrinterRequest(18)
	req20.Version = ipp.Version{Major: 2, Minor: 0}
	_, _, resp = ippDo(t, env, token, req20)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if resp.Version != (ipp.Version{Major: 2, Minor: 0}) || resp.RequestID != 18 {
		t.Errorf("version 2.0 response version %d.%d id %d, want 2.0 id 18", resp.Version.Major, resp.Version.Minor, resp.RequestID)
	}
	ippPrinterGroup(t, resp)

	// A request-id of 0 or negative is refused with bad-request, answered
	// with version 1.1 and request-id 1.
	for _, id := range []int32{0, -1} {
		wire := append(ippRawHeader(1, 1, uint16(ipp.OpGetPrinterAttributes), id), validBody...)
		_, body := ippPostWire(t, env, token, wire)
		resp := ippReadResponse(t, body)
		ippExpectStatus(t, resp, ipp.StatusClientErrorBadRequest)
		if resp.Version != (ipp.Version{Major: 1, Minor: 1}) || resp.RequestID != 1 {
			t.Errorf("request-id %d: response version %d.%d id %d, want 1.1 id 1", id, resp.Version.Major, resp.Version.Minor, resp.RequestID)
		}
	}

	// A truncated header, an empty body and a truncated attribute section are
	// bad requests answered with version 1.1 and request-id 1 (or the header
	// request-id when the header was complete).
	for _, tc := range []struct {
		name string
		wire []byte
		id   int32
	}{
		{"empty", nil, 1},
		{"short header", []byte{1, 1, 0, 0x0B}, 1},
		{"header only", ippRawHeader(1, 1, uint16(ipp.OpGetPrinterAttributes), 5), 5},
		{"truncated section", append(ippRawHeader(1, 1, uint16(ipp.OpGetPrinterAttributes), 5), 0x01), 5},
		{"reserved delimiter", append(ippRawHeader(1, 1, uint16(ipp.OpGetPrinterAttributes), 5), 0x00, 0x03), 5},
	} {
		_, body := ippPostWire(t, env, token, tc.wire)
		resp := ippReadResponse(t, body)
		ippExpectStatus(t, resp, ipp.StatusClientErrorBadRequest)
		if resp.Version != (ipp.Version{Major: 1, Minor: 1}) || resp.RequestID != tc.id {
			t.Errorf("%s: response version %d.%d id %d, want 1.1 id %d", tc.name, resp.Version.Major, resp.Version.Minor, resp.RequestID, tc.id)
		}
		if bytes.Contains(body, []byte(token)) {
			t.Errorf("%s: response echoes the token", tc.name)
		}
	}

	// An attribute section over the codec's 1 MiB limit is refused with
	// request-entity-too-large.
	bigAttrs := make([]ipp.Attribute, 0, 33)
	for i := 0; i < 33; i++ {
		bigAttrs = append(bigAttrs, ipp.Attribute{
			Tag:    ipp.TagOctetString,
			Name:   "a" + strconv.Itoa(i),
			Values: [][]byte{make([]byte, 32767)},
		})
	}
	bigReq := ippRequest(ipp.OpGetPrinterAttributes, 5, ippGroup(ipp.DelimiterOperation, bigAttrs...))
	_, body = ippPostWire(t, env, token, ippEncodeRequest(t, bigReq))
	resp = ippReadResponse(t, body)
	ippExpectStatus(t, resp, ipp.StatusClientErrorRequestEntityTooLarge)
	if resp.RequestID != 5 {
		t.Errorf("oversized section response id = %d, want 5", resp.RequestID)
	}

	// Unknown group delimiters (0x06 through 0x0F) are skipped whole, not
	// refused: a request that carries one still works.
	for tag := byte(0x06); tag <= 0x0F; tag++ {
		wire := append(ippRawHeader(1, 1, uint16(ipp.OpGetPrinterAttributes), int32(40+tag)), tag, 0x03)
		_, body := ippPostWire(t, env, token, wire)
		resp := ippReadResponse(t, body)
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		if resp.RequestID != int32(40+tag) {
			t.Errorf("unknown delimiter 0x%02X: response id = %d", tag, resp.RequestID)
		}
		ippPrinterGroup(t, resp)
	}

	// Hostile byte strings never crash the handler and always get a
	// well-formed IPP response that does not echo the token.
	hostile := [][]byte{
		make([]byte, 64),
		bytes.Repeat([]byte{0xFF}, 64),
		bytes.Repeat([]byte{0x01}, 64),
		{0x01},
		{0x00, 0x00},
		append(ippRawHeader(1, 1, uint16(ipp.OpGetPrinterAttributes), 7), bytes.Repeat([]byte{0x34}, 200)...),
	}
	lcg := make([]byte, 256)
	x := uint32(0x12345678)
	for i := range lcg {
		x = x*1664525 + 1013904223
		lcg[i] = byte(x >> 24)
	}
	hostile = append(hostile, lcg)
	for i, wire := range hostile {
		httpResp, body := ippPostWire(t, env, token, wire)
		if httpResp.StatusCode != http.StatusOK {
			t.Errorf("hostile %d: HTTP status = %d, want 200", i, httpResp.StatusCode)
			continue
		}
		if ct := httpResp.Header.Get("Content-Type"); ct != "application/ipp" {
			t.Errorf("hostile %d: Content-Type = %q, want application/ipp", i, ct)
		}
		resp := ippReadResponse(t, body)
		if resp.Status == ipp.StatusSuccessfulOK {
			t.Errorf("hostile %d: status = 0x0000, want an error", i)
		}
		if bytes.Contains(body, []byte(token)) {
			t.Errorf("hostile %d: response echoes the token", i)
		}
	}

	// HTTP-level handling: GET /print/<token> is the Add the printer page for
	// a browser; other non-POST methods get 405 and only POST with
	// application/ipp (parameters allowed) reaches the IPP handler.
	httpResp, body := env.do(http.MethodGet, "/print/"+token, "", nil, nil, "")
	if httpResp.StatusCode != http.StatusOK {
		t.Errorf("GET /print/<token> status = %d, want 200", httpResp.StatusCode)
	}
	if ct := httpResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("GET /print/<token> Content-Type = %q, want text/html", ct)
	}
	if !bytes.Contains(body, []byte(token)) {
		t.Error("GET /print/<token> page does not show the personal address")
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete, http.MethodHead} {
		httpResp, body := env.do(method, "/print/"+token, "", nil, nil, "")
		if httpResp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s /print/<token> status = %d, want 405", method, httpResp.StatusCode)
		}
		if ct := httpResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
			t.Errorf("%s /print/<token> Content-Type = %q, want text/plain", method, ct)
		}
		if bytes.Contains(body, []byte(token)) {
			t.Errorf("%s /print/<token> body echoes the token", method)
		}
	}
	for _, ct := range []string{"", "text/plain", "application/json", "application/ipp2"} {
		httpResp, body := env.do(http.MethodPost, "/print/"+token, "", nil, strings.NewReader(string(ippEncodeRequest(t, ippGetPrinterRequest(1)))), ct)
		if httpResp.StatusCode != http.StatusBadRequest {
			t.Errorf("Content-Type %q status = %d, want 400", ct, httpResp.StatusCode)
		}
		if got := httpResp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
			t.Errorf("Content-Type %q response Content-Type = %q, want text/plain", ct, got)
		}
		if bytes.Contains(body, []byte(token)) {
			t.Errorf("Content-Type %q response echoes the token", ct)
		}
	}
	// A Content-Type with parameters is accepted.
	wire = ippEncodeRequest(t, ippGetPrinterRequest(50))
	httpResp, body = env.do(http.MethodPost, "/print/"+token, "", nil, bytes.NewReader(wire), "application/ipp; charset=utf-8")
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("Content-Type with parameters status = %d, want 200", httpResp.StatusCode)
	}
	ippExpectStatus(t, ippReadResponse(t, body), ipp.StatusSuccessfulOK)

	// The empty token path is just an unknown address.
	_, _, resp = ippDo(t, env, "", ippGetPrinterRequest(51))
	ippExpectStatus(t, resp, ipp.StatusClientErrorNotAuthorized)

	// Nothing in all of this created a job, a file or a replay record.
	env.ippAssertNoStoredJob("protocol error requests")
	if snap := env.ippSnapshot(); snap.replays != 0 || snap.pending != 0 || snap.nextID != 1 {
		t.Errorf("protocol error requests changed IPP state: %+v", snap)
	}
	env.ippAssertNoTempFiles()
}

// TestIPPWindows10Sequence follows the request sequence Windows 10 sends with
// the inbox IPP class driver, hand-built with sample Harbour House names:
// Get-Printer-Attributes (with and without requested-attributes and
// document-format), Validate-Job, Create-Job with the Windows job template
// attributes, Send-Document carrying a PDF, then Get-Job-Attributes.
func TestIPPWindows10Sequence(t *testing.T) {
	env, clock := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	printerURI := "https://prints.harbour-house.example/print/" + token
	const (
		sampleUser = "Harbour House user"
		sampleJob  = "Harbour House quarterly report"
		sampleDoc  = "Harbour House quarterly report.pdf"
	)
	pdf := makeTestPDF(3)

	// Get-Printer-Attributes with document-format and no requested-attributes.
	_, _, resp := ippDo(t, env, token, ippRequest(ipp.OpGetPrinterAttributes, 1,
		ippGroup(ipp.DelimiterOperation, ippOpAttrs(
			ippReqMime("document-format", "application/pdf"),
			ippReqName("requesting-user-name", sampleUser),
		)...)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	g := ippPrinterGroup(t, resp)
	if v, ok := g.Get("printer-name").StringValue(); !ok || v != "Front office color" {
		t.Errorf("printer-name = (%q, %v), want Front office color", v, ok)
	}

	// Get-Printer-Attributes with requested-attributes.
	_, _, resp = ippDo(t, env, token, ippRequest(ipp.OpGetPrinterAttributes, 2,
		ippGroup(ipp.DelimiterOperation, ippOpAttrs(
			ippReqKeyword("requested-attributes", "printer-description", "job-template"),
			ippReqMime("document-format", "application/pdf"),
		)...)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	g = ippPrinterGroup(t, resp)
	for _, name := range []string{"document-format-supported", "sides-supported", "media-col-database", "print-color-mode-supported"} {
		if g.Get(name) == nil {
			t.Errorf("Get-Printer-Attributes missing %q", name)
		}
	}

	jobAttrs := []ipp.Attribute{
		ippReqName("job-name", sampleJob),
		ippReqInteger("copies", 2),
		ippReqAttr(ipp.TagBegCollection, "media-col", ippCollectionBody(
			ippCollectionMemberCollection("media-size", ippMediaSizeBody(protocol.PaperA4)),
			ippCollectionMember(ipp.TagKeyword, "media-type", []byte("stationery")),
			ippCollectionMember(ipp.TagKeyword, "media-source", []byte("auto")),
		)),
		ippReqKeyword("print-color-mode", "monochrome"),
		ippReqAttr(ipp.TagEnum, "print-quality", ippIntValue(4)),
		ippReqKeyword("sides", "one-sided"),
		ippReqResolution("printer-resolution", 600, 600, 3),
		ippReqKeyword("multiple-document-handling", "separate-documents-collated-copies"),
	}

	// Validate-Job accepts the whole job template without creating anything.
	_, _, resp = ippDo(t, env, token, ippRequest(ipp.OpValidateJob, 3,
		ippGroup(ipp.DelimiterOperation, ippOpAttrs(
			ippReqMime("document-format", "application/pdf"),
			ippReqName("requesting-user-name", sampleUser),
		)...),
		ippGroup(ipp.DelimiterJob, jobAttrs...)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	env.ippAssertNoStoredJob("Windows 10 Validate-Job")

	// Create-Job reserves the job; nothing is queued until Send-Document.
	_, _, resp = ippDo(t, env, token, ippRequest(ipp.OpCreateJob, 4,
		ippGroup(ipp.DelimiterOperation, ippOpAttrs(
			ippReqMime("document-format", "application/pdf"),
			ippReqName("requesting-user-name", sampleUser),
		)...),
		ippGroup(ipp.DelimiterJob, jobAttrs...)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 1 {
		t.Fatalf("Windows 10 Create-Job job-id = %d, want 1", id)
	}
	env.ippAssertNoStoredJob("Windows 10 Create-Job")
	if snap := env.ippSnapshot(); snap.pending != 1 || snap.replays != 0 || snap.nextID != 2 {
		t.Errorf("after Windows 10 Create-Job snapshot = %+v", snap)
	}

	// Send-Document with last-document=true completes the job.
	_, _, resp = ippDoDoc(t, env, token, ippRequest(ipp.OpSendDocument, 5,
		ippGroup(ipp.DelimiterOperation, ippOpAttrs(
			ippReqInteger("job-id", 1),
			ippReqBool("last-document", true),
			ippReqMime("document-format", "application/pdf"),
			ippReqName("requesting-user-name", sampleUser),
			ippReqName("document-name", sampleDoc),
		)...)), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 1 {
		t.Errorf("Windows 10 Send-Document job-id = %d, want 1", id)
	}
	if uri := ippResponseJobURI(t, resp); uri != printerURI+"/1" {
		t.Errorf("Windows 10 Send-Document job-uri = %q, want %q", uri, printerURI+"/1")
	}
	j := env.ippJobByID(1)
	wantOpts := protocol.Options{Paper: protocol.PaperA4, Copies: 2, Color: false, Duplex: false}
	if j.Options != wantOpts {
		t.Errorf("Windows 10 job options = %+v, want %+v", j.Options, wantOpts)
	}
	if j.Pages != 3 || j.TotalPages != 6 {
		t.Errorf("Windows 10 job pages = %d total %d, want 3/6", j.Pages, j.TotalPages)
	}
	if j.Person != "member-001" || j.Printer != "harbour-front" {
		t.Errorf("Windows 10 job owner/printer = %q/%q, want member-001/harbour-front", j.Person, j.Printer)
	}
	if snap := env.ippSnapshot(); snap.pending != 0 || snap.jobs != 1 || snap.files != 1 {
		t.Errorf("after Windows 10 Send-Document snapshot = %+v", snap)
	}

	// Get-Job-Attributes.
	clock.Tick(time.Second)
	_, _, resp = ippDo(t, env, token, ippGetJobRequest(6, 1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	jg := ippJobGroup(t, resp)
	if v, ok := jg.Get("job-name").StringValue(); !ok || v != "job" {
		t.Errorf("Windows 10 job-name = (%q, %v), want job", v, ok)
	}
	if v, ok := jg.Enum("job-state"); !ok || v != 3 {
		t.Errorf("Windows 10 job-state = (%d, %v), want 3", v, ok)
	}

	// Sample client names never appear in responses or logs.
	logs := env.logs.String()
	for _, secret := range []string{token, sampleUser, sampleJob, sampleDoc, "member-001"} {
		if strings.Contains(logs, secret) {
			t.Errorf("service logs contain private value %q", secret)
		}
	}
	env.ippAssertNoTempFiles()
}

// TestIPPWindows11Sequence covers the Windows 11 differences: the job carries
// orientation-requested (standard values 3 to 6) and no
// multiple-document-handling, and both are tolerated.
func TestIPPWindows11Sequence(t *testing.T) {
	env, clock := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	printerURI := "https://prints.harbour-house.example/print/" + token
	const sampleUser = "Harbour House staff"
	for i, orientation := range []int32{3, 6} {
		reqID := int32(i*2 + 1)
		_, _, resp := ippDo(t, env, token, ippRequest(ipp.OpCreateJob, reqID,
			ippGroup(ipp.DelimiterOperation, ippOpAttrs(
				ippReqMime("document-format", "application/pdf"),
				ippReqName("requesting-user-name", sampleUser),
				ippReqName("job-name", "Harbour House memo"),
			)...),
			ippGroup(ipp.DelimiterJob,
				ippReqInteger("copies", 1),
				ippReqAttr(ipp.TagBegCollection, "media-col", ippCollectionBody(
					ippCollectionMemberCollection("media-size", ippMediaSizeBody(protocol.PaperA4)),
				)),
				ippReqKeyword("print-color-mode", "color"),
				ippReqAttr(ipp.TagEnum, "orientation-requested", ippIntValue(orientation)),
			)))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		jobID := ippResponseJobID(t, resp)
		_, _, resp = ippDoDoc(t, env, token, ippRequest(ipp.OpSendDocument, reqID+1,
			ippGroup(ipp.DelimiterOperation, ippOpAttrs(
				ippReqInteger("job-id", jobID),
				ippReqBool("last-document", true),
				ippReqMime("document-format", "application/pdf"),
			)...)), makeTestPDF(1))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		if id := ippResponseJobID(t, resp); id != jobID {
			t.Errorf("orientation %d: Send-Document job-id = %d, want %d", orientation, id, jobID)
		}
		if uri := ippResponseJobURI(t, resp); uri != printerURI+"/"+strconv.Itoa(int(jobID)) {
			t.Errorf("orientation %d: job-uri = %q", orientation, uri)
		}
		j := env.ippJobByID(jobID)
		if j.Options != (protocol.Options{Paper: protocol.PaperA4, Copies: 1, Color: true}) {
			t.Errorf("orientation %d: options = %+v, want A4 1 colour", orientation, j.Options)
		}
		clock.Tick(2 * time.Minute)
	}
	logs := env.logs.String()
	for _, secret := range []string{token, sampleUser, "member-001"} {
		if strings.Contains(logs, secret) {
			t.Errorf("service logs contain private value %q", secret)
		}
	}
	env.ippAssertNoTempFiles()
}

// TestIPPMacSequence follows two hand-built macOS print sequences in arrival
// order, including the second print's Get-Job-Attributes before its document.
func TestIPPMacSequence(t *testing.T) {
	env, clock := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	version20 := func(req *ipp.Request) *ipp.Request {
		req.Version = ipp.Version{Major: 2, Minor: 0}
		return req
	}
	validPDF := func(size int) []byte {
		pdf := makeTestPDF(1)
		if len(pdf) > size {
			t.Fatalf("base PDF is %d bytes, larger than requested %d", len(pdf), size)
		}
		return append(pdf, bytes.Repeat([]byte(" "), size-len(pdf))...)
	}
	pdfs := [][]byte{validPDF(11283), validPDF(11305)}
	wantOptions := []protocol.Options{
		{Paper: protocol.PaperA4, Copies: 2, Color: true, Duplex: true},
		{Paper: protocol.PaperA4, Copies: 3},
	}
	attrs := []ipp.Attribute{
		ippReqName("job-name", "Harbour House sample one"),
		ippReqKeyword("print-color-mode", "color"),
		ippReqAttr(ipp.TagEnum, "print-quality", ippIntValue(4)),
		ippReqKeyword("sides", "two-sided-long-edge"),
		ippReqInteger("copies", 2),
	}

	// Print 1: GPA 1, GPA 1, Validate 2, GPA 3, Create 4, Send 5,
	// GPA 6, Get-Job 7, GPA 8.
	for _, reqID := range []int32{1, 1} {
		_, _, resp := ippDo(t, env, token, version20(ippGetPrinterRequest(reqID)))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	}
	_, _, resp := ippDo(t, env, token, version20(ippValidateJobRequest(2, "application/pdf", attrs...)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	_, _, resp = ippDo(t, env, token, version20(ippGetPrinterRequest(3)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	_, _, resp = ippDo(t, env, token, version20(ippCreateJobRequest(4, "application/pdf", attrs...)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 1 {
		t.Fatalf("first Create-Job returned job-id %d, want 1", id)
	}
	_, _, resp = ippDoDoc(t, env, token, version20(ippSendDocumentRequest(5, 1, true, "application/pdf")), pdfs[0])
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 1 {
		t.Errorf("first Send-Document returned job-id %d, want 1", id)
	}
	_, _, resp = ippDo(t, env, token, version20(ippGetPrinterRequest(6)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	_, _, resp = ippDo(t, env, token, version20(ippGetJobRequest(7, 1)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	assertQueuedJob := func(resp *ipp.Response, id int32, want protocol.Options) {
		g := ippJobGroup(t, resp)
		if state, ok := g.Enum("job-state"); !ok || state != 3 {
			t.Errorf("job %d state = (%d, %v), want pending (3)", id, state, ok)
		}
		if reasons := ippStringsAttr(t, g, "job-state-reasons"); len(reasons) != 1 || reasons[0] != "none" {
			t.Errorf("job %d queued reasons = %v, want none", id, reasons)
		}
		if j := env.ippJobByID(id); j.Options != want {
			t.Errorf("job %d options = %+v, want %+v", id, j, want)
		}
	}
	assertQueuedJob(resp, 1, wantOptions[0])
	_, _, resp = ippDo(t, env, token, version20(ippGetPrinterRequest(8)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)

	// Print 2: GPA 1, Validate 2, GPA 3, Create 4, Get-Job 6 before
	// Send 5, then GPA 7, Get-Job 8, GPA 9.
	_, _, resp = ippDo(t, env, token, version20(ippGetPrinterRequest(1)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	attrs = []ipp.Attribute{
		ippReqName("job-name", "Harbour House sample two"),
		ippReqKeyword("print-color-mode", "monochrome"),
		ippReqAttr(ipp.TagEnum, "print-quality", ippIntValue(5)),
		ippReqKeyword("sides", "one-sided"),
		ippReqInteger("copies", 3),
	}
	_, _, resp = ippDo(t, env, token, version20(ippValidateJobRequest(2, "application/pdf", attrs...)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	_, _, resp = ippDo(t, env, token, version20(ippGetPrinterRequest(3)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	_, _, resp = ippDo(t, env, token, version20(ippCreateJobRequest(4, "application/pdf", attrs...)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 2 {
		t.Fatalf("second Create-Job returned job-id %d, want 2", id)
	}
	_, _, resp = ippDo(t, env, token, version20(ippGetJobRequest(6, 2)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	waiting := ippJobGroup(t, resp)
	if state, ok := waiting.Enum("job-state"); !ok || state != 3 {
		t.Errorf("waiting job state = (%d, %v), want pending (3)", state, ok)
	}
	if reasons := ippStringsAttr(t, waiting, "job-state-reasons"); len(reasons) != 1 || reasons[0] != "job-incoming" {
		t.Errorf("waiting job reasons = %v, want job-incoming", reasons)
	}
	_, _, resp = ippDoDoc(t, env, token, version20(ippSendDocumentRequest(5, 2, true, "application/pdf")), pdfs[1])
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 2 {
		t.Errorf("second Send-Document returned job-id %d, want 2", id)
	}
	_, _, resp = ippDo(t, env, token, version20(ippGetPrinterRequest(7)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	_, _, resp = ippDo(t, env, token, version20(ippGetJobRequest(8, 2)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	assertQueuedJob(resp, 2, wantOptions[1])
	_, _, resp = ippDo(t, env, token, version20(ippGetPrinterRequest(9)))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if got := len(env.ippJobs()); got != 2 {
		t.Fatalf("two Mac prints queued %d jobs, want 2", got)
	}
	for i, wantSize := range []int{11283, 11305} {
		j := env.ippJobByID(int32(i + 1))
		if j.Size != int64(wantSize) {
			t.Errorf("job %d stored size = %+v, want %d", i+1, j, wantSize)
		}
	}
	for _, sampleName := range []string{"Harbour House sample one", "Harbour House sample two"} {
		if strings.Contains(env.logs.String(), sampleName) {
			t.Errorf("service logs contain sample job name %q", sampleName)
		}
	}
	clock.Tick(time.Second)
	env.ippAssertNoTempFiles()
}

func TestIPPStatePersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	env := newIPPEnvInDir(t, dir, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	printerURI := "https://prints.harbour-house.example/print/" + token
	const (
		markerDoc  = "Harbour-House-private-document-marker"
		markerName = "Harbour-House-private-file-name.pdf"
	)
	pdf := append(makeTestPDF(1), []byte("\n%"+markerDoc+"\n")...)

	jobID := ippPrintJob(t, env, token, 5, pdf, ippReqName("job-name", markerName))
	if jobID != 1 {
		t.Fatalf("first Print-Job job-id = %d, want 1", jobID)
	}
	_, _, resp := ippDo(t, env, token, ippCreateJobRequest(6, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 2 {
		t.Fatalf("Create-Job job-id = %d, want 2", id)
	}
	snap := env.ippSnapshot()
	if snap.jobs != 1 || snap.files != 1 || snap.replays != 1 || snap.pending != 1 || snap.nextID != 3 {
		t.Fatalf("before restart snapshot = %+v", snap)
	}

	// The stored IPP state holds no token, document name or document content.
	stateData, err := os.ReadFile(filepath.Join(dir, "ipp_state.json"))
	if err != nil {
		t.Fatalf("read ipp_state.json error = %v", err)
	}
	for _, secret := range []string{token, markerDoc, markerName} {
		if bytes.Contains(stateData, []byte(secret)) {
			t.Errorf("ipp_state.json contains private value %q", secret)
		}
	}

	// Restart the service on the same data folder.
	env2 := newIPPEnvInDir(t, dir, nil)
	// The address token still works.
	_, _, resp = ippDo(t, env2, token, ippGetPrinterRequest(1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	ippPrinterGroup(t, resp)

	// A retry of the first Print-Job returns the same job and stores nothing.
	before := env2.ippSnapshot()
	_, _, resp = ippDoDoc(t, env2, token, ippPrintJobRequest(5, "application/pdf", ippReqName("job-name", markerName)), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 1 {
		t.Errorf("Print-Job retry after restart job-id = %d, want 1", id)
	}
	if uri := ippResponseJobURI(t, resp); uri != printerURI+"/1" {
		t.Errorf("Print-Job retry after restart job-uri = %q, want %q", uri, printerURI+"/1")
	}
	env2.ippAssertSnapshotUnchanged(before, "Print-Job retry after restart")
	if before.jobs != 1 || before.files != 1 || before.replays != 1 || before.pending != 1 || before.nextID != 3 {
		t.Errorf("after restart snapshot = %+v, want 1 job, 1 file, 1 replay, 1 pending, next id 3", before)
	}

	// The job-id mapping survived: Get-Job-Attributes works for job 1.
	_, _, resp = ippDo(t, env2, token, ippGetJobRequest(2, 1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	g := ippJobGroup(t, resp)
	if v, ok := g.URI("job-uri"); !ok || v != printerURI+"/1" {
		t.Errorf("job-uri after restart = (%q, %v), want %q", v, ok, printerURI+"/1")
	}
	if v, ok := g.Enum("job-state"); !ok || v != 3 {
		t.Errorf("job-state after restart = (%d, %v), want 3", v, ok)
	}

	// New jobs continue from the persisted counter.
	jobID = ippPrintJob(t, env2, token, 7, makeTestPDF(1))
	if jobID != 3 {
		t.Errorf("Print-Job after restart job-id = %d, want 3", jobID)
	}
	_, _, resp = ippDo(t, env2, token, ippGetJobsRequest(3, ""))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if got := ippJobIDsInResponse(t, resp); !ippSameIDs(got, []int32{3, 2, 1}) {
		t.Errorf("Get-Jobs after restart ids = %v, want [3 2 1]", got)
	}

	// A repeated Create-Job gets a fresh reservation; the original pending job
	// still survives restart and can accept its document.
	_, _, resp = ippDo(t, env2, token, ippCreateJobRequest(6, "application/pdf"))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 4 {
		t.Errorf("Create-Job retry after restart job-id = %d, want 4", id)
	}
	if snap := env2.ippSnapshot(); snap.pending != 2 {
		t.Errorf("pending after restart = %d, want 2", snap.pending)
	}
	_, _, resp = ippDoDoc(t, env2, token, ippSendDocumentRequest(8, 2, true, ""), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if id := ippResponseJobID(t, resp); id != 2 {
		t.Errorf("Send-Document after Create-Job restart job-id = %d, want 2", id)
	}
	if snap := env2.ippSnapshot(); snap.pending != 1 || snap.jobs != 3 {
		t.Errorf("after Send-Document following restart = %+v, want 1 pending, 3 jobs", snap)
	}
	env2.ippAssertNoTempFiles()
	env.ippAssertNoTempFiles()
}

func TestIPPSendDocumentSidesClearsDuplexBinding(t *testing.T) {
	env, _ := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	pdf := makeTestPDF(1)

	cases := []struct {
		name     string
		create   []ipp.Attribute
		send     []ipp.Attribute
		wantOpts protocol.Options
	}{
		{
			name:     "short-edge base then one-sided",
			create:   []ipp.Attribute{ippReqKeyword("sides", "two-sided-short-edge")},
			send:     []ipp.Attribute{ippReqKeyword("sides", "one-sided")},
			wantOpts: protocol.Options{Paper: protocol.PaperA4, Copies: 1, Color: false},
		},
		{
			name:     "short-edge base then long-edge",
			create:   []ipp.Attribute{ippReqKeyword("sides", "two-sided-short-edge")},
			send:     []ipp.Attribute{ippReqKeyword("sides", "two-sided-long-edge")},
			wantOpts: protocol.Options{Paper: protocol.PaperA4, Copies: 1, Color: false, Duplex: true},
		},
		{
			name:     "long-edge base then short-edge",
			create:   []ipp.Attribute{ippReqKeyword("sides", "two-sided-long-edge")},
			send:     []ipp.Attribute{ippReqKeyword("sides", "two-sided-short-edge")},
			wantOpts: protocol.Options{Paper: protocol.PaperA4, Copies: 1, Color: false, Duplex: true, DuplexBinding: "short-edge"},
		},
		{
			name:     "short-edge base kept when Send-Document has no sides",
			create:   []ipp.Attribute{ippReqKeyword("sides", "two-sided-short-edge")},
			wantOpts: protocol.Options{Paper: protocol.PaperA4, Copies: 1, Color: false, Duplex: true, DuplexBinding: "short-edge"},
		},
	}
	for i, tc := range cases {
		reqID := int32(i*10 + 1)
		_, _, resp := ippDo(t, env, token, ippCreateJobRequest(reqID, "application/pdf", tc.create...))
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		jobID := ippResponseJobID(t, resp)
		_, _, resp = ippDoDoc(t, env, token, ippSendDocumentRequest(reqID+1, jobID, true, "", tc.send...), pdf)
		ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
		job := env.ippJobByID(jobID)
		if job.Options != tc.wantOpts {
			t.Errorf("%s: stored options = %+v, want %+v", tc.name, job.Options, tc.wantOpts)
		}
	}
}

func TestIPPPrintJobReplayKeyIncludesDuplexBinding(t *testing.T) {
	env, _ := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	pdf := makeTestPDF(1)

	// Same address, request-id and document: changing only the duplex binding
	// must make a new job instead of replaying the short-edge job.
	_, _, resp := ippDoDoc(t, env, token, ippPrintJobRequest(1, "application/pdf",
		ippReqKeyword("sides", "two-sided-short-edge"),
	), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	firstID := ippResponseJobID(t, resp)
	if got := env.ippJobByID(firstID).Options.DuplexBinding; got != "short-edge" {
		t.Fatalf("first job duplex binding = %q, want short-edge", got)
	}

	_, _, resp = ippDoDoc(t, env, token, ippPrintJobRequest(1, "application/pdf",
		ippReqKeyword("sides", "two-sided-long-edge"),
	), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	secondID := ippResponseJobID(t, resp)
	if secondID == firstID {
		t.Fatalf("long-edge request replayed the short-edge job %d", firstID)
	}
	second := env.ippJobByID(secondID).Options
	if !second.Duplex || second.DuplexBinding != "" {
		t.Fatalf("second job options = %+v, want long-edge with no binding", second)
	}

	// The same binding still replays.
	before := env.ippSnapshot()
	_, _, resp = ippDoDoc(t, env, token, ippPrintJobRequest(1, "application/pdf",
		ippReqKeyword("sides", "two-sided-long-edge"),
	), pdf)
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	if got := ippResponseJobID(t, resp); got != secondID {
		t.Errorf("repeat long-edge job-id = %d, want %d", got, secondID)
	}
	env.ippAssertSnapshotUnchanged(before, "same duplex binding replay")
}

func TestIPPParseCollectionMalformed(t *testing.T) {
	oldStyle := []byte{byte(ipp.TagKeyword), 0, 15}
	oldStyle = append(oldStyle, []byte("media-size-name")...)
	oldStyle = append(oldStyle, 0, 16)
	oldStyle = append(oldStyle, []byte("iso_a3_297x420mm")...)

	truncated := []byte{0x4A, 0, 0, 0, 15, 'm'}

	var tooMany []byte
	for i := 0; i < 65; i++ {
		tooMany = append(tooMany, ippCollectionMember(ipp.TagKeyword, "media-type", []byte("stationery"))...)
	}
	tooMany = append(tooMany, byte(ipp.TagEndCollection), 0, 0, 0, 0)

	deep := ippCollectionBody(ippCollectionMember(ipp.TagKeyword, "media-type", []byte("stationery")))
	for i := 0; i < 17; i++ {
		deep = ippCollectionBody(ippCollectionMemberCollection("media-size", deep))
	}

	cases := []struct {
		name string
		body []byte
	}{
		{"old-style member without memberAttrName", oldStyle},
		{"truncated memberAttrName", truncated},
		{"more than 64 members", tooMany},
		{"depth over 16", deep},
	}
	env, _ := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	pdf := makeTestPDF(1)
	for i, tc := range cases {
		if members, ok := parseIPPCollection(tc.body); ok {
			t.Errorf("%s: parseIPPCollection accepted %d members", tc.name, len(members))
		}
		before := env.ippSnapshot()
		req := ippPrintJobRequest(int32(i+1), "application/pdf",
			ipp.Attribute{Tag: ipp.TagBegCollection, Name: "media-col", Values: [][]byte{tc.body}})
		_, _, resp := ippDoDoc(t, env, token, req, pdf)
		if resp.Status != ipp.StatusClientErrorAttributesOrValuesNotSupported &&
			resp.Status != ipp.StatusClientErrorBadRequest {
			t.Errorf("%s: status = 0x%04X, want 0x040B or 0x0400", tc.name, uint16(resp.Status))
		}
		env.ippAssertSnapshotUnchanged(before, tc.name)
		env.ippAssertNoStoredJob(tc.name)
	}
	env.ippAssertNoTempFiles()
}

func TestMemberUploadShortEdgeSides(t *testing.T) {
	env := newTestEnv(t, nil)
	memberCookie := env.memberCookie("member-001", "harbour-front")
	env.uploadOK(memberCookie, uploadOpts{
		printer: "harbour-front",
		sides:   "two-sided-short-edge",
		pdf:     makeTestPDF(2),
	})
	jobs := env.jobsFor("member-001")
	if len(jobs) != 1 {
		t.Fatalf("job count = %d, want 1", len(jobs))
	}
	if !jobs[0].Options.Duplex || jobs[0].Options.DuplexBinding != "short-edge" {
		t.Errorf("stored options = %+v, want duplex with short-edge binding", jobs[0].Options)
	}
}

func TestIPPShortEdgeClaimCarriesDuplexBinding(t *testing.T) {
	env, _ := newIPPClockEnv(t, nil)
	token := env.ippNewAddress("member-001", "harbour-front")
	_, _, resp := ippDoDoc(t, env, token, ippPrintJobRequest(1, "application/pdf",
		ippReqKeyword("sides", "two-sided-short-edge"),
	), makeTestPDF(1))
	ippExpectStatus(t, resp, ipp.StatusSuccessfulOK)
	jobID := ippResponseJobID(t, resp)

	httpResp, claimed, body := env.claim(testPCFrontToken, "harbour-front-pc", 0)
	if httpResp.StatusCode != http.StatusOK || claimed == nil {
		t.Fatalf("claim status = %d, want 200 (body %s)", httpResp.StatusCode, body)
	}
	if claimed.JobID != env.ippJobByID(jobID).ID {
		t.Errorf("claimed job = %q, want %q", claimed.JobID, env.ippJobByID(jobID).ID)
	}
	if !claimed.Duplex || claimed.DuplexBinding != "short-edge" {
		t.Errorf("claimed duplex = %v binding = %q, want true and short-edge", claimed.Duplex, claimed.DuplexBinding)
	}
	if !bytes.Contains(body, []byte(`"duplex_binding":"short-edge"`)) {
		t.Errorf("claim JSON = %s, want duplex_binding short-edge", body)
	}
}
