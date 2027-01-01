package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

func extractLinkToken(t *testing.T, body []byte) string {
	t.Helper()
	text := string(body)
	idx := strings.Index(text, "/link#")
	if idx < 0 {
		t.Fatalf("no personal link in page: %s", text)
	}
	rest := text[idx+len("/link#"):]
	end := strings.IndexAny(rest, "<\"' \n\r\t")
	if end < 0 {
		end = len(rest)
	}
	token := rest[:end]
	if token == "" {
		t.Fatalf("personal link token is empty in page: %s", text)
	}
	return token
}

func TestPassAcceptedSetsMemberSession(t *testing.T) {
	env := newTestEnv(t, nil)
	jti, err := randomHex(16)
	if err != nil {
		t.Fatalf("randomHex() error = %v", err)
	}
	pass := signTestPass(t, "member-001", []string{"harbour-front"}, time.Now().Add(5*time.Minute).Unix(), jti)
	resp, body := env.enter(pass)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("enter status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	if loc := resp.Header.Get("Location"); loc != "/" {
		t.Errorf("enter Location = %q, want /", loc)
	}
	c := findSetCookie(resp, cookieMember)
	if c == nil || c.Value == "" {
		t.Fatal("enter did not set the member cookie")
	}
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" {
		t.Errorf("member cookie attributes = HttpOnly:%v Secure:%v SameSite:%v Path:%q", c.HttpOnly, c.Secure, c.SameSite, c.Path)
	}
	memberCookie := cookieMember + "=" + c.Value

	resp, body = env.do(http.MethodGet, "/", memberCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "Your printed pages: 0") {
		t.Errorf("member page does not show the page total: %s", body)
	}
	if strings.Contains(string(body), "harbour-copy") {
		t.Errorf("member page offers a printer not in the session")
	}
	if !strings.Contains(string(body), "harbour-front") {
		t.Errorf("member page does not offer the allowed printer")
	}

	// Without a session the member page gives 401 and no member data.
	resp, body = env.do(http.MethodGet, "/", "", nil, nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET / without session status = %d, want 401", resp.StatusCode)
	}
	if strings.Contains(string(body), "Your printed pages") {
		t.Errorf("GET / without session showed member data")
	}

	// A member cookie is not accepted as an admin session.
	resp, _ = env.do(http.MethodGet, "/admin", memberCookie, nil, nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET /admin with member cookie status = %d, want 401", resp.StatusCode)
	}
}

func TestPassRefusals(t *testing.T) {
	env := newTestEnv(t, nil)
	now := time.Now()
	validExp := now.Add(5 * time.Minute).Unix()

	// A valid pass used once.
	usedJTI, _ := randomHex(16)
	usedPass := signTestPass(t, "member-001", []string{"harbour-front"}, validExp, usedJTI)
	resp, body := env.enter(usedPass)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("first valid pass status = %d, want 303 (body %s)", resp.StatusCode, body)
	}

	wrongSecret, err := protocol.SignPass([]byte("another-secret"), protocol.PassPayload{
		V: 1, Person: "member-001", Printers: []string{"harbour-front"},
		Exp: validExp, JTI: "wrong-signature-jti",
	})
	if err != nil {
		t.Fatalf("SignPass() error = %v", err)
	}
	elevenAheadJTI, _ := randomHex(16)
	expiredJTI, _ := randomHex(16)
	unknownPersonJTI, _ := randomHex(16)
	unknownPrinterJTI, _ := randomHex(16)

	cases := []struct {
		name string
		pass string
	}{
		{"empty", ""},
		{"garbage", "not-a-pass"},
		{"wrong signature", wrongSecret},
		{"expired", signTestPass(t, "member-001", []string{"harbour-front"}, now.Add(-time.Minute).Unix(), expiredJTI)},
		{"exp 11 minutes ahead", signTestPass(t, "member-001", []string{"harbour-front"}, now.Add(11*time.Minute).Unix(), elevenAheadJTI)},
		{"reused jti", usedPass},
		{"unknown person", signTestPass(t, "member-999", []string{"harbour-front"}, validExp, unknownPersonJTI)},
		{"unknown printer", signTestPass(t, "member-001", []string{"no-such-printer"}, validExp, unknownPrinterJTI)},
	}
	for _, tc := range cases {
		resp, body := env.enter(tc.pass)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: status = %d, want 403 (body %s)", tc.name, resp.StatusCode, body)
		}
		if findSetCookie(resp, cookieMember) != nil {
			t.Errorf("%s: set a member cookie on failure", tc.name)
		}
		if !strings.Contains(string(body), "That pass is not valid.") {
			t.Errorf("%s: body = %q, want plain refusal", tc.name, body)
		}
		if strings.Contains(string(body), "member-") {
			t.Errorf("%s: body names a person", tc.name)
		}
	}

	// A pass 9 minutes ahead is within the 10 minute window.
	okJTI, _ := randomHex(16)
	okPass := signTestPass(t, "member-001", []string{"harbour-front"}, now.Add(9*time.Minute).Unix(), okJTI)
	resp, body = env.enter(okPass)
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("pass 9 minutes ahead status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
}

func TestUsedJTIReplayedAfterRestart(t *testing.T) {
	dir := t.TempDir()
	env1 := newTestEnvInDir(t, dir, nil)
	jti, err := randomHex(16)
	if err != nil {
		t.Fatalf("randomHex() error = %v", err)
	}
	pass := signTestPass(t, "member-001", []string{"harbour-front"}, time.Now().Add(5*time.Minute).Unix(), jti)
	resp, body := env1.enter(pass)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("first enter status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	env1.svc.Close()
	_ = env1.srv.Close()
	_ = env1.ln.Close()

	env2 := newTestEnvInDir(t, dir, nil)
	resp, body = env2.enter(pass)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("replayed pass after restart status = %d, want 403 (body %s)", resp.StatusCode, body)
	}
	if findSetCookie(resp, cookieMember) != nil {
		t.Errorf("replayed pass after restart set a member cookie")
	}
}

func TestPersonalLinkFlow(t *testing.T) {
	env := newTestEnv(t, nil)
	adminCookie, adminCSRF := env.adminLogin()

	// Create a personal link for member-001 with harbour-front only.
	resp, body := env.doForm(http.MethodPost, "/admin/people/member-001/links", adminCookie, url.Values{
		"csrf":     {adminCSRF},
		"printers": {"harbour-front"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create link status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	token := extractLinkToken(t, body)
	if !strings.Contains(string(body), "https://prints.harbour-house.example/link#") {
		t.Errorf("link page does not show the sample service address")
	}

	// Only the hash is stored on disk.
	linksData, err := os.ReadFile(filepath.Join(env.dir, "links.json"))
	if err != nil {
		t.Fatalf("read links.json error = %v", err)
	}
	if strings.Contains(string(linksData), token) {
		t.Errorf("links.json contains the raw link token")
	}
	if !strings.Contains(string(linksData), protocol.HashToken(token)) {
		t.Errorf("links.json does not contain the token hash")
	}

	// The link can be used more than once.
	linkCookie := ""
	for i := 0; i < 2; i++ {
		resp, body = env.enter(token)
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("personal link enter #%d status = %d, want 303 (body %s)", i+1, resp.StatusCode, body)
		}
		c := findSetCookie(resp, cookieMember)
		if c == nil || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode {
			t.Fatalf("personal link cookie attributes are wrong: %+v", c)
		}
		linkCookie = cookieMember + "=" + c.Value
	}

	// The link's allowed printers limit uploads.
	memberCookie := env.memberCookie("member-001", "harbour-front")
	env.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1)})

	resp, body = env.upload(linkCookie, uploadOpts{printer: "harbour-copy", pdf: makeTestPDF(1)})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("upload to a printer not on the link status = %d, want 422 (body %s)", resp.StatusCode, body)
	}

	// Wrong and unknown link tokens get 403, plain message, no cookie.
	for _, tok := range []string{"not-a-real-token", token + "x"} {
		resp, body = env.enter(tok)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("unknown link token status = %d, want 403", resp.StatusCode)
		}
		if findSetCookie(resp, cookieMember) != nil {
			t.Errorf("unknown link token set a cookie")
		}
		if !strings.Contains(string(body), "That pass is not valid.") {
			t.Errorf("unknown link body = %q", body)
		}
	}

	// Withdraw the link; it no longer gives access.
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
	if loc := resp.Header.Get("Location"); loc != "/admin" {
		t.Errorf("withdraw Location = %q, want /admin", loc)
	}
	resp, body = env.enter(token)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("withdrawn link status = %d, want 403 (body %s)", resp.StatusCode, body)
	}
	if findSetCookie(resp, cookieMember) != nil {
		t.Errorf("withdrawn link set a cookie")
	}

	// Unknown person and unknown link are 404; bad printer choice is 400.
	resp, _ = env.doForm(http.MethodPost, "/admin/people/member-999/links", adminCookie, url.Values{
		"csrf": {adminCSRF}, "printers": {"harbour-front"},
	})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("link for unknown person status = %d, want 404", resp.StatusCode)
	}
	resp, _ = env.doForm(http.MethodPost, "/admin/people/member-001/links/link-nope/withdraw", adminCookie, url.Values{
		"csrf": {adminCSRF},
	})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("withdraw unknown link status = %d, want 404", resp.StatusCode)
	}
	resp, _ = env.doForm(http.MethodPost, "/admin/people/member-001/links", adminCookie, url.Values{
		"csrf": {adminCSRF}, "printers": {"no-such-printer"},
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("link with unknown printer status = %d, want 400", resp.StatusCode)
	}
}

func TestAdminSignInAndCSRF(t *testing.T) {
	env := newTestEnv(t, nil)

	// GET /admin without a session is 401 and shows no settings.
	resp, body := env.do(http.MethodGet, "/admin", "", nil, nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET /admin without session status = %d, want 401", resp.StatusCode)
	}
	if strings.Contains(string(body), "Admin settings") {
		t.Errorf("GET /admin without session showed settings")
	}

	// Sign-in form has a csrf field and a pending cookie.
	resp, body = env.do(http.MethodGet, "/admin/login", "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/login status = %d, want 200", resp.StatusCode)
	}
	pending := findSetCookie(resp, cookieAdminLogin)
	if pending == nil || pending.Value == "" {
		t.Fatal("GET /admin/login did not set a pending cookie")
	}
	loginCSRF := extractCSRF(t, body)

	// Missing CSRF on sign-in: 403, no admin cookie.
	resp, body = env.doForm(http.MethodPost, "/admin/login", cookieAdminLogin+"="+pending.Value, url.Values{
		"password": {testAdminPassword},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("login without csrf status = %d, want 403", resp.StatusCode)
	}
	if findSetCookie(resp, cookieAdmin) != nil {
		t.Errorf("login without csrf set an admin cookie")
	}

	// Wrong password: 403, no admin cookie.
	resp, body = env.doForm(http.MethodPost, "/admin/login", cookieAdminLogin+"="+pending.Value, url.Values{
		"password": {"wrong-password"},
		"csrf":     {loginCSRF},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("login with wrong password status = %d, want 403", resp.StatusCode)
	}
	if findSetCookie(resp, cookieAdmin) != nil {
		t.Errorf("login with wrong password set an admin cookie")
	}

	// Sign-in without the pending cookie: 403, no admin cookie.
	resp, body = env.doForm(http.MethodPost, "/admin/login", "", url.Values{
		"password": {testAdminPassword},
		"csrf":     {loginCSRF},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("login without pending cookie status = %d, want 403", resp.StatusCode)
	}
	if findSetCookie(resp, cookieAdmin) != nil {
		t.Errorf("login without pending cookie set an admin cookie")
	}

	// Good sign-in.
	resp, body = env.doForm(http.MethodPost, "/admin/login", cookieAdminLogin+"="+pending.Value, url.Values{
		"password": {testAdminPassword},
		"csrf":     {loginCSRF},
	})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	if loc := resp.Header.Get("Location"); loc != "/admin" {
		t.Errorf("login Location = %q, want /admin", loc)
	}
	c := findSetCookie(resp, cookieAdmin)
	if c == nil || c.Value == "" {
		t.Fatal("login did not set the admin cookie")
	}
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" {
		t.Errorf("admin cookie attributes = HttpOnly:%v Secure:%v SameSite:%v Path:%q", c.HttpOnly, c.Secure, c.SameSite, c.Path)
	}
	adminCookie := cookieAdmin + "=" + c.Value

	// Admin cookie is not accepted as a member session.
	resp, _ = env.do(http.MethodGet, "/", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET / with admin cookie status = %d, want 401", resp.StatusCode)
	}

	resp, body = env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin status = %d, want 200", resp.StatusCode)
	}
	adminCSRF := extractCSRF(t, body)
	if !strings.Contains(string(body), "member-001") || !strings.Contains(string(body), "harbour-front-pc") {
		t.Errorf("admin page does not list people and print PCs")
	}

	// Admin form without CSRF: 403 and nothing done.
	resp, _ = env.doForm(http.MethodPost, "/admin/logout", adminCookie, url.Values{})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("logout without csrf status = %d, want 403", resp.StatusCode)
	}
	resp, _ = env.doForm(http.MethodPost, "/admin/people/member-001/links", adminCookie, url.Values{
		"printers": {"harbour-front"},
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("create link without csrf status = %d, want 403", resp.StatusCode)
	}
	resp, _ = env.doForm(http.MethodPost, "/admin/logout", adminCookie, url.Values{"csrf": {"wrong"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("logout with wrong csrf status = %d, want 403", resp.StatusCode)
	}
	env.svc.mu.Lock()
	linkCount := len(env.svc.links)
	env.svc.mu.Unlock()
	if linkCount != 0 {
		t.Errorf("link count = %d after refused create, want 0", linkCount)
	}

	// Logout with CSRF clears the admin session.
	resp, body = env.doForm(http.MethodPost, "/admin/logout", adminCookie, url.Values{"csrf": {adminCSRF}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("logout status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	if loc := resp.Header.Get("Location"); loc != "/admin/login" {
		t.Errorf("logout Location = %q, want /admin/login", loc)
	}
	cleared := findSetCookie(resp, cookieAdmin)
	if cleared == nil || cleared.Value != "" {
		t.Errorf("logout did not clear the admin cookie: %+v", cleared)
	}
	// The old admin cookie is no longer accepted after logout.
	resp, _ = env.do(http.MethodGet, "/admin", adminCookie, nil, nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET /admin with the logged-out cookie status = %d, want 401", resp.StatusCode)
	}

	// Admin actions without a session are 401.
	resp, _ = env.doForm(http.MethodPost, "/admin/people/member-001/links", "", url.Values{
		"csrf": {adminCSRF}, "printers": {"harbour-front"},
	})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("create link without session status = %d, want 401", resp.StatusCode)
	}
	resp, _ = env.doForm(http.MethodPost, "/admin/logout", "", url.Values{"csrf": {adminCSRF}})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("logout without session status = %d, want 401", resp.StatusCode)
	}
}

func TestLinkPageHasNoMemberData(t *testing.T) {
	env := newTestEnv(t, nil)
	resp, body := env.do(http.MethodGet, "/link", "", nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /link status = %d, want 200", resp.StatusCode)
	}
	text := string(body)
	if !strings.Contains(text, `action="/enter"`) || !strings.Contains(text, `name="pass"`) {
		t.Errorf("link page does not post the token to /enter")
	}
	if strings.Contains(text, "member-") || strings.Contains(text, "Your printed pages") {
		t.Errorf("link page contains member data")
	}
}

func TestUsedJTIStoredOnDisk(t *testing.T) {
	env := newTestEnv(t, nil)
	jti, err := randomHex(16)
	if err != nil {
		t.Fatalf("randomHex() error = %v", err)
	}
	pass := signTestPass(t, "member-001", []string{"harbour-front"}, time.Now().Add(5*time.Minute).Unix(), jti)
	resp, body := env.enter(pass)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("enter status = %d, want 303 (body %s)", resp.StatusCode, body)
	}
	data, err := os.ReadFile(filepath.Join(env.dir, "used_jti.json"))
	if err != nil {
		t.Fatalf("read used_jti.json error = %v", err)
	}
	var used map[string]int64
	if err := json.Unmarshal(data, &used); err != nil {
		t.Fatalf("used_jti.json is not valid JSON: %v", err)
	}
	if _, ok := used[jti]; !ok {
		t.Errorf("used_jti.json does not hold the used jti")
	}
}
