package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

const (
	samplePassSecretValue = "replace-with-the-shared-pass-signing-secret"
	sampleTokenHashValue  = "9dcd971cea69d952e9d2eb31f8faaab76d535fe12099d4db409682f001aabd13"
	sampleAdminHashValue  = "pbkdf2-sha256$100000$c2FtcGxlLXNhbHQtMTZieQ$dBvEFxZdee6Of3KPKm/SSqzO6t5ivhwyoiOqTcnSZS4"
)

func TestServiceRefusesSampleWeakAndDuplicateSecrets(t *testing.T) {
	cases := []struct {
		name   string
		modify func(*Config)
	}{
		{"sample pass secret", func(c *Config) { c.PassSecret = samplePassSecretValue }},
		{"placeholder pass secret", func(c *Config) { c.PassSecret = "REPLACE-WITH-RANDOM-PASS-SECRET" }},
		{"short pass secret", func(c *Config) { c.PassSecret = "short" }},
		{"31 character pass secret", func(c *Config) { c.PassSecret = strings.Repeat("a", 31) }},
		{"sample connected token hash", func(c *Config) { c.ConnectedSystemTokenSHA256 = sampleTokenHashValue }},
		{"sample print PC token hash", func(c *Config) { c.PrintPCs[0].TokenSHA256 = sampleTokenHashValue }},
		{"placeholder token hash", func(c *Config) { c.ConnectedSystemTokenSHA256 = "REPLACE-WITH-SHA256-HEX-OF-CONNECTED-SYSTEM-TOKEN" }},
		{"sample admin password hash", func(c *Config) { c.AdminPasswordHash = sampleAdminHashValue }},
		{"placeholder admin password hash", func(c *Config) { c.AdminPasswordHash = "REPLACE-WITH-PBKDF2-SHA256-ADMIN-PASSWORD-HASH" }},
		{"duplicate print PC token hashes", func(c *Config) { c.PrintPCs[1].TokenSHA256 = c.PrintPCs[0].TokenSHA256 }},
		{"duplicate connected and print PC token hashes", func(c *Config) {
			c.ConnectedSystemTokenSHA256 = c.PrintPCs[0].TokenSHA256
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t, t.TempDir())
			tc.modify(&cfg)
			if _, err := NewService(cfg, nil); err == nil {
				t.Fatalf("NewService() with %s = nil error, want refusal", tc.name)
			}
		})
	}

	// Fresh generated values start.
	cfg := testConfig(t, t.TempDir())
	secret, err := generateSecret()
	if err != nil {
		t.Fatalf("generateSecret() error = %v", err)
	}
	token, err := protocol.NewToken()
	if err != nil {
		t.Fatalf("NewToken() error = %v", err)
	}
	hash, err := hashPassword("fresh-admin-password")
	if err != nil {
		t.Fatalf("hashPassword() error = %v", err)
	}
	cfg.PassSecret = secret
	cfg.ConnectedSystemTokenSHA256 = protocol.HashToken(token)
	cfg.PrintPCs[0].TokenSHA256 = protocol.HashToken(token + "-pc")
	cfg.AdminPasswordHash = hash
	svc, err := NewService(cfg, nil)
	if err != nil {
		t.Fatalf("NewService() with fresh generated values error = %v", err)
	}
	svc.Close()
}

func TestExampleConfigCannotStart(t *testing.T) {
	cfg, err := loadConfig("config.example.json")
	if err != nil {
		t.Fatalf("loadConfig(config.example.json) error = %v", err)
	}
	cfg.DataDir = t.TempDir()
	if _, err := NewService(cfg, nil); err == nil {
		t.Fatal("NewService() with the example config = nil error, want refusal")
	}
}

func TestGeneratorOutputFormat(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 2; i++ {
		var out, errOut bytes.Buffer
		if code := run([]string{"-gen-secret"}, strings.NewReader(""), &out, &errOut); code != 0 {
			t.Fatalf("-gen-secret exit code = %d, stderr %s", code, errOut.String())
		}
		secret := strings.TrimSpace(out.String())
		if len(secret) < minPassSecretLength {
			t.Errorf("generated secret length = %d, want at least %d", len(secret), minPassSecretLength)
		}
		raw, err := base64.RawURLEncoding.DecodeString(secret)
		if err != nil || len(raw) != 32 {
			t.Errorf("generated secret is not 32 random bytes in base64url: %q (err %v)", secret, err)
		}
		if isPlaceholderValue(secret) || samplePassSecrets[secret] {
			t.Errorf("generated secret looks like a sample: %q", secret)
		}
		if seen[secret] {
			t.Errorf("generated secret repeated: %q", secret)
		}
		seen[secret] = true
	}

	var out, errOut bytes.Buffer
	if code := run([]string{"-gen-token"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("-gen-token exit code = %d, stderr %s", code, errOut.String())
	}
	token := strings.TrimSpace(out.String())
	if len(token) < 32 {
		t.Errorf("generated token length = %d, want at least 32", len(token))
	}
	if raw, err := base64.RawURLEncoding.DecodeString(token); err != nil || len(raw) < 32 {
		t.Errorf("generated token is not base64url of at least 32 bytes: %q (err %v)", token, err)
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{"-hash-token"}, strings.NewReader("token-value\n"), &out, &errOut); code != 0 {
		t.Fatalf("-hash-token exit code = %d, stderr %s", code, errOut.String())
	}
	if got, want := strings.TrimSpace(out.String()), protocol.HashToken("token-value"); got != want {
		t.Errorf("-hash-token = %q, want %q", got, want)
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{"-hash-password"}, strings.NewReader("fresh-password\n"), &out, &errOut); code != 0 {
		t.Fatalf("-hash-password exit code = %d, stderr %s", code, errOut.String())
	}
	hash := strings.TrimSpace(out.String())
	iter, salt, key, err := parsePasswordHash(hash)
	if err != nil {
		t.Fatalf("parsePasswordHash(%q) error = %v", hash, err)
	}
	if iter != 600000 || len(salt) != passwordSaltBytes || len(key) != passwordKeyBytes {
		t.Errorf("password hash = iter %d salt %d key %d, want 600000/%d/%d", iter, len(salt), len(key), passwordSaltBytes, passwordKeyBytes)
	}
	if !verifyPassword(hash, "fresh-password") || verifyPassword(hash, "wrong-password") {
		t.Errorf("generated password hash does not verify the right password only")
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{"-gen-hash"}, strings.NewReader("another-password\n"), &out, &errOut); code != 0 {
		t.Fatalf("-gen-hash exit code = %d, stderr %s", code, errOut.String())
	}
	hash2 := strings.TrimSpace(out.String())
	iter2, _, _, err := parsePasswordHash(hash2)
	if err != nil || iter2 != 600000 {
		t.Errorf("-gen-hash = %q (iter %d, err %v), want a 600000-round admin hash", hash2, iter2, err)
	}
	if !verifyPassword(hash2, "another-password") {
		t.Errorf("-gen-hash output does not verify its password")
	}
}

func TestWithdrawnLinkSessionRefusedAtOnce(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.doForm(http.MethodPost, "/admin/people/member-001/links", adminCookie, url.Values{
		"csrf": {adminCSRF}, "printers": {"harbour-front"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create link status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractLinkToken(t, body)
	resp, body = env.enter(token)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("link enter status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	c := findSetCookie(resp, cookieMember)
	if c == nil || c.Value == "" {
		t.Fatal("link enter did not set the member cookie")
	}
	linkCookie := cookieMember + "=" + c.Value

	resp, body = env.do(http.MethodGet, "/", linkCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / with link session status = %d, want 200 (body %s)", resp.StatusCode, body)
	}

	env.svc.mu.Lock()
	var linkID string
	for id, link := range env.svc.links {
		if link.Person == "member-001" {
			linkID = id
		}
	}
	env.svc.mu.Unlock()
	if linkID == "" {
		t.Fatal("created link was not stored")
	}
	resp, body = env.doForm(http.MethodPost, "/admin/people/member-001/links/"+linkID+"/withdraw", adminCookie, url.Values{
		"csrf": {adminCSRF},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("withdraw status = %d, want 303 (body %s)", resp.StatusCode, body)
	}

	// The next request with the old session is refused, the cookie is cleared
	// and the answer is plain.
	resp, body = env.do(http.MethodGet, "/", linkCookie, nil, nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET / after link withdrawal status = %d, want 401", resp.StatusCode)
	}
	cleared := findSetCookie(resp, cookieMember)
	if cleared == nil || cleared.Value != "" {
		t.Errorf("withdrawn link session cookie was not cleared: %+v", cleared)
	}
	if strings.Contains(string(body), "Your printed pages") || strings.Contains(string(body), "member-") {
		t.Errorf("refused page shows member data: %s", body)
	}
	resp, body = env.upload(linkCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1)})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("upload after link withdrawal status = %d, want 401 (body %s)", resp.StatusCode, body)
	}
}

func TestRemovedPersonOrPrinterRefusedAfterRestart(t *testing.T) {
	// A person removed from settings loses an existing session after restart.
	dir := t.TempDir()
	env1 := newTestEnvInDir(t, dir, nil)
	adminCookie, adminCSRF := env1.adminLogin()
	resp, body := env1.doForm(http.MethodPost, "/admin/people/member-001/links", adminCookie, url.Values{
		"csrf": {adminCSRF}, "printers": {"harbour-front", "harbour-copy"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create link status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractLinkToken(t, body)
	resp, body = env1.enter(token)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("link enter status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	c := findSetCookie(resp, cookieMember)
	if c == nil || c.Value == "" {
		t.Fatal("link enter did not set the member cookie")
	}
	linkCookie := cookieMember + "=" + c.Value
	passCookie := env1.memberCookie("member-001", "harbour-front")
	env1.svc.Close()
	_ = env1.srv.Close()
	_ = env1.ln.Close()

	env2 := newTestEnvInDir(t, dir, func(cfg *Config) {
		cfg.People = []string{"member-002"}
	})
	resp, body = env2.do(http.MethodGet, "/", linkCookie, nil, nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("link session for removed person after restart status = %d, want 401", resp.StatusCode)
	}
	if cleared := findSetCookie(resp, cookieMember); cleared == nil || cleared.Value != "" {
		t.Errorf("removed person's session cookie was not cleared: %+v", cleared)
	}
	resp, _ = env2.do(http.MethodGet, "/", passCookie, nil, nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("pass session for removed person after restart status = %d, want 401", resp.StatusCode)
	}
	env2.svc.Close()
	_ = env2.srv.Close()
	_ = env2.ln.Close()

	// A printer removed from the link makes the old link session unusable
	// after restart.
	dir2 := t.TempDir()
	envA := newTestEnvInDir(t, dir2, nil)
	adminCookie, adminCSRF = envA.adminLogin()
	resp, body = envA.doForm(http.MethodPost, "/admin/people/member-001/links", adminCookie, url.Values{
		"csrf": {adminCSRF}, "printers": {"harbour-front", "harbour-copy"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create link status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token = extractLinkToken(t, body)
	resp, body = envA.enter(token)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("link enter status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	c = findSetCookie(resp, cookieMember)
	if c == nil || c.Value == "" {
		t.Fatal("link enter did not set the member cookie")
	}
	printerCookie := cookieMember + "=" + c.Value
	envA.svc.mu.Lock()
	for _, link := range envA.svc.links {
		if link.Person == "member-001" {
			link.Printers = []string{"harbour-front"}
		}
	}
	if err := envA.svc.saveLinksLocked(); err != nil {
		envA.svc.mu.Unlock()
		t.Fatalf("saveLinksLocked() error = %v", err)
	}
	envA.svc.mu.Unlock()
	envA.svc.Close()
	_ = envA.srv.Close()
	_ = envA.ln.Close()

	envB := newTestEnvInDir(t, dir2, nil)
	resp, body = envB.do(http.MethodGet, "/", printerCookie, nil, nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("link session after printer removed from link status = %d, want 401 (body %s)", resp.StatusCode, body)
	}
}

func TestClaimSaveFailureLeavesJobQueued(t *testing.T) {
	env := newTestEnv(t, nil)
	memberCookie := env.memberCookie("member-001", "harbour-front")
	env.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1)})
	jobs := env.jobsFor("member-001")
	if len(jobs) != 1 {
		t.Fatalf("job count = %d, want 1", len(jobs))
	}
	jobID := jobs[0].ID

	env.svc.mu.Lock()
	env.svc.saveJobHook = func(*JobRecord) error { return errors.New("disk full") }
	env.svc.mu.Unlock()
	resp, job, data := env.claim(testPCFrontToken, "harbour-front-pc", 0)
	if resp.StatusCode != http.StatusInternalServerError || job != nil {
		t.Fatalf("claim with failing save status = %d job = %v, want 500 (body %s)", resp.StatusCode, job, data)
	}
	jobs = env.jobsFor("member-001")
	if jobs[0].State != protocol.StateQueued || jobs[0].OfferedTo != "" || jobs[0].OfferedAt != nil {
		t.Errorf("job after failed claim save = %+v, want queued and not offered", jobs[0])
	}

	env.svc.mu.Lock()
	env.svc.saveJobHook = nil
	env.svc.mu.Unlock()
	claimed := env.claimOK(testPCFrontToken, "harbour-front-pc")
	if claimed.JobID != jobID {
		t.Errorf("claim after recovery = %q, want %q", claimed.JobID, jobID)
	}
}

func TestReportSaveFailureKeepsFileAndRetries(t *testing.T) {
	dir := t.TempDir()
	env := newTestEnvInDir(t, dir, nil)
	memberCookie := env.memberCookie("member-001", "harbour-front")
	env.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", copies: "2", pdf: makeTestPDF(2)})
	job := env.claimOK(testPCFrontToken, "harbour-front-pc")

	env.svc.mu.Lock()
	env.svc.saveJobHook = func(*JobRecord) error { return errors.New("disk full") }
	env.svc.mu.Unlock()
	resp, data := env.report(testPCFrontToken, job.JobID, protocol.Report{
		Result: protocol.ResultPrinted, PagesPrinted: 4, EventPages: intPtr(4),
	})
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("report with failing save status = %d, want 500 (body %s)", resp.StatusCode, data)
	}
	jobs := env.jobsFor("member-001")
	if len(jobs) != 1 || jobs[0].State != protocol.StatePrinting || jobs[0].Reported || jobs[0].FileID == "" {
		t.Errorf("job after failed report save = %+v, want unchanged printing job with its file", jobs[0])
	}
	if files := env.jobFiles(); len(files) != 1 {
		t.Errorf("files on disk after failed report save = %d, want 1", len(files))
	}

	env.svc.mu.Lock()
	env.svc.saveJobHook = nil
	env.svc.mu.Unlock()
	resp, data = env.report(testPCFrontToken, job.JobID, protocol.Report{
		Result: protocol.ResultPrinted, PagesPrinted: 4, EventPages: intPtr(4),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("repeated report status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	jobs = env.jobsFor("member-001")
	if jobs[0].State != protocol.StatePrinted || jobs[0].PagesPrinted != 4 || jobs[0].Mismatch || jobs[0].FileID != "" {
		t.Errorf("job after repeated report = %+v, want printed, 4 pages, file_id cleared", jobs[0])
	}
	if files := env.jobFiles(); len(files) != 0 {
		t.Errorf("files on disk after repeated report = %d, want 0", len(files))
	}
	env.svc.Close()
	_ = env.srv.Close()
	_ = env.ln.Close()

	// After restart the printed job and its page count are still there.
	env2 := newTestEnvInDir(t, dir, nil)
	jobs2 := env2.jobsFor("member-001")
	if len(jobs2) != 1 || jobs2[0].State != protocol.StatePrinted || jobs2[0].PagesPrinted != 4 {
		t.Fatalf("jobs after restart = %+v, want one printed job with 4 pages", jobs2)
	}
	auth := map[string]string{"Authorization": "Bearer " + testConnectedToken}
	resp, data = env2.do(http.MethodGet, "/connected/v1/page-counts?from=2000-01-01&to=2100-01-01", "", auth, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("page-counts status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	var answer pageCountsAnswer
	if err := json.Unmarshal(data, &answer); err != nil {
		t.Fatalf("page-counts body is not JSON: %v", err)
	}
	counts := answer.People
	if len(counts) != 1 || counts[0].Pages != 4 || counts[0].Jobs != 1 {
		t.Errorf("page-counts after restart = %+v, want 4 pages 1 job", counts)
	}
}

func TestLinkWithdrawSaveFailureKeepsLinkActive(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()
	resp, body := env.doForm(http.MethodPost, "/admin/people/member-001/links", adminCookie, url.Values{
		"csrf": {adminCSRF}, "printers": {"harbour-front"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create link status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractLinkToken(t, body)

	env.svc.mu.Lock()
	var linkID string
	for id, link := range env.svc.links {
		if link.Person == "member-001" {
			linkID = id
		}
	}
	env.svc.saveLinksHook = func() error { return errors.New("disk full") }
	env.svc.mu.Unlock()
	if linkID == "" {
		t.Fatal("created link was not stored")
	}
	resp, body = env.doForm(http.MethodPost, "/admin/people/member-001/links/"+linkID+"/withdraw", adminCookie, url.Values{
		"csrf": {adminCSRF},
	})
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("withdraw with failing save status = %d, want 500 (body %s)", resp.StatusCode, body)
	}
	env.svc.mu.Lock()
	env.svc.saveLinksHook = nil
	link := env.svc.links[linkID]
	withdrawn := link == nil || link.Withdrawn
	env.svc.mu.Unlock()
	if withdrawn {
		t.Error("link stayed withdrawn after its save failed")
	}
	resp, body = env.enter(token)
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("enter after failed withdraw status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	resp, body = env.doForm(http.MethodPost, "/admin/people/member-001/links/"+linkID+"/withdraw", adminCookie, url.Values{
		"csrf": {adminCSRF},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("withdraw retry status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	resp, _ = env.enter(token)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("enter after successful withdraw status = %d, want 403", resp.StatusCode)
	}
}

func TestSweepSaveFailureKeepsJobAndFile(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.Retention = "1h"
	})
	base := env.svc.now()
	env.svc.now = func() time.Time { return base }
	memberCookie := env.memberCookieAt("member-001", base, "harbour-front")
	env.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1)})

	env.svc.now = func() time.Time { return base.Add(2 * time.Hour) }
	env.svc.mu.Lock()
	env.svc.saveJobHook = func(*JobRecord) error { return errors.New("disk full") }
	env.svc.mu.Unlock()
	env.svc.Sweep()
	jobs := env.jobsFor("member-001")
	if len(jobs) != 1 || jobs[0].State != protocol.StateQueued || jobs[0].FileID == "" {
		t.Errorf("job after failed sweep save = %+v, want queued with its file", jobs)
	}
	if files := env.jobFiles(); len(files) != 1 {
		t.Errorf("files after failed sweep save = %d, want 1", len(files))
	}

	env.svc.mu.Lock()
	env.svc.saveJobHook = nil
	env.svc.mu.Unlock()
	env.svc.Sweep()
	jobs = env.jobsFor("member-001")
	if jobs[0].State != protocol.StateExpired || jobs[0].FileID != "" {
		t.Errorf("job after successful sweep = %+v, want expired with file_id cleared", jobs[0])
	}
	if files := env.jobFiles(); len(files) != 0 {
		t.Errorf("files after successful sweep = %d, want 0", len(files))
	}
}

func TestUploadRedirectsAndDeduplicates(t *testing.T) {
	env := newTestEnv(t, nil)
	if uploadTimeLimit != 5*time.Minute {
		t.Errorf("uploadTimeLimit = %v, want 5m", uploadTimeLimit)
	}
	memberCookie := env.memberCookie("member-001", "harbour-front")
	resp, body := env.do(http.MethodGet, "/", memberCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), `<option value="false" selected>no</option>`) {
		t.Errorf("member page color default is not black and white: %s", body)
	}
	if strings.Contains(string(body), "Colour") {
		t.Errorf("member page uses Colour instead of Color")
	}
	uploadNumber := extractUploadID(t, body)

	resp, body = env.upload(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1), uploadID: uploadNumber})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Fatalf("first upload status = %d Location = %q, want 303 / (body %s)", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	if got := len(env.jobsFor("member-001")); got != 1 {
		t.Fatalf("job count after first upload = %d, want 1", got)
	}

	// The same upload number twice creates no second job and redirects.
	resp, body = env.upload(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(2), uploadID: uploadNumber})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Fatalf("duplicate upload status = %d Location = %q, want 303 / (body %s)", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	if got := len(env.jobsFor("member-001")); got != 1 {
		t.Errorf("job count after duplicate upload = %d, want 1", got)
	}

	// A different upload number creates a second job.
	resp, body = env.upload(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(2), uploadID: "second-upload-number"})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Fatalf("second upload status = %d Location = %q, want 303 / (body %s)", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	if got := len(env.jobsFor("member-001")); got != 2 {
		t.Errorf("job count after second upload number = %d, want 2", got)
	}

	// A form without a color field defaults to black and white.
	before := env.jobsFor("member-001")
	seenIDs := make(map[string]bool)
	for _, j := range before {
		seenIDs[j.ID] = true
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("upload_id", "no-color-field")
	_ = mw.WriteField("printer", "harbour-front")
	_ = mw.WriteField("copies", "1")
	_ = mw.WriteField("duplex", "false")
	_ = mw.WriteField("paper", "A4")
	fw, err := mw.CreateFormFile("file", "document.pdf")
	if err != nil {
		t.Fatalf("CreateFormFile() error = %v", err)
	}
	if _, err := fw.Write(makeTestPDF(1)); err != nil {
		t.Fatalf("write form file error = %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer error = %v", err)
	}
	resp, body = env.do(http.MethodPost, "/jobs", memberCookie, nil, &buf, mw.FormDataContentType())
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("upload without color status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	var added *JobRecord
	for _, j := range env.jobsFor("member-001") {
		if !seenIDs[j.ID] {
			cp := j
			added = &cp
		}
	}
	if added == nil {
		t.Fatal("upload without color did not make a job")
	}
	if added.Options.Color {
		t.Errorf("upload without color made color true, want false: %+v", added)
	}
}

func TestStuckPrintingBecomesUnknownAndLateReportsCount(t *testing.T) {
	env := newTestEnv(t, nil)
	if env.svc.stuckAfter != 30*time.Minute {
		t.Errorf("default stuckAfter = %v, want 30m", env.svc.stuckAfter)
	}
	base := time.Date(2027, 3, 10, 9, 0, 0, 0, time.UTC)
	env.svc.now = func() time.Time { return base }
	memberCookie := env.memberCookieAt("member-001", base, "harbour-front")
	env.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(2)})
	job := env.claimOK(testPCFrontToken, "harbour-front-pc")

	env.svc.now = func() time.Time { return base.Add(29 * time.Minute) }
	env.svc.Sweep()
	if jobs := env.jobsFor("member-001"); jobs[0].State != protocol.StatePrinting {
		t.Errorf("job before 30 minutes = %q, want printing", jobs[0].State)
	}

	env.svc.now = func() time.Time { return base.Add(31 * time.Minute) }
	env.svc.Sweep()
	jobs := env.jobsFor("member-001")
	if jobs[0].State != protocol.StateUnknown {
		t.Fatalf("job after 30 minutes = %q, want unknown", jobs[0].State)
	}
	if files := env.jobFiles(); len(files) != 1 {
		t.Errorf("files after stuck job = %d, want 1", len(files))
	}
	resp, body := env.do(http.MethodGet, "/", memberCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("member page status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "We are not sure this printed. Please look at the printer.") {
		t.Errorf("member page does not show the not-sure message for a stuck job")
	}
	if !strings.Contains(string(body), "/jobs/"+job.JobID+"/again") {
		t.Errorf("member page does not offer print again for a stuck job")
	}

	// Another print PC is still refused on an unknown job.
	resp, _ = env.report(testPCCopyToken, job.JobID, protocol.Report{Result: protocol.ResultPrinted, PagesPrinted: 2})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("report from another print PC on unknown job status = %d, want 404", resp.StatusCode)
	}
	// The first report from the same print PC is accepted from unknown.
	resp, data := env.report(testPCFrontToken, job.JobID, protocol.Report{
		Result: protocol.ResultPrinted, PagesPrinted: 2, EventPages: intPtr(2),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("report from unknown status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	resp, st, _ := env.state(testPCFrontToken, job.JobID)
	if resp.StatusCode != http.StatusOK || st.State != protocol.StatePrinted {
		t.Errorf("state after report from unknown = %+v status %d, want printed", st, resp.StatusCode)
	}
	resp, data = env.do(http.MethodGet, "/connected/v1/page-counts?from=2027-03-01&to=2027-03-31", "",
		map[string]string{"Authorization": "Bearer " + testConnectedToken}, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("page-counts status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	var answer pageCountsAnswer
	if err := json.Unmarshal(data, &answer); err != nil {
		t.Fatalf("page-counts body is not JSON: %v", err)
	}
	counts := answer.People
	if len(counts) != 1 || counts[0].Pages != 2 || counts[0].Jobs != 1 {
		t.Errorf("page-counts after report from unknown = %+v, want 2 pages 1 job", counts)
	}
}

func TestPrintAgainBothJobsCountWhenBothPrinted(t *testing.T) {
	env := newTestEnv(t, nil)
	base := time.Date(2027, 3, 10, 9, 0, 0, 0, time.UTC)
	env.svc.now = func() time.Time { return base }
	memberCookie := env.memberCookieAt("member-001", base, "harbour-front")
	env.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(2)})
	first := env.claimOK(testPCFrontToken, "harbour-front-pc")

	env.svc.now = func() time.Time { return base.Add(31 * time.Minute) }
	env.svc.Sweep()
	resp, body := env.doForm(http.MethodPost, "/jobs/"+first.JobID+"/again", memberCookie, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("print again status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	second := env.claimOK(testPCFrontToken, "harbour-front-pc")
	if second.JobID == first.JobID {
		t.Fatalf("print again reused job id %q", first.JobID)
	}
	resp, data := env.report(testPCFrontToken, first.JobID, protocol.Report{
		Result: protocol.ResultPrinted, PagesPrinted: 2, EventPages: intPtr(2),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("report first job status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	resp, data = env.report(testPCFrontToken, second.JobID, protocol.Report{
		Result: protocol.ResultPrinted, PagesPrinted: 2, EventPages: intPtr(2),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("report second job status = %d, want 200 (body %s)", resp.StatusCode, data)
	}

	resp, data = env.do(http.MethodGet, "/connected/v1/page-counts?from=2027-03-01&to=2027-03-31", "",
		map[string]string{"Authorization": "Bearer " + testConnectedToken}, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("page-counts status = %d, want 200 (body %s)", resp.StatusCode, data)
	}
	var answer pageCountsAnswer
	if err := json.Unmarshal(data, &answer); err != nil {
		t.Fatalf("page-counts body is not JSON: %v", err)
	}
	counts := answer.People
	if len(counts) != 1 || counts[0].Pages != 4 || counts[0].Jobs != 2 {
		t.Errorf("page-counts after both printed = %+v, want 4 pages 2 jobs", counts)
	}
	resp, body = env.do(http.MethodGet, "/", memberCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Your printed pages: 4") {
		t.Errorf("member page after both printed status = %d, want 4 printed pages", resp.StatusCode)
	}
}

func TestMismatchComparesPagesWithPagesTimesCopies(t *testing.T) {
	env := newTestEnv(t, nil)
	memberCookie := env.memberCookie("member-001", "harbour-front")
	cases := []struct {
		name         string
		pages        int
		copies       int
		pagesPrinted int
		event        *int
		want         bool
	}{
		{"all match", 2, 2, 4, intPtr(4), false},
		{"event pages differ", 2, 2, 4, intPtr(3), true},
		{"pages printed differ from pages x copies", 2, 2, 2, intPtr(2), true},
		{"no event pages and wrong total", 2, 2, 3, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env.uploadOK(memberCookie, uploadOpts{
				printer: "harbour-front", copies: strconv.Itoa(tc.copies), pdf: makeTestPDF(tc.pages),
			})
			job := env.claimOK(testPCFrontToken, "harbour-front-pc")
			resp, data := env.report(testPCFrontToken, job.JobID, protocol.Report{
				Result: protocol.ResultPrinted, PagesPrinted: tc.pagesPrinted, EventPages: tc.event,
			})
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("report status = %d, want 200 (body %s)", resp.StatusCode, data)
			}
			var rr protocol.ReportResult
			if err := json.Unmarshal(data, &rr); err != nil {
				t.Fatalf("report body is not JSON: %v", err)
			}
			if rr.Mismatch != tc.want {
				t.Errorf("mismatch = %v, want %v", rr.Mismatch, tc.want)
			}
		})
	}
}

func TestAdminSignInLimit(t *testing.T) {
	env := newTestEnv(t, nil)
	base := time.Date(2027, 4, 1, 10, 0, 0, 0, time.UTC)
	env.svc.now = func() time.Time { return base }

	wrongMessage := ""
	for i := 0; i < adminMaxFailures; i++ {
		// A fresh pending cookie per attempt proves the limit is for the
		// whole service, not per cookie.
		pendingCookie, csrf := env.adminLoginPending()
		resp, body := env.doForm(http.MethodPost, "/admin/login", pendingCookie, url.Values{
			"password": {"wrong-password"},
			"csrf":     {csrf},
		})
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("wrong password attempt %d status = %d, want 403 (body %s)", i+1, resp.StatusCode, body)
		}
		if findSetCookie(resp, cookieAdmin) != nil {
			t.Errorf("wrong password attempt %d set an admin cookie", i+1)
		}
		wrongMessage = string(body)
	}

	// The 6th attempt with a fresh pending cookie is refused even with the
	// right password and the same plain text as a wrong password.
	pendingCookie, csrf := env.adminLoginPending()
	resp, body := env.doForm(http.MethodPost, "/admin/login", pendingCookie, url.Values{
		"password": {testAdminPassword},
		"csrf":     {csrf},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("locked sign-in status = %d, want 403 (body %s)", resp.StatusCode, body)
	}
	if string(body) != wrongMessage {
		t.Errorf("locked sign-in message = %q, want the wrong-password message %q", body, wrongMessage)
	}
	if findSetCookie(resp, cookieAdmin) != nil {
		t.Errorf("locked sign-in set an admin cookie")
	}

	// After the 15 minute window the right password works again.
	env.svc.now = func() time.Time { return base.Add(16 * time.Minute) }
	pendingCookie, csrf = env.adminLoginPending()
	resp, body = env.doForm(http.MethodPost, "/admin/login", pendingCookie, url.Values{
		"password": {testAdminPassword},
		"csrf":     {csrf},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("sign-in after window status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	if findSetCookie(resp, cookieAdmin) == nil {
		t.Errorf("sign-in after window did not set an admin cookie")
	}
}

func cheapAdminHash(t *testing.T, password string) string {
	t.Helper()
	salt := []byte("test-salt-16byte")
	key := pbkdf2SHA256([]byte(password), salt, 1, passwordKeyBytes)
	return fmt.Sprintf("%s$%d$%s$%s", passwordHashScheme, 1,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key))
}

func TestAdminSignInLimitConcurrent(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.AdminPasswordHash = cheapAdminHash(t, testAdminPassword)
	})
	base := time.Date(2027, 4, 2, 10, 0, 0, 0, time.UTC)
	env.svc.now = func() time.Time { return base }

	const attempts = 10
	cookies := make([]string, 0, attempts+1)
	csrfs := make([]string, 0, attempts+1)
	for i := 0; i < attempts+1; i++ {
		cookie, csrf := env.adminLoginPending()
		cookies = append(cookies, cookie)
		csrfs = append(csrfs, csrf)
	}

	gate := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate) }) }
	defer release()

	overLimit := make(chan struct{})
	var overOnce sync.Once
	var verifications atomic.Int64
	env.svc.mu.Lock()
	env.svc.verifyAdminPassword = func(hash, password string) bool {
		if verifications.Add(1) > adminMaxFailures {
			overOnce.Do(func() { close(overLimit) })
		}
		<-gate
		return verifyPassword(hash, password)
	}
	env.svc.mu.Unlock()

	type result struct {
		status int
		body   string
		admin  bool
		err    error
	}
	results := make(chan result, attempts)
	for i := 0; i < attempts; i++ {
		cookie, csrf := cookies[i], csrfs[i]
		go func() {
			form := url.Values{"password": {"wrong-password"}, "csrf": {csrf}}.Encode()
			req, err := http.NewRequest(http.MethodPost, env.baseURL+"/admin/login", strings.NewReader(form))
			if err != nil {
				results <- result{err: err}
				return
			}
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Cookie", cookie)
			resp, err := env.client.Do(req)
			if err != nil {
				results <- result{err: err}
				return
			}
			body, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil {
				results <- result{err: readErr}
				return
			}
			results <- result{
				status: resp.StatusCode,
				body:   string(body),
				admin:  findSetCookie(resp, cookieAdmin) != nil,
			}
		}()
	}

	var got []result
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for len(got) < adminMaxFailures {
		select {
		case r := <-results:
			got = append(got, r)
		case <-overLimit:
			release()
			t.Fatalf("more than %d concurrent sign-ins reached the password check", adminMaxFailures)
		case <-timer.C:
			release()
			t.Fatalf("only %d of %d concurrent sign-ins were refused while %d password checks were held", len(got), attempts, adminMaxFailures)
		}
	}
	// The rest are waiting in the password check; let them finish.
	release()
	for len(got) < attempts {
		select {
		case r := <-results:
			got = append(got, r)
		case <-timer.C:
			t.Fatalf("only %d of %d concurrent sign-ins finished", len(got), attempts)
		}
	}

	wantBody := "That sign-in was not accepted.\n"
	for i, r := range got {
		if r.err != nil {
			t.Fatalf("concurrent wrong attempt %d error = %v", i+1, r.err)
		}
		if r.status != http.StatusForbidden {
			t.Errorf("concurrent wrong attempt %d status = %d, want 403", i+1, r.status)
		}
		if r.admin {
			t.Errorf("concurrent wrong attempt %d set an admin cookie", i+1)
		}
		if r.body != wantBody {
			t.Errorf("concurrent wrong attempt %d body = %q, want %q", i+1, r.body, wantBody)
		}
	}
	if gotChecks := verifications.Load(); gotChecks != adminMaxFailures {
		t.Errorf("password verifications = %d, want %d", gotChecks, adminMaxFailures)
	}

	// A correct password during the window is refused with the same text.
	resp, body := env.doForm(http.MethodPost, "/admin/login", cookies[attempts], url.Values{
		"password": {testAdminPassword},
		"csrf":     {csrfs[attempts]},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("correct password during the limit status = %d, want 403 (body %s)", resp.StatusCode, body)
	}
	if string(body) != wantBody {
		t.Errorf("correct password during the limit body = %q, want %q", body, wantBody)
	}
	if findSetCookie(resp, cookieAdmin) != nil {
		t.Errorf("correct password during the limit set an admin cookie")
	}
	if gotChecks := verifications.Load(); gotChecks != adminMaxFailures {
		t.Errorf("password verifications after refused correct password = %d, want %d", gotChecks, adminMaxFailures)
	}
}

func TestPrintAgainRefusedWhenPrinterNotAllowed(t *testing.T) {
	env := newTestEnv(t, nil)
	fullCookie := env.memberCookie("member-001", "harbour-front")
	env.uploadOK(fullCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1)})
	job := env.claimOK(testPCFrontToken, "harbour-front-pc")
	resp, data := env.report(testPCFrontToken, job.JobID, protocol.Report{
		Result: protocol.ResultUnknown, PagesPrinted: 1,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unknown report status = %d, want 200 (body %s)", resp.StatusCode, data)
	}

	// The session allows only another printer, so it cannot print the old job
	// on harbour-front again.
	narrowCookie := env.memberCookie("member-001", "harbour-copy")
	resp, body := env.doForm(http.MethodPost, "/jobs/"+job.JobID+"/again", narrowCookie, nil)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("print again to a printer not allowed status = %d, want 422 (body %s)", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "That printer is not allowed for you.") {
		t.Errorf("print again refusal body = %q, want plain printer refusal", body)
	}
	if got := len(env.jobsFor("member-001")); got != 1 {
		t.Errorf("job count after refused print again = %d, want 1", got)
	}
	if files := env.jobFiles(); len(files) != 1 {
		t.Errorf("files after refused print again = %d, want 1", len(files))
	}
}

func TestUploadNumberSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	env1 := newTestEnvInDir(t, dir, nil)
	memberCookie := env1.memberCookie("member-001", "harbour-front")
	uploadNumber := "upload-number-across-restart"
	env1.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1), uploadID: uploadNumber})
	jobs := env1.jobsFor("member-001")
	if len(jobs) != 1 {
		t.Fatalf("job count after first upload = %d, want 1", len(jobs))
	}
	firstJobID := jobs[0].ID
	env1.svc.Close()
	_ = env1.srv.Close()
	_ = env1.ln.Close()

	env2 := newTestEnvInDir(t, dir, nil)
	resp, body := env2.upload(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(2), uploadID: uploadNumber})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Fatalf("duplicate upload after restart status = %d Location = %q, want 303 / (body %s)", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	jobs = env2.jobsFor("member-001")
	if len(jobs) != 1 {
		t.Fatalf("job count after duplicate upload across restart = %d, want 1", len(jobs))
	}
	if jobs[0].ID != firstJobID {
		t.Errorf("job after duplicate upload across restart = %q, want the first job %q", jobs[0].ID, firstJobID)
	}
}

func TestSecurityHeadersAndLinkPageScript(t *testing.T) {
	env := newTestEnv(t, nil)
	memberCookie := env.memberCookie("member-001", "harbour-front")
	adminCookie, _ := env.adminLogin()
	pages := []struct {
		name   string
		path   string
		cookie string
	}{
		{"link", "/link", ""},
		{"admin login", "/admin/login", ""},
		{"admin", "/admin", adminCookie},
		{"member", "/", memberCookie},
		{"member refused", "/", ""},
	}
	for _, p := range pages {
		resp, body := env.do(http.MethodGet, p.path, p.cookie, nil, nil, "")
		csp := resp.Header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "default-src") || !strings.Contains(csp, "frame-ancestors 'none'") {
			t.Errorf("%s CSP = %q, want default-src and frame-ancestors 'none'", p.name, csp)
		}
		if got := resp.Header.Get("Referrer-Policy"); got != "no-referrer" {
			t.Errorf("%s Referrer-Policy = %q, want no-referrer", p.name, got)
		}
		if p.path == "/link" {
			text := string(body)
			if !strings.Contains(text, `action="/enter"`) {
				t.Errorf("link page does not post to /enter")
			}
			iReplace := strings.Index(text, "history.replaceState")
			iSubmit := strings.Index(text, ".submit()")
			if iReplace < 0 || iSubmit < 0 || iReplace > iSubmit {
				t.Errorf("link page does not clear the address bar with history.replaceState before sending the form")
			}
		}
	}
}
