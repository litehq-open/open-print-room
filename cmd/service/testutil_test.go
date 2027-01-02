package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

const (
	testPassSecret     = "test-pass-secret-for-unit-tests-0123456789"
	testConnectedToken = "connected-test-token"
	testPCFrontToken   = "pc-front-test-token"
	testPCCopyToken    = "pc-copy-test-token"
	testAdminPassword  = "admin-test-password"
)

var (
	testAdminHashOnce  sync.Once
	testAdminHashValue string
	testAdminHashErr   error
)

// cachedTestAdminHash hashes the test password once so the suite does not
// repeat the 600,000 PBKDF2 rounds for every test environment.
func cachedTestAdminHash(t *testing.T) string {
	t.Helper()
	testAdminHashOnce.Do(func() {
		testAdminHashValue, testAdminHashErr = hashPassword(testAdminPassword)
	})
	if testAdminHashErr != nil {
		t.Fatalf("hashPassword() error = %v", testAdminHashErr)
	}
	return testAdminHashValue
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type testEnv struct {
	t       *testing.T
	svc     *Service
	srv     *http.Server
	ln      net.Listener
	baseURL string
	client  *http.Client
	logs    *syncBuffer
	cfg     Config
	dir     string
}

func testConfig(t *testing.T, dir string) Config {
	t.Helper()
	hash := cachedTestAdminHash(t)
	return Config{
		Listen:                     "127.0.0.1:0",
		Cert:                       filepath.Join("testdata", "cert.pem"),
		Key:                        filepath.Join("testdata", "key.pem"),
		DataDir:                    dir,
		PublicURL:                  "https://prints.harbour-house.example",
		ConnectedSystemTokenSHA256: protocol.HashToken(testConnectedToken),
		PassSecret:                 testPassSecret,
		AdminPasswordHash:          hash,
		SessionLifetime:            "8h",
		Retention:                  "24h",
		SweepInterval:              "1h",
		BuildingTimeZone:           "UTC",
		PrintPCs: []PrintPCConfig{
			{ID: "harbour-front-pc", Printer: "harbour-front", TokenSHA256: protocol.HashToken(testPCFrontToken)},
			{ID: "harbour-copy-pc", Printer: "harbour-copy", TokenSHA256: protocol.HashToken(testPCCopyToken)},
		},
		People: []string{"member-001", "member-002"},
		Printers: []protocol.Printer{
			{ID: "harbour-front", Name: "Front office", Paper: []string{"A4", "A3"}, Color: true, Duplex: true, PDFDirect: true},
			{ID: "harbour-copy", Name: "Copy room", Paper: []string{"A4"}, Color: false, Duplex: false, PDFDirect: true},
			{ID: "harbour-legacy", Name: "Back office", Paper: []string{"A4"}, Color: false, Duplex: false, PDFDirect: false},
		},
	}
}

func testCertPool(t *testing.T) *x509.CertPool {
	t.Helper()
	pemData, err := os.ReadFile(filepath.Join("testdata", "cert.pem"))
	if err != nil {
		t.Fatalf("read test certificate: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemData) {
		t.Fatal("test certificate could not be added to the pool")
	}
	return pool
}

func newTestEnv(t *testing.T, modify func(*Config)) *testEnv {
	t.Helper()
	return newTestEnvInDir(t, t.TempDir(), modify)
}

func newTestEnvInDir(t *testing.T, dir string, modify func(*Config)) *testEnv {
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
	srv, err := newHTTPServer(cfg, svc.Handler())
	if err != nil {
		t.Fatalf("newHTTPServer() error = %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	go func() {
		_ = srv.ServeTLS(ln, "", "")
	}()
	t.Cleanup(func() {
		svc.Close()
		_ = srv.Close()
		_ = ln.Close()
	})
	pool := testCertPool(t)
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	t.Cleanup(client.CloseIdleConnections)
	return &testEnv{
		t:       t,
		svc:     svc,
		srv:     srv,
		ln:      ln,
		baseURL: "https://" + ln.Addr().String(),
		client:  client,
		logs:    logs,
		cfg:     cfg,
		dir:     dir,
	}
}

func (e *testEnv) do(method, path, cookie string, headers map[string]string, body io.Reader, contentType string) (*http.Response, []byte) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.baseURL+path, body)
	if err != nil {
		e.t.Fatalf("NewRequest() error = %v", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s error = %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("read response body error = %v", err)
	}
	return resp, data
}

func (e *testEnv) doForm(method, path, cookie string, values url.Values) (*http.Response, []byte) {
	e.t.Helper()
	return e.do(method, path, cookie, nil, strings.NewReader(values.Encode()), "application/x-www-form-urlencoded")
}

func findSetCookie(resp *http.Response, name string) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func (e *testEnv) enter(pass string) (*http.Response, []byte) {
	e.t.Helper()
	return e.doForm(http.MethodPost, "/enter", "", url.Values{"pass": {pass}})
}

func signTestPass(t *testing.T, person string, printers []string, exp int64, jti string) string {
	t.Helper()
	pass, err := protocol.SignPass([]byte(testPassSecret), protocol.PassPayload{
		V:        protocol.PassVersion,
		Person:   person,
		Printers: printers,
		Exp:      exp,
		JTI:      jti,
	})
	if err != nil {
		t.Fatalf("SignPass() error = %v", err)
	}
	return pass
}

func (e *testEnv) memberCookie(person string, printers ...string) string {
	e.t.Helper()
	return e.memberCookieAt(person, time.Now(), printers...)
}

func (e *testEnv) memberCookieAt(person string, now time.Time, printers ...string) string {
	e.t.Helper()
	jti, err := randomHex(16)
	if err != nil {
		e.t.Fatalf("randomHex() error = %v", err)
	}
	pass := signTestPass(e.t, person, printers, now.Add(5*time.Minute).Unix(), jti)
	resp, body := e.enter(pass)
	if resp.StatusCode != http.StatusSeeOther {
		e.t.Fatalf("enter status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	c := findSetCookie(resp, cookieMember)
	if c == nil || c.Value == "" {
		e.t.Fatalf("enter did not set the %s cookie", cookieMember)
	}
	return cookieMember + "=" + c.Value
}

var csrfFieldRE = regexp.MustCompile(`name="csrf" value="([^"]+)"`)
var uploadIDFieldRE = regexp.MustCompile(`name="upload_id" value="([^"]+)"`)

func extractUploadID(t *testing.T, body []byte) string {
	t.Helper()
	m := uploadIDFieldRE.FindSubmatch(body)
	if len(m) != 2 || len(m[1]) == 0 {
		t.Fatalf("no upload_id field in page: %s", body)
	}
	return string(m[1])
}

func extractCSRF(t *testing.T, body []byte) string {
	t.Helper()
	m := csrfFieldRE.FindSubmatch(body)
	if len(m) != 2 {
		t.Fatalf("no csrf field in page: %s", body)
	}
	return string(m[1])
}

func (e *testEnv) adminLoginPending() (cookie, csrf string) {
	e.t.Helper()
	resp, body := e.do(http.MethodGet, "/admin/login", "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("GET /admin/login status = %d, want 200", resp.StatusCode)
	}
	pending := findSetCookie(resp, cookieAdminLogin)
	if pending == nil || pending.Value == "" {
		e.t.Fatalf("GET /admin/login did not set a pending cookie")
	}
	return cookieAdminLogin + "=" + pending.Value, extractCSRF(e.t, body)
}

func (e *testEnv) adminLogin() (adminCookie, csrf string) {
	e.t.Helper()
	resp, body := e.do(http.MethodGet, "/admin/login", "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("GET /admin/login status = %d, want 200", resp.StatusCode)
	}
	pending := findSetCookie(resp, cookieAdminLogin)
	if pending == nil || pending.Value == "" {
		e.t.Fatalf("GET /admin/login did not set a pending cookie")
	}
	loginCSRF := extractCSRF(e.t, body)
	resp, body = e.doForm(http.MethodPost, "/admin/login", cookieAdminLogin+"="+pending.Value, url.Values{
		"password": {testAdminPassword},
		"csrf":     {loginCSRF},
	})
	if resp.StatusCode != http.StatusSeeOther {
		e.t.Fatalf("POST /admin/login status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	c := findSetCookie(resp, cookieAdmin)
	if c == nil || c.Value == "" {
		e.t.Fatalf("admin login did not set the %s cookie", cookieAdmin)
	}
	adminCookie = cookieAdmin + "=" + c.Value
	resp, body = e.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("GET /admin status = %d, want 200", resp.StatusCode)
	}
	return adminCookie, extractCSRF(e.t, body)
}

type uploadOpts struct {
	printer  string
	copies   string
	color    string
	sides    string
	duplex   string
	paper    string
	pdf      []byte
	filename string
	uploadID string
}

func (e *testEnv) upload(memberCookie string, o uploadOpts) (*http.Response, []byte) {
	e.t.Helper()
	if o.printer == "" {
		o.printer = "harbour-front"
	}
	if o.copies == "" {
		o.copies = "1"
	}
	if o.color == "" {
		o.color = "false"
	}
	if o.duplex == "" {
		o.duplex = "false"
	}
	if o.paper == "" {
		o.paper = "A4"
	}
	if o.filename == "" {
		o.filename = "document.pdf"
	}
	if o.uploadID == "" {
		n, err := randomHex(16)
		if err != nil {
			e.t.Fatalf("randomHex() error = %v", err)
		}
		o.uploadID = n
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("upload_id", o.uploadID)
	_ = mw.WriteField("printer", o.printer)
	_ = mw.WriteField("copies", o.copies)
	_ = mw.WriteField("color", o.color)
	if o.sides != "" {
		_ = mw.WriteField("sides", o.sides)
	}
	_ = mw.WriteField("duplex", o.duplex)
	_ = mw.WriteField("paper", o.paper)
	fw, err := mw.CreateFormFile("file", o.filename)
	if err != nil {
		e.t.Fatalf("CreateFormFile() error = %v", err)
	}
	if _, err := fw.Write(o.pdf); err != nil {
		e.t.Fatalf("write form file error = %v", err)
	}
	if err := mw.Close(); err != nil {
		e.t.Fatalf("close multipart writer error = %v", err)
	}
	return e.do(http.MethodPost, "/jobs", memberCookie, nil, &buf, mw.FormDataContentType())
}

func (e *testEnv) uploadOK(memberCookie string, o uploadOpts) {
	e.t.Helper()
	resp, body := e.upload(memberCookie, o)
	if resp.StatusCode != http.StatusSeeOther {
		e.t.Fatalf("upload status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	if loc := resp.Header.Get("Location"); loc != "/" {
		e.t.Fatalf("upload Location = %q, want /", loc)
	}
}

func (e *testEnv) claim(token, pcID string, wait int) (*http.Response, *protocol.Job, []byte) {
	e.t.Helper()
	body, err := json.Marshal(protocol.ClaimRequest{PrintPC: pcID, WaitSeconds: wait})
	if err != nil {
		e.t.Fatalf("json.Marshal() error = %v", err)
	}
	resp, data := e.do(http.MethodPost, "/print-pc/v1/claim", "", map[string]string{"Authorization": "Bearer " + token}, bytes.NewReader(body), "application/json")
	if resp.StatusCode != http.StatusOK {
		return resp, nil, data
	}
	var job protocol.Job
	if err := json.Unmarshal(data, &job); err != nil {
		e.t.Fatalf("claim body is not JSON: %v", err)
	}
	return resp, &job, data
}

func (e *testEnv) claimOK(token, pcID string) protocol.Job {
	e.t.Helper()
	resp, job, body := e.claim(token, pcID, 0)
	if resp.StatusCode != http.StatusOK || job == nil {
		e.t.Fatalf("claim status = %d, want 200 with a job (body %s)", resp.StatusCode, body)
	}
	return *job
}

func (e *testEnv) report(token, jobID string, rep protocol.Report) (*http.Response, []byte) {
	e.t.Helper()
	body, err := json.Marshal(rep)
	if err != nil {
		e.t.Fatalf("json.Marshal() error = %v", err)
	}
	return e.do(http.MethodPost, "/print-pc/v1/jobs/"+jobID+"/report", "", map[string]string{"Authorization": "Bearer " + token}, bytes.NewReader(body), "application/json")
}

func (e *testEnv) state(token, jobID string) (*http.Response, protocol.JobState, []byte) {
	e.t.Helper()
	resp, data := e.do(http.MethodGet, "/print-pc/v1/jobs/"+jobID+"/state", "", map[string]string{"Authorization": "Bearer " + token}, nil, "")
	var st protocol.JobState
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(data, &st); err != nil {
			e.t.Fatalf("state body is not JSON: %v", err)
		}
	}
	return resp, st, data
}

func (e *testEnv) file(token, jobID string) (*http.Response, []byte) {
	e.t.Helper()
	return e.do(http.MethodGet, "/print-pc/v1/jobs/"+jobID+"/file", "", map[string]string{"Authorization": "Bearer " + token}, nil, "")
}

func decodeAPIError(t *testing.T, body []byte) protocol.Error {
	t.Helper()
	var out protocol.Error
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("error body is not JSON: %v (body %s)", err, body)
	}
	return out
}

func intPtr(n int) *int {
	return &n
}

// makeTestPDF builds a small valid PDF with the given number of pages.
func makeTestPDF(pages int) []byte {
	if pages < 1 {
		pages = 1
	}
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n%\xE2\xE3\xCF\xD3\n")
	offsets := make([]int, 0, pages+3)
	writeObj := func(num int, body string) {
		offsets = append(offsets, buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", num, body)
	}
	contentObj := pages + 3
	var kids bytes.Buffer
	for i := 0; i < pages; i++ {
		if i > 0 {
			kids.WriteByte(' ')
		}
		fmt.Fprintf(&kids, "%d 0 R", i+3)
	}
	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	writeObj(2, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", kids.String(), pages))
	for i := 0; i < pages; i++ {
		writeObj(i+3, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Contents %d 0 R >>", contentObj))
	}
	writeObj(contentObj, "<< /Length 0 >>\nstream\n\nendstream")
	xrefOff := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", pages+4)
	buf.WriteString("0000000000 65535 f \n")
	for _, off := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n", pages+4, xrefOff)
	buf.WriteString("%%EOF\n")
	return buf.Bytes()
}

func makeLockedTestPDF() []byte {
	pdf := makeTestPDF(1)
	return bytes.Replace(pdf, []byte("trailer\n<< /Size"), []byte("trailer\n<< /Encrypt 1 0 R /Size"), 1)
}

func (e *testEnv) jobFiles() []string {
	e.t.Helper()
	entries, err := os.ReadDir(filepath.Join(e.dir, "files"))
	if err != nil {
		e.t.Fatalf("ReadDir(files) error = %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	return names
}
