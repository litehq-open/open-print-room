package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type setupFakePairCall struct {
	service string
	code    string
	queue   string
	name    string
	color   bool
}

type setupFakePrintCall struct {
	queue string
	name  string
}

type setupFakeSystem struct {
	mu             sync.Mutex
	existing       bool
	existingErr    error
	existingCalls  int
	printers       []string
	listErr        error
	listCalls      int
	calls          []string
	writeConfigs   []Config
	writeConfigErr error
	installCalls   int
	installErr     error
	verifyCalls    int
	verifyErr      error
	registerCalls  int
	registerErr    error
	printCalls     []setupFakePrintCall
	printErr       error
	printFn        func(queue, name string) error
	uninstallCalls []bool
	uninstallErr   error
	logs           []string
}

func (f *setupFakeSystem) ExistingInstall(ctx context.Context, configPath string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.existingCalls++
	return f.existing, f.existingErr
}

func (f *setupFakeSystem) ListPrinters(ctx context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]string(nil), f.printers...), nil
}

func (f *setupFakeSystem) WriteConfig(configPath string, cfg Config) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "write")
	f.writeConfigs = append(f.writeConfigs, cfg)
	return f.writeConfigErr
}

func (f *setupFakeSystem) Install(ctx context.Context, configPath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "install")
	f.installCalls++
	return f.installErr
}

func (f *setupFakeSystem) VerifyInstalledManifest(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "verify")
	f.verifyCalls++
	return f.verifyErr
}

func (f *setupFakeSystem) RegisterApp(ctx context.Context, version string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "register")
	f.registerCalls++
	return f.registerErr
}

func (f *setupFakeSystem) PrintTestPage(queue, name string) error {
	f.mu.Lock()
	f.calls = append(f.calls, "print")
	f.printCalls = append(f.printCalls, setupFakePrintCall{queue: queue, name: name})
	fn := f.printFn
	err := f.printErr
	f.mu.Unlock()
	if fn != nil {
		return fn(queue, name)
	}
	return err
}

func (f *setupFakeSystem) UninstallAll(ctx context.Context, confirmed bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "uninstall")
	f.uninstallCalls = append(f.uninstallCalls, confirmed)
	return f.uninstallErr
}

func (f *setupFakeSystem) Log(line string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs = append(f.logs, line)
}

func (f *setupFakeSystem) logsText() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.logs, "\n")
}

func (f *setupFakeSystem) callOrder() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.calls, ",")
}

func (f *setupFakeSystem) uninstallLog() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bool(nil), f.uninstallCalls...)
}

func (f *setupFakeSystem) printed() []setupFakePrintCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]setupFakePrintCall(nil), f.printCalls...)
}

func (f *setupFakeSystem) configs() []Config {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Config(nil), f.writeConfigs...)
}

type setupTestClient struct {
	t      *testing.T
	h      http.Handler
	mu     sync.Mutex
	bodies []string
	cookie string
	origin string
	host   string
}

func (c *setupTestClient) do(method, path string, form url.Values) *httptest.ResponseRecorder {
	c.t.Helper()
	return c.doWith(method, path, form, c.cookie, c.origin, c.host)
}

func (c *setupTestClient) doWith(method, path string, form url.Values, cookie, origin, host string) *httptest.ResponseRecorder {
	c.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if host != "" {
		req.Host = host
	}
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: setupCookieName, Value: cookie})
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, req)
	c.mu.Lock()
	c.bodies = append(c.bodies, w.Body.String())
	c.mu.Unlock()
	return w
}

func (c *setupTestClient) arrive(secret string) *httptest.ResponseRecorder {
	c.t.Helper()
	w := c.doWith(http.MethodGet, "/?s="+url.QueryEscape(secret), nil, "", "", c.host)
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == setupCookieName {
			c.cookie = cookie.Value
		}
	}
	return w
}

func (c *setupTestClient) bodyList() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.bodies...)
}

func newSetupTestFlow(t *testing.T, system *setupFakeSystem, now func() time.Time) (*setupFlow, *setupTestClient) {
	t.Helper()
	auth, err := newSetupAuth()
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(t.TempDir(), "Open Print Room", "print-pc.json")
	const origin = "http://127.0.0.1:54321"
	flow := newSetupFlow(system, configPath, origin, auth, now, setupIdleTimeout)
	client := &setupTestClient{t: t, h: flow.handler(), origin: origin, host: "127.0.0.1:54321"}
	w := client.arrive(auth.openingSecret())
	if w.Code != http.StatusSeeOther {
		t.Fatalf("first arrival status = %d, want %d", w.Code, http.StatusSeeOther)
	}
	if client.cookie == "" {
		t.Fatal("first arrival did not set the setup cookie")
	}
	return flow, client
}

func useSetupPairSuccess(flow *setupFlow, calls *[]setupFakePairCall, token string) {
	flow.pair = func(ctx context.Context, configPath, service, code, queue, name string, color bool) (setupPairResult, error) {
		*calls = append(*calls, setupFakePairCall{
			service: service,
			code:    code,
			queue:   queue,
			name:    name,
			color:   color,
		})
		return setupPairResult{
			config: Config{CAFile: "trusted-ca-from-config"},
			response: pairExchangeResponse{
				PrintPCID:   "harbour-front-pc",
				PrinterID:   "harbour-front",
				PrinterName: name,
				Token:       token,
			},
			codeSent: true,
		}, nil
	}
}

func assertSetupContains(t *testing.T, body string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(body, want) {
			t.Errorf("page does not contain %q:\n%s", want, body)
		}
	}
}

func assertSetupMissing(t *testing.T, text string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if strings.Contains(text, secret) {
			t.Errorf("text leaks %q", secret)
		}
	}
}

func TestSetupFirstArrivalSwapsSecretForHttpOnlyStrictCookie(t *testing.T) {
	system := &setupFakeSystem{}
	auth, err := newSetupAuth()
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(t.TempDir(), "Open Print Room", "print-pc.json")
	const origin = "http://127.0.0.1:54321"
	flow := newSetupFlow(system, configPath, origin, auth, nil, setupIdleTimeout)
	client := &setupTestClient{t: t, h: flow.handler(), origin: origin, host: "127.0.0.1:54321"}
	secret := auth.openingSecret()
	if len(secret) != 64 {
		t.Fatalf("secret length = %d, want 64 hex characters", len(secret))
	}
	if _, err := hex.DecodeString(secret); err != nil {
		t.Fatalf("secret is not hex: %v", err)
	}

	w := client.doWith(http.MethodGet, "/", nil, "", "", client.host)
	if w.Code != http.StatusForbidden {
		t.Fatalf("GET / without cookie status = %d, want %d", w.Code, http.StatusForbidden)
	}
	if strings.TrimSpace(w.Body.String()) != "Forbidden." {
		t.Fatalf("refusal body = %q, want plain Forbidden.", w.Body.String())
	}
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Errorf("refusal Content-Type = %q, want text/plain", w.Header().Get("Content-Type"))
	}

	w = client.doWith(http.MethodGet, "/?s=wrong", nil, "", "", client.host)
	if w.Code != http.StatusForbidden {
		t.Fatalf("GET / with wrong secret status = %d, want %d", w.Code, http.StatusForbidden)
	}

	w = client.doWith(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	}, "", origin, client.host)
	if w.Code != http.StatusForbidden {
		t.Fatalf("POST /step1 without cookie status = %d, want %d", w.Code, http.StatusForbidden)
	}
	if system.listCalls != 0 || system.existingCalls != 0 {
		t.Fatalf("state changed before the secret was redeemed: list=%d existing=%d", system.listCalls, system.existingCalls)
	}

	w = client.arrive(secret)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("first arrival status = %d, want %d", w.Code, http.StatusSeeOther)
	}
	if w.Header().Get("Location") != "/" {
		t.Errorf("first arrival Location = %q, want /", w.Header().Get("Location"))
	}
	if strings.Contains(w.Body.String(), secret) {
		t.Fatal("first arrival response body contains the secret")
	}
	var cookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == setupCookieName {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("first arrival did not set the setup cookie")
	}
	if !cookie.HttpOnly {
		t.Error("setup cookie is not HttpOnly")
	}
	if cookie.SameSite != http.SameSiteStrictMode {
		t.Errorf("setup cookie SameSite = %v, want Strict", cookie.SameSite)
	}
	if cookie.Path != "/" {
		t.Errorf("setup cookie Path = %q, want /", cookie.Path)
	}
	if cookie.Secure {
		t.Error("setup cookie is Secure on plain http loopback")
	}
	if cookie.Value == "" || cookie.Value == secret || strings.Contains(cookie.Value, secret) {
		t.Errorf("setup cookie value %q is empty or derived from the secret", cookie.Value)
	}
	if client.cookie != cookie.Value {
		t.Fatalf("client cookie = %q, want %q", client.cookie, cookie.Value)
	}

	w = client.do(http.MethodGet, "/", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET / with cookie status = %d, want %d", w.Code, http.StatusOK)
	}
	body := w.Body.String()
	assertSetupContains(t, body, "Step 1 of 5", `name="service"`, `name="code"`)
	assertSetupMissing(t, body, secret)

	w = client.doWith(http.MethodGet, "/?s="+url.QueryEscape(secret), nil, client.cookie, "", client.host)
	if w.Code != http.StatusOK {
		t.Fatalf("opening address with the valid cookie status = %d, want %d", w.Code, http.StatusOK)
	}

	w = client.doWith(http.MethodGet, "/?s="+url.QueryEscape(secret), nil, "", "", client.host)
	if w.Code != http.StatusForbidden {
		t.Fatalf("one-time secret without cookie the second time status = %d, want %d", w.Code, http.StatusForbidden)
	}
	if strings.TrimSpace(w.Body.String()) != "Forbidden." {
		t.Fatalf("second arrival body = %q, want plain Forbidden.", w.Body.String())
	}

	w = client.doWith(http.MethodGet, "/", nil, "not-the-cookie", "", client.host)
	if w.Code != http.StatusForbidden {
		t.Fatalf("GET / with wrong cookie status = %d, want %d", w.Code, http.StatusForbidden)
	}
	w = client.doWith(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	}, "not-the-cookie", origin, client.host)
	if w.Code != http.StatusForbidden {
		t.Fatalf("POST /step1 with wrong cookie status = %d, want %d", w.Code, http.StatusForbidden)
	}

	for _, seen := range client.bodyList() {
		if strings.Contains(seen, secret) {
			t.Fatalf("a response leaked the secret:\n%s", seen)
		}
	}
}

func TestSetupAuthSecretAndCookieRules(t *testing.T) {
	first, err := newSetupAuth()
	if err != nil {
		t.Fatal(err)
	}
	second, err := newSetupAuth()
	if err != nil {
		t.Fatal(err)
	}
	secret := first.openingSecret()
	other := second.openingSecret()
	if secret == other {
		t.Fatal("two setups generated the same secret")
	}
	if _, err := hex.DecodeString(secret); err != nil {
		t.Fatalf("opening secret is not hex: %v", err)
	}
	wrong := secret[:len(secret)-1] + "0"
	if wrong == secret {
		wrong = secret[:len(secret)-1] + "1"
	}
	if cookie, ok := first.redeem(wrong); ok || cookie != "" {
		t.Fatal("a wrong secret was accepted")
	}
	cookie, ok := first.redeem(secret)
	if !ok || cookie == "" {
		t.Fatal("the correct secret was refused")
	}
	if _, err := hex.DecodeString(cookie); err != nil {
		t.Fatalf("cookie is not hex: %v", err)
	}
	if cookie == secret {
		t.Fatal("cookie equals the opening secret")
	}
	if !first.validCookie(cookie) {
		t.Fatal("the issued cookie was not accepted")
	}
	if first.validCookie("") {
		t.Error("empty cookie was accepted")
	}
	if first.validCookie(secret) {
		t.Error("the opening secret was accepted as a cookie")
	}
	if first.validCookie(cookie + "0") {
		t.Error("an extended cookie was accepted")
	}
	if first.validCookie(cookie[:len(cookie)-1]) {
		t.Error("a shortened cookie was accepted")
	}
	if _, ok := first.redeem(secret); ok {
		t.Error("the one-time secret was accepted twice")
	}
	if _, ok := first.redeem(""); ok {
		t.Error("an empty secret was accepted")
	}
	if second.validCookie(cookie) {
		t.Error("another setup accepted the first setup's cookie")
	}
}

func TestSetupResponsesSendSecurityHeaders(t *testing.T) {
	system := &setupFakeSystem{existing: true}
	_, client := newSetupTestFlow(t, system, nil)
	responses := []*httptest.ResponseRecorder{
		client.doWith(http.MethodGet, "/", nil, "", "", client.host),
		client.doWith(http.MethodGet, "/?s=wrong", nil, "", "", client.host),
		client.do(http.MethodGet, "/", nil),
		client.do(http.MethodPost, "/repair", nil),
	}
	for i, w := range responses {
		h := w.Header()
		csp := h.Get("Content-Security-Policy")
		for _, want := range []string{"default-src 'none'", "form-action 'self'", "frame-ancestors 'none'", "base-uri 'none'"} {
			if !strings.Contains(csp, want) {
				t.Errorf("response %d CSP = %q, want %q", i, csp, want)
			}
		}
		checks := map[string]string{
			"X-Frame-Options":        "DENY",
			"Cache-Control":          "no-store",
			"X-Content-Type-Options": "nosniff",
			"Referrer-Policy":        "no-referrer",
		}
		for name, want := range checks {
			if got := h.Get(name); got != want {
				t.Errorf("response %d %s = %q, want %q", i, name, got, want)
			}
		}
	}
}

func TestSetupRefusesForeignHostAndOrigin(t *testing.T) {
	system := &setupFakeSystem{existing: true}
	_, client := newSetupTestFlow(t, system, nil)
	w := client.doWith(http.MethodGet, "/", nil, client.cookie, "", "evil.example:54321")
	if w.Code != http.StatusForbidden {
		t.Fatalf("GET / with foreign host status = %d, want %d", w.Code, http.StatusForbidden)
	}
	cases := []struct {
		name   string
		origin string
		host   string
	}{
		{name: "foreign origin", origin: "http://evil.example", host: client.host},
		{name: "missing origin", origin: "", host: client.host},
		{name: "foreign host", origin: client.origin, host: "evil.example:54321"},
	}
	for _, tc := range cases {
		w := client.doWith(http.MethodPost, "/repair", nil, client.cookie, tc.origin, tc.host)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s status = %d, want %d", tc.name, w.Code, http.StatusForbidden)
		}
		if strings.TrimSpace(w.Body.String()) != "Forbidden." {
			t.Errorf("%s body = %q, want plain Forbidden.", tc.name, w.Body.String())
		}
	}
	if system.installCalls != 0 {
		t.Fatalf("repair ran after refused requests: %d calls", system.installCalls)
	}
	w = client.do(http.MethodGet, "/", nil)
	assertSetupContains(t, w.Body.String(), "already installed", "Repair")
	w = client.do(http.MethodPost, "/repair", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Repair finished") {
		t.Fatalf("POST /repair status = %d body:\n%s", w.Code, w.Body.String())
	}
	if system.installCalls != 1 {
		t.Fatalf("repair install calls = %d, want 1", system.installCalls)
	}
}

func TestSetupFlowPairsInstallsAndPrintsTestPage(t *testing.T) {
	const code = "23456-789AB"
	const token = "setup-secret-token"
	system := &setupFakeSystem{printers: []string{"Harbour Front", "Harbour Copy"}}
	flow, client := newSetupTestFlow(t, system, nil)
	var pairCalls []setupFakePairCall
	useSetupPairSuccess(flow, &pairCalls, token)

	w := client.do(http.MethodGet, "/", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET / status = %d", w.Code)
	}
	assertSetupContains(t, w.Body.String(), "Step 1 of 5", `name="service"`, `name="code"`)

	w = client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example/"},
		"code":    {code},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("POST /step1 status = %d", w.Code)
	}
	body := w.Body.String()
	assertSetupContains(t, body, "Step 2 of 5", "Harbour Front", "Harbour Copy", "https://prints.harbour-house.example")
	assertSetupMissing(t, body, code, token)
	if flow.step != stepPrinter {
		t.Fatalf("step after step 1 = %v, want stepPrinter", flow.step)
	}

	w = client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
		"color": {"yes"},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("POST /step2 status = %d", w.Code)
	}
	body = w.Body.String()
	assertSetupContains(t, body, "Step 3 of 5", "Installed", "Front office")
	assertSetupMissing(t, body, code, token)
	if len(pairCalls) != 1 {
		t.Fatalf("pair calls = %d, want 1", len(pairCalls))
	}
	call := pairCalls[0]
	if call.service != "https://prints.harbour-house.example/" || call.code != code || call.queue != "Harbour Front" || call.name != "Front office" || !call.color {
		t.Errorf("pair call = %+v", call)
	}
	configs := system.configs()
	if len(configs) != 1 {
		t.Fatalf("config writes = %d, want 1", len(configs))
	}
	cfg := configs[0]
	if cfg.ServiceURL != "https://prints.harbour-house.example" {
		t.Errorf("config ServiceURL = %q", cfg.ServiceURL)
	}
	if cfg.PrintPCID != "harbour-front-pc" || cfg.PrinterID != "harbour-front" || cfg.Token != token {
		t.Errorf("config ids/token = %q/%q/%q", cfg.PrintPCID, cfg.PrinterID, cfg.Token)
	}
	if cfg.Queue != "Harbour Front" {
		t.Errorf("config Queue = %q", cfg.Queue)
	}
	if cfg.TimeoutMinutes != 30 || cfg.PollSeconds != 25 {
		t.Errorf("config timing = %d/%d, want 30/25", cfg.TimeoutMinutes, cfg.PollSeconds)
	}
	if !strings.HasSuffix(filepath.ToSlash(cfg.TempDir), "/Open Print Room/tmp") {
		t.Errorf("config TempDir = %q", cfg.TempDir)
	}
	if system.installCalls != 1 || system.verifyCalls != 1 || system.registerCalls != 1 {
		t.Errorf("install/verify/register calls = %d/%d/%d, want 1/1/1", system.installCalls, system.verifyCalls, system.registerCalls)
	}
	if got := system.callOrder(); got != "write,install,verify,register" {
		t.Errorf("call order = %q, want write,install,verify,register", got)
	}
	if flow.pairCode != "" {
		t.Error("pairing code was kept after the pairing step")
	}
	if flow.paired.Token != "" {
		t.Error("token was kept after the config was written")
	}

	w = client.do(http.MethodPost, "/step4", nil)
	body = w.Body.String()
	assertSetupContains(t, body, "Step 5 of 5", "Done", "Front office", "https://prints.harbour-house.example", "Close")
	assertSetupMissing(t, body, code, token)
	printed := system.printed()
	if len(printed) != 1 || printed[0].queue != "Harbour Front" || printed[0].name != "Front office" {
		t.Fatalf("test page calls = %+v, want one for Harbour Front / Front office", printed)
	}

	w = client.do(http.MethodPost, "/step4", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("second POST /step4 status = %d", w.Code)
	}
	assertSetupContains(t, w.Body.String(), "Step 5 of 5", "Done")
	if len(system.printed()) != 1 {
		t.Fatalf("second test page request printed again: %d calls", len(system.printed()))
	}

	w = client.do(http.MethodPost, "/close", nil)
	if w.Code != http.StatusOK || !flow.closed {
		t.Fatalf("close status = %d, closed = %v", w.Code, flow.closed)
	}
	assertSetupContains(t, w.Body.String(), "Setup is closed")
	select {
	case <-flow.closedCh:
	default:
		t.Fatal("closed channel was not closed")
	}
	w = client.do(http.MethodGet, "/", nil)
	assertSetupContains(t, w.Body.String(), "Setup is closed")
	if len(system.printed()) != 1 || system.installCalls != 1 {
		t.Errorf("closed page repeated work: print=%d install=%d", len(system.printed()), system.installCalls)
	}

	logs := system.logsText()
	if logs == "" {
		t.Fatal("setup wrote no log lines")
	}
	assertSetupMissing(t, logs, code, token)
	assertSetupMissing(t, strings.Join(client.bodyList(), "\n"), code, token)
}

func TestSetupFlowWrongCodeAllowsRetry(t *testing.T) {
	const badCode = "BAD-CODE-1"
	const goodCode = "23456-789AB"
	const token = "retry-secret-token"
	system := &setupFakeSystem{printers: []string{"Harbour Front"}}
	flow, client := newSetupTestFlow(t, system, nil)
	attempts := 0
	flow.pair = func(ctx context.Context, configPath, service, code, queue, name string, color bool) (setupPairResult, error) {
		attempts++
		if code == badCode {
			return setupPairResult{codeSent: true}, &pairServiceError{status: http.StatusNotFound, err: errors.New("pairing code is not valid or could not be used")}
		}
		if code != goodCode {
			return setupPairResult{codeSent: true}, errors.New("unexpected pairing code")
		}
		return setupPairResult{
			config: Config{},
			response: pairExchangeResponse{
				PrintPCID:   "harbour-front-pc",
				PrinterID:   "harbour-front",
				PrinterName: name,
				Token:       token,
			},
			codeSent: true,
		}, nil
	}

	client.do(http.MethodGet, "/", nil)
	client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {badCode},
	})
	w := client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	body := w.Body.String()
	assertSetupContains(t, body, "Step 1 of 5", "pairing code is not valid or has expired", `value="https://prints.harbour-house.example"`)
	assertSetupMissing(t, body, badCode, token)
	if flow.step != stepPair {
		t.Errorf("step after wrong code = %v, want stepPair", flow.step)
	}
	if flow.pairCode != "" {
		t.Error("wrong pairing code was kept after the service refused it")
	}
	if len(system.configs()) != 0 || system.installCalls != 0 {
		t.Errorf("wrong code wrote config or installed: %d/%d", len(system.configs()), system.installCalls)
	}

	w = client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {goodCode},
	})
	assertSetupContains(t, w.Body.String(), "Step 2 of 5")
	w = client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	body = w.Body.String()
	assertSetupContains(t, body, "Step 3 of 5", "Installed")
	assertSetupMissing(t, body, badCode, goodCode, token)
	if attempts != 2 {
		t.Errorf("pair attempts = %d, want 2", attempts)
	}
	if len(system.configs()) != 1 || system.installCalls != 1 {
		t.Errorf("config writes/install calls = %d/%d, want 1/1", len(system.configs()), system.installCalls)
	}
}

func TestSetupFlowPairingFailuresReturnToStep1(t *testing.T) {
	cases := []struct {
		name      string
		result    setupPairResult
		err       error
		want      string
		notWanted string
	}{
		{
			name:   "too many requests",
			result: setupPairResult{codeSent: true},
			err:    &pairServiceError{status: http.StatusTooManyRequests, err: errors.New("pairing code is not valid or could not be used")},
			want:   "pairing code is not valid or has expired",
		},
		{
			name:      "server error",
			result:    setupPairResult{codeSent: true},
			err:       &pairServiceError{status: http.StatusInternalServerError, err: errors.New("pairing code is not valid or could not be used")},
			want:      "Pairing could not be completed",
			notWanted: "pairing code is not valid or has expired",
		},
		{
			name:   "network failure",
			result: setupPairResult{codeSent: true},
			err:    errors.New("pair request failed"),
			want:   "Pairing could not be completed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const code = "23456-789AB"
			system := &setupFakeSystem{printers: []string{"Harbour Front"}}
			flow, client := newSetupTestFlow(t, system, nil)
			flow.pair = func(ctx context.Context, configPath, service, code, queue, name string, color bool) (setupPairResult, error) {
				return tc.result, tc.err
			}
			client.do(http.MethodGet, "/", nil)
			client.do(http.MethodPost, "/step1", url.Values{
				"service": {"https://prints.harbour-house.example"},
				"code":    {code},
			})
			w := client.do(http.MethodPost, "/step2", url.Values{
				"queue": {"Harbour Front"},
				"name":  {"Front office"},
			})
			body := w.Body.String()
			assertSetupContains(t, body, "Step 1 of 5", `value="https://prints.harbour-house.example"`, tc.want)
			assertSetupMissing(t, body, code)
			if tc.notWanted != "" {
				assertSetupMissing(t, body, tc.notWanted)
			}
			if flow.step != stepPair {
				t.Errorf("step = %v, want stepPair", flow.step)
			}
			if flow.pairCode != "" {
				t.Error("pairing code was kept after the exchange could not be completed")
			}
			if len(system.configs()) != 0 || system.installCalls != 0 {
				t.Errorf("failed pairing wrote config or installed: %d/%d", len(system.configs()), system.installCalls)
			}
		})
	}
}

func TestSetupFlowRefusedPrinterNameShowsPairMessageAndKeepsCode(t *testing.T) {
	const code = "23456-789AB"
	const token = "never-issued-token"
	const refusal = "pairing was refused: A printer with this name already exists. The pairing code was not used and is still good."
	system := &setupFakeSystem{printers: []string{"Harbour Front"}}
	flow, client := newSetupTestFlow(t, system, nil)
	calls := 0
	flow.pair = func(ctx context.Context, configPath, service, code, queue, name string, color bool) (setupPairResult, error) {
		calls++
		if calls == 1 {
			return setupPairResult{codeSent: true}, &pairServiceError{status: http.StatusBadRequest, err: errors.New(refusal)}
		}
		return setupPairResult{
			config: Config{},
			response: pairExchangeResponse{
				PrintPCID:   "harbour-front-pc",
				PrinterID:   "harbour-front",
				PrinterName: name,
				Token:       token,
			},
			codeSent: true,
		}, nil
	}

	client.do(http.MethodGet, "/", nil)
	client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {code},
	})
	w := client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	body := w.Body.String()
	assertSetupContains(t, body, "Step 2 of 5", refusal, `value="Front office"`, "Harbour Front")
	assertSetupMissing(t, body, code, token)
	if flow.step != stepPrinter {
		t.Errorf("step after a 400 = %v, want stepPrinter", flow.step)
	}
	if flow.pairCode != code {
		t.Fatal("pairing code was dropped after a 400 that did not use it")
	}
	if len(system.configs()) != 0 || system.installCalls != 0 {
		t.Errorf("refused pairing wrote config or installed: %d/%d", len(system.configs()), system.installCalls)
	}

	w = client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	body = w.Body.String()
	assertSetupContains(t, body, "Step 3 of 5", "Installed")
	assertSetupMissing(t, body, code, token)
	if calls != 2 {
		t.Errorf("pair calls = %d, want 2", calls)
	}
}

func TestSetupFlowConfigFolderNotReadyKeepsCodeAndStaysOnStep2(t *testing.T) {
	const code = "23456-789AB"
	const token = "token-after-retry"
	system := &setupFakeSystem{printers: []string{"Harbour Front"}}
	flow, client := newSetupTestFlow(t, system, nil)
	attempts := 0
	flow.pair = func(ctx context.Context, configPath, service, code, queue, name string, color bool) (setupPairResult, error) {
		attempts++
		if attempts == 1 {
			return setupPairResult{codeSent: false}, errors.New("config folder is not writable")
		}
		return setupPairResult{
			config: Config{},
			response: pairExchangeResponse{
				PrintPCID:   "harbour-front-pc",
				PrinterID:   "harbour-front",
				PrinterName: name,
				Token:       token,
			},
			codeSent: true,
		}, nil
	}

	client.do(http.MethodGet, "/", nil)
	client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {code},
	})
	w := client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	body := w.Body.String()
	assertSetupContains(t, body, "Step 2 of 5", "config folder is not writable", "pairing code was not used and is still good")
	assertSetupMissing(t, body, code, token)
	if flow.step != stepPrinter || flow.pairCode != code {
		t.Fatalf("step/pairCode = %v/%q, want stepPrinter with the code kept", flow.step, flow.pairCode)
	}
	if len(system.configs()) != 0 || system.installCalls != 0 {
		t.Errorf("folder failure wrote config or installed: %d/%d", len(system.configs()), system.installCalls)
	}

	w = client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	assertSetupContains(t, w.Body.String(), "Step 3 of 5", "Installed")
	if attempts != 2 {
		t.Errorf("pair attempts = %d, want 2", attempts)
	}
}

func TestValidSetupPrinterNameMatchesServiceRules(t *testing.T) {
	accepted := []string{
		"Desk",
		"Front desk",
		"Front office color",
		"Café",
		"2nd floor",
		"Front-Desk_1.0 (2)/&",
		strings.Repeat("a", 60),
	}
	for _, name := range accepted {
		if !validSetupPrinterName(name) {
			t.Errorf("validSetupPrinterName(%q) = false, want true", name)
		}
	}
	refused := []string{
		"",
		" Desk",
		"Desk ",
		"Desk\t",
		"Desk\n",
		"Desk\r",
		"a'b",
		"a\u2018b",
		"a\u2019b",
		"a\u201ab",
		"a\u201bb",
		"a;b",
		"a$b",
		"a`b",
		"a\\b",
		"a<b",
		"a>b",
		"a|b",
		"a:b",
		"cafe\u0301",
		"e\u0301",
		strings.Repeat("a", 61),
		"Desk\x00",
		"Desk\x1b",
		"Desk\u0085",
		"Desk\u2028",
		"Desk\u2029",
	}
	for _, name := range refused {
		if validSetupPrinterName(name) {
			t.Errorf("validSetupPrinterName(%q) = true, want false", name)
		}
	}
}

func TestSetupFlowValidatesInputs(t *testing.T) {
	system := &setupFakeSystem{printers: []string{"Harbour Front"}}
	flow, client := newSetupTestFlow(t, system, nil)
	var pairCalls []setupFakePairCall
	useSetupPairSuccess(flow, &pairCalls, "validated-token")

	client.do(http.MethodGet, "/", nil)

	w := client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"   "},
	})
	assertSetupContains(t, w.Body.String(), "Step 1 of 5", "Enter the pairing code")
	if system.listCalls != 0 {
		t.Errorf("printers listed before a code was entered: %d", system.listCalls)
	}

	badServices := []string{
		"http://prints.harbour-house.example",
		"https://user:pass@prints.harbour-house.example",
		"https://prints.harbour-house.example/?x=1",
		"https://prints.harbour-house.example/#part",
		"ftp://prints.harbour-house.example",
		"not a url",
	}
	for _, service := range badServices {
		w = client.do(http.MethodPost, "/step1", url.Values{
			"service": {service},
			"code":    {"23456-789AB"},
		})
		assertSetupContains(t, w.Body.String(), "Step 1 of 5", "Enter the service address")
		if flow.step != stepPair {
			t.Fatalf("service %q moved to step %v", service, flow.step)
		}
	}
	if system.listCalls != 0 {
		t.Errorf("printers listed with an unsafe service address: %d", system.listCalls)
	}

	w = client.do(http.MethodPost, "/step1", url.Values{
		"service": {" https://prints.harbour-house.example "},
		"code":    {"23456-789AB"},
	})
	assertSetupContains(t, w.Body.String(), "Step 2 of 5")
	if system.listCalls != 1 {
		t.Errorf("printer list calls = %d, want 1", system.listCalls)
	}

	w = client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Not Installed"},
		"name":  {"Front office"},
	})
	assertSetupContains(t, w.Body.String(), "Step 2 of 5", "Choose a printer from the list")
	if len(pairCalls) != 0 {
		t.Fatalf("pair ran with a queue that is not installed: %d calls", len(pairCalls))
	}

	w = client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"   "},
	})
	assertSetupContains(t, w.Body.String(), "Step 2 of 5", "Give the printer a name")
	if len(pairCalls) != 0 {
		t.Fatalf("pair ran with an empty printer name: %d calls", len(pairCalls))
	}

	for _, badName := range []string{"Bad;Name", "Front <desk>", strings.Repeat("a", 61), "cafe\u0301"} {
		w = client.do(http.MethodPost, "/step2", url.Values{
			"queue": {"Harbour Front"},
			"name":  {badName},
		})
		assertSetupContains(t, w.Body.String(), "Step 2 of 5", "letters, digits, space", "at most 60 characters")
		if flow.step != stepPrinter {
			t.Fatalf("bad printer name %q moved to step %v", badName, flow.step)
		}
	}
	if len(pairCalls) != 0 {
		t.Fatalf("pair ran with a printer name the service would refuse: %d calls", len(pairCalls))
	}

	w = client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	assertSetupContains(t, w.Body.String(), "Step 3 of 5", "Installed")
	if len(pairCalls) != 1 || pairCalls[0].color {
		t.Fatalf("pair call = %+v, want one call with color false", pairCalls)
	}
}

func TestSetupFlowEscapesPrinterQueueNameAndService(t *testing.T) {
	const hostilePrinter = `<script>alert("printer")</script>`
	const hostileService = `https://prints.harbour-house.example/a&b`
	const goodName = `Front & (desk)/1`
	system := &setupFakeSystem{printers: []string{hostilePrinter}}
	flow, client := newSetupTestFlow(t, system, nil)
	var pairCalls []setupFakePairCall
	useSetupPairSuccess(flow, &pairCalls, "escape-token")

	w := client.do(http.MethodPost, "/step1", url.Values{
		"service": {hostileService},
		"code":    {"23456-789AB"},
	})
	body := w.Body.String()
	if strings.Contains(body, "<script>") || strings.Contains(body, hostileService) {
		t.Fatalf("step 2 page did not escape the queue or service:\n%s", body)
	}
	assertSetupContains(t, body, "Step 2 of 5", "&lt;script&gt;", "&lt;/script&gt;", "a&amp;b")

	w = client.do(http.MethodPost, "/step2", url.Values{
		"queue": {hostilePrinter},
		"name":  {goodName},
	})
	body = w.Body.String()
	assertSetupContains(t, body, "Step 3 of 5", "Front &amp; (desk)/1")
	assertSetupMissing(t, body, hostilePrinter)

	w = client.do(http.MethodPost, "/step4", nil)
	body = w.Body.String()
	assertSetupContains(t, body, "Step 5 of 5", "Front &amp; (desk)/1", "a&amp;b")
	if strings.Contains(body, hostileService) || strings.Contains(body, hostilePrinter) {
		t.Fatalf("done page contains unescaped values:\n%s", body)
	}

	flow2, client2 := newSetupTestFlow(t, &setupFakeSystem{printers: []string{"Harbour Front"}}, nil)
	flow2.pair = func(ctx context.Context, configPath, service, code, queue, name string, color bool) (setupPairResult, error) {
		return setupPairResult{codeSent: true}, &pairServiceError{
			status: http.StatusBadRequest,
			err:    errors.New(`pairing was refused: <b>bad</b> & "x" The pairing code was not used and is still good.`),
		}
	}
	client2.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	})
	w = client2.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	body = w.Body.String()
	if strings.Contains(body, "<b>bad</b>") {
		t.Fatalf("refusal message was not escaped:\n%s", body)
	}
	assertSetupContains(t, body, "&lt;b&gt;bad&lt;/b&gt;", "&amp;", "&#34;x&#34;")
}

func TestSetupFlowNoPrintersAllowsRescan(t *testing.T) {
	system := &setupFakeSystem{}
	_, client := newSetupTestFlow(t, system, nil)
	client.do(http.MethodGet, "/", nil)
	w := client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	})
	assertSetupContains(t, w.Body.String(), "Step 2 of 5", "No printers are installed", "Check again")
	system.printers = []string{"Harbour Copy"}
	w = client.do(http.MethodPost, "/rescan", nil)
	assertSetupContains(t, w.Body.String(), "Step 2 of 5", "Harbour Copy")
	if system.listCalls != 2 {
		t.Errorf("printer list calls = %d, want 2", system.listCalls)
	}

	system2 := &setupFakeSystem{listErr: errors.New("spooler unavailable")}
	_, client2 := newSetupTestFlow(t, system2, nil)
	w = client2.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	})
	assertSetupContains(t, w.Body.String(), "Step 2 of 5", "could not be read", "Check again")
	system2.listErr = nil
	system2.printers = []string{"Harbour Front"}
	w = client2.do(http.MethodPost, "/rescan", nil)
	assertSetupContains(t, w.Body.String(), "Harbour Front")
}

func TestSetupFlowInstallFailureCanRetryOncePerPage(t *testing.T) {
	system := &setupFakeSystem{printers: []string{"Harbour Front"}, installErr: errors.New("sc create failed")}
	flow, client := newSetupTestFlow(t, system, nil)
	var pairCalls []setupFakePairCall
	useSetupPairSuccess(flow, &pairCalls, "install-retry-token")

	client.do(http.MethodGet, "/", nil)
	client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	})
	w := client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	body := w.Body.String()
	assertSetupContains(t, body, "Step 3 of 5", "could not be installed", "Refresh this page to try again")
	assertSetupMissing(t, body, "23456-789AB", "install-retry-token")
	if flow.step != stepInstallError {
		t.Fatalf("step after install failure = %v, want stepInstallError", flow.step)
	}
	if len(system.configs()) != 1 || system.installCalls != 1 {
		t.Fatalf("config writes/install calls = %d/%d, want 1/1", len(system.configs()), system.installCalls)
	}

	w = client.do(http.MethodPost, "/step3", nil)
	body = w.Body.String()
	assertSetupContains(t, body, "Step 3 of 5", "could not be installed", "Refresh this page to try again")
	assertSetupMissing(t, body, `action="/step3"`)
	if system.installCalls != 1 {
		t.Fatalf("immediate repeat of POST /step3 installed again: %d calls, want 1", system.installCalls)
	}

	w = client.do(http.MethodPost, "/step3", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("repeated POST /step3 status = %d", w.Code)
	}
	assertSetupContains(t, w.Body.String(), "Step 3 of 5", "Refresh this page to try again")
	assertSetupMissing(t, w.Body.String(), `action="/step3"`)
	if system.installCalls != 1 {
		t.Fatalf("repeated POST /step3 installed again: %d calls, want 1", system.installCalls)
	}
	if len(pairCalls) != 1 || len(system.configs()) != 1 {
		t.Fatalf("install retry paired or rewrote the config: pair=%d config=%d", len(pairCalls), len(system.configs()))
	}

	w = client.do(http.MethodGet, "/", nil)
	assertSetupContains(t, w.Body.String(), "Step 3 of 5", "Try again", `action="/step3"`)
	system.installErr = nil
	w = client.do(http.MethodPost, "/step3", nil)
	body = w.Body.String()
	assertSetupContains(t, body, "Step 3 of 5", "Installed")
	assertSetupMissing(t, body, "23456-789AB", "install-retry-token")
	if system.installCalls != 2 {
		t.Fatalf("install calls after successful retry = %d, want 2", system.installCalls)
	}
	if len(pairCalls) != 1 || len(system.configs()) != 1 {
		t.Fatalf("successful retry paired or wrote config again: pair=%d config=%d", len(pairCalls), len(system.configs()))
	}

	w = client.do(http.MethodPost, "/step3", nil)
	assertSetupContains(t, w.Body.String(), "Step 3 of 5", "Installed")
	if system.installCalls != 2 {
		t.Fatalf("repeated POST /step3 after success installed again: %d calls", system.installCalls)
	}
}

func TestSetupFlowVerifyManifestBeforeInstalledAppsEntry(t *testing.T) {
	system := &setupFakeSystem{printers: []string{"Harbour Front"}, verifyErr: errors.New("manifest missing")}
	flow, client := newSetupTestFlow(t, system, nil)
	var pairCalls []setupFakePairCall
	useSetupPairSuccess(flow, &pairCalls, "manifest-order-token")

	client.do(http.MethodGet, "/", nil)
	client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	})
	w := client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	body := w.Body.String()
	assertSetupContains(t, body, "Step 3 of 5", "administrator rights manifest", "Refresh this page to try again")
	assertSetupMissing(t, body, "23456-789AB", "manifest-order-token")
	if system.registerCalls != 0 {
		t.Fatalf("Installed apps entry was registered although the manifest check failed: %d", system.registerCalls)
	}
	if system.installCalls != 1 || system.verifyCalls != 1 {
		t.Fatalf("install/verify calls = %d/%d, want 1/1", system.installCalls, system.verifyCalls)
	}
	if got := system.callOrder(); got != "write,install,verify" {
		t.Errorf("call order = %q, want write,install,verify", got)
	}

	system.verifyErr = nil
	client.do(http.MethodGet, "/", nil)
	w = client.do(http.MethodPost, "/step3", nil)
	body = w.Body.String()
	assertSetupContains(t, body, "Step 3 of 5", "Installed")
	if system.registerCalls != 1 {
		t.Fatalf("Installed apps entry calls = %d, want 1", system.registerCalls)
	}
	if got := system.callOrder(); got != "write,install,verify,install,verify,register" {
		t.Errorf("call order after retry = %q", got)
	}
	if len(pairCalls) != 1 || len(system.configs()) != 1 {
		t.Errorf("retry paired or wrote config again: pair=%d config=%d", len(pairCalls), len(system.configs()))
	}

	system2 := &setupFakeSystem{printers: []string{"Harbour Front"}, registerErr: errors.New("reg add failed")}
	flow2, client2 := newSetupTestFlow(t, system2, nil)
	var pairCalls2 []setupFakePairCall
	useSetupPairSuccess(flow2, &pairCalls2, "register-retry-token")
	client2.do(http.MethodGet, "/", nil)
	client2.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	})
	w = client2.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	assertSetupContains(t, w.Body.String(), "Step 3 of 5", "Installed apps", "Refresh this page to try again")
	if system2.installCalls != 1 || system2.verifyCalls != 1 || system2.registerCalls != 1 {
		t.Fatalf("install/verify/register = %d/%d/%d, want 1/1/1", system2.installCalls, system2.verifyCalls, system2.registerCalls)
	}
	system2.registerErr = nil
	client2.do(http.MethodGet, "/", nil)
	w = client2.do(http.MethodPost, "/step3", nil)
	assertSetupContains(t, w.Body.String(), "Step 3 of 5", "Installed")
	if system2.installCalls != 1 || system2.verifyCalls != 1 || system2.registerCalls != 2 {
		t.Fatalf("after register retry install/verify/register = %d/%d/%d, want 1/1/2", system2.installCalls, system2.verifyCalls, system2.registerCalls)
	}
	if len(system2.configs()) != 1 || len(pairCalls2) != 1 {
		t.Errorf("register retry wrote config or paired again: config=%d pair=%d", len(system2.configs()), len(pairCalls2))
	}
}

func TestSetupFlowSecondRunDetectsInstallAndOffersRepairAndUninstall(t *testing.T) {
	system := &setupFakeSystem{printers: []string{"Harbour Front"}}
	firstFlow, firstClient := newSetupTestFlow(t, system, nil)
	var pairCalls []setupFakePairCall
	useSetupPairSuccess(firstFlow, &pairCalls, "second-run-token")
	firstClient.do(http.MethodGet, "/", nil)
	firstClient.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	})
	firstClient.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	if system.installCalls != 1 {
		t.Fatalf("first run install calls = %d, want 1", system.installCalls)
	}

	system.existing = true
	beforeExisting := system.existingCalls
	auth, err := newSetupAuth()
	if err != nil {
		t.Fatal(err)
	}
	const origin = "http://127.0.0.1:54321"
	secondFlow := newSetupFlow(system, firstFlow.configPath, origin, auth, nil, setupIdleTimeout)
	secondClient := &setupTestClient{t: t, h: secondFlow.handler(), origin: origin, host: "127.0.0.1:54321"}
	secondClient.arrive(auth.openingSecret())

	w := secondClient.do(http.MethodGet, "/", nil)
	body := w.Body.String()
	assertSetupContains(t, body, "already installed", "Repair", "Uninstall")
	if len(pairCalls) != 1 || len(system.configs()) != 1 || system.installCalls != 1 {
		t.Fatalf("second run duplicated work: pair=%d config=%d install=%d", len(pairCalls), len(system.configs()), system.installCalls)
	}
	if secondFlow.step != stepExisting {
		t.Fatalf("second run step = %v, want stepExisting", secondFlow.step)
	}
	secondClient.do(http.MethodGet, "/", nil)
	if system.existingCalls != beforeExisting+1 {
		t.Errorf("existing install check calls = %d, want %d", system.existingCalls, beforeExisting+1)
	}

	w = secondClient.do(http.MethodPost, "/repair", nil)
	body = w.Body.String()
	assertSetupContains(t, body, "Repair finished", "installed and running")
	if system.installCalls != 2 || system.verifyCalls != 2 || system.registerCalls != 2 {
		t.Errorf("repair install/verify/register = %d/%d/%d, want 2/2/2", system.installCalls, system.verifyCalls, system.registerCalls)
	}
	if len(system.configs()) != 1 || len(pairCalls) != 1 {
		t.Errorf("repair paired or wrote config: pair=%d config=%d", len(pairCalls), len(system.configs()))
	}
	w = secondClient.do(http.MethodPost, "/repair", nil)
	assertSetupContains(t, w.Body.String(), "Repair finished")
	if system.installCalls != 2 {
		t.Errorf("repeated repair installed again: %d calls", system.installCalls)
	}

	w = secondClient.do(http.MethodPost, "/uninstall", nil)
	assertSetupContains(t, w.Body.String(), "Remove Open Print Room?", "cannot be undone")
	if len(system.uninstallLog()) != 0 {
		t.Fatalf("uninstall ran before confirmation: %v", system.uninstallLog())
	}
	w = secondClient.do(http.MethodPost, "/cancel", nil)
	assertSetupContains(t, w.Body.String(), "already installed")
	if len(system.uninstallLog()) != 0 {
		t.Fatalf("uninstall ran after cancel: %v", system.uninstallLog())
	}

	w = secondClient.do(http.MethodPost, "/uninstall", nil)
	assertSetupContains(t, w.Body.String(), "Remove Open Print Room?")
	w = secondClient.do(http.MethodPost, "/uninstall/confirm", nil)
	assertSetupContains(t, w.Body.String(), "was removed")
	calls := system.uninstallLog()
	if len(calls) != 1 || !calls[0] {
		t.Fatalf("uninstall calls = %v, want [true]", calls)
	}
	if secondFlow.step != stepRemoved {
		t.Fatalf("step after uninstall = %v, want stepRemoved", secondFlow.step)
	}
	w = secondClient.do(http.MethodPost, "/uninstall/confirm", nil)
	assertSetupContains(t, w.Body.String(), "was removed")
	if len(system.uninstallLog()) != 1 {
		t.Fatalf("repeated uninstall confirm ran uninstall again: %v", system.uninstallLog())
	}

	w = secondClient.do(http.MethodPost, "/close", nil)
	assertSetupContains(t, w.Body.String(), "Setup is closed")
	if !secondFlow.closed {
		t.Fatal("second flow did not close")
	}
}

func TestSetupFlowRepairAndUninstallErrorsStayOnExistingPage(t *testing.T) {
	system := &setupFakeSystem{existing: true, installErr: errors.New("install failed"), uninstallErr: errors.New("uninstall failed")}
	flow, client := newSetupTestFlow(t, system, nil)
	w := client.do(http.MethodPost, "/repair", nil)
	assertSetupContains(t, w.Body.String(), "already installed", "Repair could not reinstall", "Refresh this page to try again")
	if flow.step != stepExisting || system.registerCalls != 0 {
		t.Fatalf("failed repair step/register = %v/%d", flow.step, system.registerCalls)
	}
	if system.installCalls != 1 {
		t.Fatalf("repair install calls = %d, want 1", system.installCalls)
	}
	w = client.do(http.MethodPost, "/repair", nil)
	assertSetupContains(t, w.Body.String(), "Refresh this page to try again")
	assertSetupMissing(t, w.Body.String(), `action="/repair"`)
	if system.installCalls != 1 {
		t.Fatalf("immediate repeated POST /repair installed again: %d calls", system.installCalls)
	}
	system.installErr = nil
	client.do(http.MethodGet, "/", nil)
	w = client.do(http.MethodPost, "/repair", nil)
	assertSetupContains(t, w.Body.String(), "Repair finished")
	if system.installCalls != 2 {
		t.Fatalf("repair install calls after retry = %d, want 2", system.installCalls)
	}

	system2 := &setupFakeSystem{existing: true, uninstallErr: errors.New("uninstall failed")}
	flow2, client2 := newSetupTestFlow(t, system2, nil)
	client2.do(http.MethodPost, "/uninstall", nil)
	w = client2.do(http.MethodPost, "/uninstall/confirm", nil)
	assertSetupContains(t, w.Body.String(), "already installed", "could not be removed")
	if flow2.step != stepExisting {
		t.Fatalf("step after failed uninstall = %v, want stepExisting", flow2.step)
	}
	system2.uninstallErr = nil
	client2.do(http.MethodPost, "/uninstall", nil)
	w = client2.do(http.MethodPost, "/uninstall/confirm", nil)
	assertSetupContains(t, w.Body.String(), "was removed")
	if len(system2.uninstallLog()) != 2 {
		t.Fatalf("uninstall calls = %d, want 2", len(system2.uninstallLog()))
	}
}

func TestSetupFlowAlwaysTheRealStepAndIdempotentRepeats(t *testing.T) {
	system := &setupFakeSystem{printers: []string{"Harbour Front"}}
	flow, client := newSetupTestFlow(t, system, nil)
	var pairCalls []setupFakePairCall
	useSetupPairSuccess(flow, &pairCalls, "idempotent-token")

	client.do(http.MethodGet, "/", nil)
	for _, tc := range []struct {
		path string
		form url.Values
	}{
		{path: "/step2", form: url.Values{"queue": {"Harbour Front"}, "name": {"Front office"}}},
		{path: "/step3"},
		{path: "/step4"},
		{path: "/rescan"},
		{path: "/repair"},
		{path: "/uninstall"},
		{path: "/uninstall/confirm"},
		{path: "/cancel"},
	} {
		w := client.do(http.MethodPost, tc.path, tc.form)
		if w.Code != http.StatusOK {
			t.Fatalf("POST %s in stepPair status = %d", tc.path, w.Code)
		}
		assertSetupContains(t, w.Body.String(), "Step 1 of 5")
	}
	if len(pairCalls) != 0 || len(system.configs()) != 0 || system.installCalls != 0 || len(system.printed()) != 0 || len(system.uninstallLog()) != 0 {
		t.Fatalf("out-of-order steps changed state: pair=%d config=%d install=%d print=%d uninstall=%v", len(pairCalls), len(system.configs()), system.installCalls, len(system.printed()), system.uninstallLog())
	}

	client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	})
	w := client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	assertSetupContains(t, w.Body.String(), "Step 3 of 5", "Installed")

	w = client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Another name"},
	})
	assertSetupContains(t, w.Body.String(), "Step 3 of 5", "Installed")
	w = client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://other.harbour-house.example"},
		"code":    {"99999-99999"},
	})
	assertSetupContains(t, w.Body.String(), "Step 3 of 5", "Installed")
	if len(pairCalls) != 1 || system.installCalls != 1 || len(system.configs()) != 1 {
		t.Fatalf("repeated steps duplicated work: pair=%d install=%d config=%d", len(pairCalls), system.installCalls, len(system.configs()))
	}

	client.do(http.MethodPost, "/step4", nil)
	for _, path := range []string{"/step1", "/step2", "/step3", "/step4", "/rescan", "/repair", "/uninstall", "/uninstall/confirm"} {
		w = client.do(http.MethodPost, path, url.Values{"queue": {"Harbour Front"}, "name": {"Front office"}, "service": {"https://prints.harbour-house.example"}, "code": {"23456-789AB"}})
		if w.Code != http.StatusOK {
			t.Fatalf("POST %s after done status = %d", path, w.Code)
		}
		assertSetupContains(t, w.Body.String(), "Step 5 of 5", "Done")
	}
	if len(pairCalls) != 1 || system.installCalls != 1 || len(system.printed()) != 1 || len(system.uninstallLog()) != 0 {
		t.Fatalf("repeated steps after done changed state: pair=%d install=%d print=%d uninstall=%v", len(pairCalls), system.installCalls, len(system.printed()), system.uninstallLog())
	}
}

func TestSetupFlowConcurrentDoubleClickDoesNotPairOrInstallTwice(t *testing.T) {
	system := &setupFakeSystem{printers: []string{"Harbour Front"}}
	flow, client := newSetupTestFlow(t, system, nil)
	entered := make(chan struct{})
	release := make(chan struct{})
	var pairCalls int
	var pairMu sync.Mutex
	flow.pair = func(ctx context.Context, configPath, service, code, queue, name string, color bool) (setupPairResult, error) {
		pairMu.Lock()
		pairCalls++
		first := pairCalls == 1
		pairMu.Unlock()
		if first {
			close(entered)
			<-release
		}
		return setupPairResult{
			config: Config{},
			response: pairExchangeResponse{
				PrintPCID:   "harbour-front-pc",
				PrinterID:   "harbour-front",
				PrinterName: name,
				Token:       "double-click-token",
			},
			codeSent: true,
		}, nil
	}

	client.do(http.MethodGet, "/", nil)
	client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	})
	form := url.Values{"queue": {"Harbour Front"}, "name": {"Front office"}}
	results := make(chan *httptest.ResponseRecorder, 2)
	go func() {
		results <- client.do(http.MethodPost, "/step2", form)
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first POST /step2 never reached pairing")
	}
	go func() {
		results <- client.do(http.MethodPost, "/step2", form)
	}()
	time.Sleep(20 * time.Millisecond)
	close(release)
	first := <-results
	second := <-results
	for i, w := range []*httptest.ResponseRecorder{first, second} {
		if w.Code != http.StatusOK {
			t.Fatalf("POST /step2 #%d status = %d", i+1, w.Code)
		}
		assertSetupContains(t, w.Body.String(), "Step 3 of 5", "Installed")
	}
	if pairCalls != 1 || system.installCalls != 1 || len(system.configs()) != 1 {
		t.Fatalf("double click paired or installed twice: pair=%d install=%d config=%d", pairCalls, system.installCalls, len(system.configs()))
	}
}

func TestSetupFlowTestPageFailureAllowsRetryOncePerPageAndPrintsOnce(t *testing.T) {
	system := &setupFakeSystem{printers: []string{"Harbour Front"}, printErr: errors.New("spool failed")}
	flow, client := newSetupTestFlow(t, system, nil)
	var pairCalls []setupFakePairCall
	useSetupPairSuccess(flow, &pairCalls, "test-page-token")
	client.do(http.MethodGet, "/", nil)
	client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	})
	client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})

	w := client.do(http.MethodPost, "/step4", nil)
	body := w.Body.String()
	assertSetupContains(t, body, "Step 4 of 5", "could not be printed", "Refresh this page to try again")
	assertSetupMissing(t, body, "23456-789AB", "test-page-token")
	assertSetupMissing(t, body, `action="/step4"`)
	if flow.step != stepTestError || len(system.printed()) != 1 {
		t.Fatalf("step/print calls = %v/%d, want stepTestError/1", flow.step, len(system.printed()))
	}

	w = client.do(http.MethodPost, "/step4", nil)
	body = w.Body.String()
	assertSetupContains(t, body, "Step 4 of 5", "Refresh this page to try again")
	if w.Code != http.StatusOK {
		t.Fatalf("repeated POST /step4 status = %d", w.Code)
	}
	if len(system.printed()) != 1 {
		t.Fatalf("immediate repeated POST /step4 printed again: %d calls", len(system.printed()))
	}

	w = client.do(http.MethodGet, "/", nil)
	body = w.Body.String()
	assertSetupContains(t, body, "Step 4 of 5", "Try the test page again", `action="/step4"`)
	system.printErr = nil
	w = client.do(http.MethodPost, "/step4", nil)
	body = w.Body.String()
	assertSetupContains(t, body, "Step 5 of 5", "Done")
	if len(system.printed()) != 2 {
		t.Fatalf("test page calls after successful retry = %d, want 2", len(system.printed()))
	}
	w = client.do(http.MethodPost, "/step4", nil)
	assertSetupContains(t, w.Body.String(), "Step 5 of 5", "Done")
	if len(system.printed()) != 2 {
		t.Fatalf("done page printed again: %d calls", len(system.printed()))
	}
}

func TestSetupFlowConcurrentTestPageClickPrintsOnce(t *testing.T) {
	system := &setupFakeSystem{printers: []string{"Harbour Front"}}
	entered := make(chan struct{})
	release := make(chan struct{})
	var printMu sync.Mutex
	printCalls := 0
	system.printFn = func(queue, name string) error {
		printMu.Lock()
		printCalls++
		first := printCalls == 1
		printMu.Unlock()
		if first {
			close(entered)
			<-release
		}
		return nil
	}
	flow, client := newSetupTestFlow(t, system, nil)
	var pairCalls []setupFakePairCall
	useSetupPairSuccess(flow, &pairCalls, "click-token")
	client.do(http.MethodGet, "/", nil)
	client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	})
	client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	results := make(chan *httptest.ResponseRecorder, 2)
	go func() {
		results <- client.do(http.MethodPost, "/step4", nil)
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first POST /step4 never reached printing")
	}
	go func() {
		results <- client.do(http.MethodPost, "/step4", nil)
	}()
	time.Sleep(20 * time.Millisecond)
	close(release)
	first := <-results
	second := <-results
	for i, w := range []*httptest.ResponseRecorder{first, second} {
		if w.Code != http.StatusOK {
			t.Fatalf("POST /step4 #%d status = %d", i+1, w.Code)
		}
		assertSetupContains(t, w.Body.String(), "Step 5 of 5", "Done")
	}
	if printCalls != 1 {
		t.Fatalf("double click printed %d test pages, want 1", printCalls)
	}
	if flow.step != stepDone {
		t.Fatalf("step = %v, want stepDone", flow.step)
	}
}

func TestSetupFlowRejectsWrongMethod(t *testing.T) {
	system := &setupFakeSystem{}
	_, client := newSetupTestFlow(t, system, nil)
	cases := []struct {
		method string
		path   string
		want   int
	}{
		{method: http.MethodPost, path: "/", want: http.StatusMethodNotAllowed},
		{method: http.MethodGet, path: "/step1", want: http.StatusMethodNotAllowed},
		{method: http.MethodGet, path: "/step2", want: http.StatusMethodNotAllowed},
		{method: http.MethodGet, path: "/step3", want: http.StatusMethodNotAllowed},
		{method: http.MethodGet, path: "/step4", want: http.StatusMethodNotAllowed},
		{method: http.MethodGet, path: "/rescan", want: http.StatusMethodNotAllowed},
		{method: http.MethodGet, path: "/repair", want: http.StatusMethodNotAllowed},
		{method: http.MethodGet, path: "/uninstall", want: http.StatusMethodNotAllowed},
		{method: http.MethodGet, path: "/uninstall/confirm", want: http.StatusMethodNotAllowed},
		{method: http.MethodGet, path: "/cancel", want: http.StatusMethodNotAllowed},
		{method: http.MethodGet, path: "/close", want: http.StatusMethodNotAllowed},
		{method: http.MethodGet, path: "/missing", want: http.StatusNotFound},
		{method: http.MethodPost, path: "/missing", want: http.StatusNotFound},
	}
	for _, tc := range cases {
		w := client.do(tc.method, tc.path, nil)
		if w.Code != tc.want {
			t.Errorf("%s %s status = %d, want %d", tc.method, tc.path, w.Code, tc.want)
		}
	}
	if system.existingCalls != 0 || len(system.configs()) != 0 || system.installCalls != 0 {
		t.Fatalf("wrong-method requests changed state: existing=%d config=%d install=%d", system.existingCalls, len(system.configs()), system.installCalls)
	}
}

func TestSetupIdleTimerExpiresAndClickResets(t *testing.T) {
	if setupIdleTimeout != 15*time.Minute {
		t.Fatalf("setupIdleTimeout = %v, want 15 minutes", setupIdleTimeout)
	}
	now := time.Date(2027, 1, 3, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	idle := newSetupIdle(clock, setupIdleTimeout)
	if idle.expired() {
		t.Fatal("fresh idle timer is expired")
	}
	now = now.Add(14*time.Minute + 59*time.Second)
	if idle.expired() {
		t.Fatal("idle timer expired before 15 minutes")
	}
	now = now.Add(1 * time.Second)
	if !idle.expired() {
		t.Fatal("idle timer did not expire at 15 minutes")
	}
	idle.touch()
	if idle.expired() {
		t.Fatal("click did not reset the idle timer")
	}
	now = now.Add(14 * time.Minute)
	if idle.expired() {
		t.Fatal("idle timer expired before 15 minutes after the click")
	}
	now = now.Add(1 * time.Minute)
	if !idle.expired() {
		t.Fatal("idle timer did not expire 15 minutes after the click")
	}
	idle.touch()
	if idle.expired() {
		t.Fatal("second click did not reset the idle timer")
	}
}

func TestSetupServerEndsByIdleTimerAndClickResets(t *testing.T) {
	now := time.Date(2027, 1, 3, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	current := now
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return current
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		current = current.Add(d)
		clockMu.Unlock()
	}
	system := &setupFakeSystem{}
	flow, client := newSetupTestFlow(t, system, clock)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ticks := make(chan time.Time)
	done := make(chan error, 1)
	go func() {
		done <- serveSetup(context.Background(), listener, flow, setupServeOptions{
			tick: func(time.Duration) <-chan time.Time {
				return ticks
			},
			tickInterval: time.Millisecond,
		})
	}()
	tick := func() {
		ticks <- time.Now()
	}
	expectRunning := func(what string) {
		t.Helper()
		select {
		case err := <-done:
			t.Fatalf("setup stopped %s: %v", what, err)
		case <-time.After(50 * time.Millisecond):
		}
	}

	advance(14 * time.Minute)
	tick()
	expectRunning("after 14 idle minutes")
	w := client.do(http.MethodGet, "/", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET / after 14 minutes status = %d", w.Code)
	}
	advance(14 * time.Minute)
	tick()
	expectRunning("after a click reset the idle timer")
	advance(1 * time.Minute)
	tick()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveSetup() = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("setup did not stop after 15 idle minutes")
	}
	resp, getErr := http.Get("http://" + listener.Addr().String() + "/")
	if getErr == nil {
		resp.Body.Close()
		t.Fatal("listener still accepted a request after idle shutdown")
	}
	if !strings.Contains(system.logsText(), "closed after inactivity") {
		t.Errorf("logs do not mention the idle shutdown: %s", system.logsText())
	}
}

func TestSetupRunPageHandsOverSecretFileAndOpensBrowser(t *testing.T) {
	const code = "23456-789AB"
	const token = "handover-secret-token"
	system := &setupFakeSystem{printers: []string{"Harbour Front"}}
	handoverRoot := t.TempDir()
	lockName := uniqueSetupLockName(t)
	oldPair := setupPairForPage
	t.Cleanup(func() { setupPairForPage = oldPair })
	setupPairForPage = func(ctx context.Context, configPath, service, code, queue, name string, color bool) (setupPairResult, error) {
		return setupPairResult{
			config: Config{CAFile: "trusted-ca-from-config"},
			response: pairExchangeResponse{
				PrintPCID:   "harbour-front-pc",
				PrinterID:   "harbour-front",
				PrinterName: name,
				Token:       token,
			},
			codeSent: true,
		}, nil
	}
	var (
		browserErr           error
		browserPath          string
		fileContent          string
		arrivalStatus        int
		arrivalBody          string
		cookieChecks         []string
		stepStatuses         []int
		bodies               []string
		fileGoneAfterArrival bool
	)
	openBrowser := func(path string) error {
		browserPath = path
		data, err := os.ReadFile(path)
		if err != nil {
			browserErr = err
			return err
		}
		fileContent = string(data)
		if !strings.HasPrefix(fileContent, "[InternetShortcut]\r\nURL=") {
			browserErr = errors.New("handover file is not an Internet shortcut")
			return browserErr
		}
		lines := strings.Split(fileContent, "\r\n")
		if len(lines) < 3 || !strings.HasPrefix(lines[1], "URL=") {
			browserErr = errors.New("handover file has no URL line")
			return browserErr
		}
		openingURL := strings.TrimPrefix(lines[1], "URL=")
		parsed, err := url.Parse(openingURL)
		if err != nil {
			browserErr = err
			return err
		}
		secret := parsed.Query().Get("s")
		if secret == "" {
			browserErr = errors.New("opening URL has no secret")
			return browserErr
		}
		if strings.Contains(path, secret) {
			browserErr = errors.New("secret is in the handover file name")
			return browserErr
		}
		if !strings.HasPrefix(openingURL, "http://127.0.0.1:") || parsed.Path != "/" {
			browserErr = errors.New("opening URL is not the local setup page")
			return browserErr
		}
		jar, err := cookiejar.New(nil)
		if err != nil {
			browserErr = err
			return err
		}
		httpClient := &http.Client{
			Jar:     jar,
			Timeout: 5 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		resp, err := httpClient.Get(openingURL)
		if err != nil {
			browserErr = err
			return err
		}
		setCookies := resp.Cookies()
		resp.Body.Close()
		for _, c := range setCookies {
			if c.Name != setupCookieName {
				continue
			}
			if !c.HttpOnly {
				cookieChecks = append(cookieChecks, "HttpOnly missing")
			}
			if c.SameSite != http.SameSiteStrictMode {
				cookieChecks = append(cookieChecks, "SameSite not Strict")
			}
			if c.Path != "/" {
				cookieChecks = append(cookieChecks, "Path not /")
			}
			if c.Secure {
				cookieChecks = append(cookieChecks, "Secure set on loopback http")
			}
		}
		if _, statErr := os.Stat(path); os.IsNotExist(statErr) {
			fileGoneAfterArrival = true
		}
		base := parsed.Scheme + "://" + parsed.Host
		follow, err := httpClient.Get(base + "/")
		if err != nil {
			browserErr = err
			return err
		}
		body, _ := io.ReadAll(follow.Body)
		follow.Body.Close()
		arrivalStatus = follow.StatusCode
		arrivalBody = string(body)
		bodies = append(bodies, arrivalBody)
		post := func(target string, values url.Values) {
			var reader io.Reader
			if values != nil {
				reader = strings.NewReader(values.Encode())
			}
			req, reqErr := http.NewRequest(http.MethodPost, base+target, reader)
			if reqErr != nil {
				browserErr = reqErr
				return
			}
			if values != nil {
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			}
			req.Header.Set("Origin", base)
			res, doErr := httpClient.Do(req)
			if doErr != nil {
				browserErr = doErr
				return
			}
			page, _ := io.ReadAll(res.Body)
			res.Body.Close()
			stepStatuses = append(stepStatuses, res.StatusCode)
			bodies = append(bodies, string(page))
		}
		post("/step1", url.Values{
			"service": {"https://prints.harbour-house.example"},
			"code":    {code},
		})
		post("/step2", url.Values{
			"queue": {"Harbour Front"},
			"name":  {"Front office"},
		})
		post("/step4", nil)
		post("/close", nil)
		return browserErr
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := runSetupPage(ctx, setupRunOptions{
		system:       system,
		configPath:   filepath.Join(t.TempDir(), "Open Print Room", "print-pc.json"),
		lockName:     lockName,
		handoverRoot: handoverRoot,
		openBrowser:  openBrowser,
	})
	if err != nil {
		t.Fatalf("runSetupPage() = %v (browser error %v)", err, browserErr)
	}
	if browserErr != nil {
		t.Fatalf("browser hook failed: %v", browserErr)
	}
	if browserPath != filepath.Join(handoverRoot, "setup.url") {
		t.Fatalf("browser was given %q, want the setup.url handover file", browserPath)
	}
	if !strings.HasPrefix(fileContent, "[InternetShortcut]\r\nURL=http://127.0.0.1:") || !strings.Contains(fileContent, "/?s=") {
		t.Fatalf("handover file content = %q", fileContent)
	}
	if strings.Contains(browserPath, "?s=") {
		t.Fatal("browser path contains the setup secret")
	}
	if arrivalStatus != http.StatusOK {
		t.Fatalf("arrival status = %d, want 200", arrivalStatus)
	}
	assertSetupContains(t, arrivalBody, "Step 1 of 5")
	if len(cookieChecks) != 0 {
		t.Fatalf("cookie checks failed: %v", cookieChecks)
	}
	if !fileGoneAfterArrival {
		t.Fatal("handover file was not removed when the secret was redeemed")
	}
	if len(stepStatuses) != 4 {
		t.Fatalf("step responses = %v, want 4", stepStatuses)
	}
	for i, status := range stepStatuses {
		if status != http.StatusOK {
			t.Fatalf("step response %d status = %d, want 200", i+1, status)
		}
	}
	assertSetupContains(t, bodies[1], "Step 2 of 5")
	assertSetupContains(t, bodies[2], "Step 3 of 5", "Installed")
	assertSetupContains(t, bodies[3], "Step 5 of 5", "Done")
	assertSetupContains(t, bodies[4], "Setup is closed")
	secret := ""
	if parsed, err := url.Parse(strings.TrimPrefix(strings.Split(fileContent, "\r\n")[1], "URL=")); err == nil {
		secret = parsed.Query().Get("s")
	}
	if secret == "" {
		t.Fatal("could not read the secret from the handover file")
	}
	assertSetupMissing(t, strings.Join(bodies, "\n"), secret, code, token)
	assertSetupMissing(t, system.logsText(), secret, code, token)
	if _, statErr := os.Stat(browserPath); !os.IsNotExist(statErr) {
		t.Fatalf("handover file remains after setup closed: %v", statErr)
	}
	if len(system.configs()) != 1 || system.installCalls != 1 || len(system.printed()) != 1 {
		t.Fatalf("config/install/print = %d/%d/%d, want 1/1/1", len(system.configs()), system.installCalls, len(system.printed()))
	}
}

func TestSetupRunPageEndsByIdleTimeoutAndRemovesHandover(t *testing.T) {
	now := time.Date(2027, 1, 3, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	current := now
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return current
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		current = current.Add(d)
		clockMu.Unlock()
	}
	system := &setupFakeSystem{}
	handoverRoot := t.TempDir()
	ticks := make(chan time.Time)
	var handoverPath string
	opened := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- runSetupPage(ctx, setupRunOptions{
			system:       system,
			configPath:   filepath.Join(t.TempDir(), "Open Print Room", "print-pc.json"),
			lockName:     uniqueSetupLockName(t),
			handoverRoot: handoverRoot,
			now:          clock,
			tick: func(time.Duration) <-chan time.Time {
				return ticks
			},
			tickInterval: time.Millisecond,
			openBrowser: func(path string) error {
				handoverPath = path
				close(opened)
				return nil
			},
		})
	}()
	select {
	case <-opened:
	case <-time.After(2 * time.Second):
		t.Fatal("browser was not opened")
	}
	advance(14 * time.Minute)
	ticks <- time.Now()
	select {
	case err := <-errCh:
		t.Fatalf("setup ended after 14 minutes: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	advance(1 * time.Minute)
	ticks <- time.Now()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("runSetupPage() = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runSetupPage did not return after 15 idle minutes")
	}
	if handoverPath == "" {
		t.Fatal("browser hook did not receive the handover file")
	}
	if _, statErr := os.Stat(handoverPath); !os.IsNotExist(statErr) {
		t.Fatalf("handover file remains after idle shutdown: %v", statErr)
	}
	if !strings.Contains(system.logsText(), "closed after inactivity") {
		t.Errorf("logs do not mention the idle shutdown: %s", system.logsText())
	}
	if len(system.configs()) != 0 || system.installCalls != 0 {
		t.Fatalf("idle setup installed something: config=%d install=%d", len(system.configs()), system.installCalls)
	}
}

func TestSetupRunPageClosesHandoverWhenBrowserFails(t *testing.T) {
	system := &setupFakeSystem{}
	handoverRoot := t.TempDir()
	var handoverPath string
	err := runSetupPage(context.Background(), setupRunOptions{
		system:       system,
		configPath:   filepath.Join(t.TempDir(), "Open Print Room", "print-pc.json"),
		lockName:     uniqueSetupLockName(t),
		handoverRoot: handoverRoot,
		openBrowser: func(path string) error {
			handoverPath = path
			return errors.New("browser missing")
		},
	})
	if err == nil || !strings.Contains(err.Error(), "cannot open the browser") {
		t.Fatalf("runSetupPage() = %v, want a browser error", err)
	}
	if handoverPath == "" {
		t.Fatal("browser hook did not receive the handover file")
	}
	if _, statErr := os.Stat(handoverPath); !os.IsNotExist(statErr) {
		t.Fatalf("handover file remains after browser failure: %v", statErr)
	}
}

func TestWriteSetupHandoverWritesPrivateShortcutAndRemoves(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Open Print Room")
	path, err := writeSetupHandover("http://127.0.0.1:45678/?s=abc123", root)
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(root, "setup.url") {
		t.Fatalf("handover path = %q, want setup.url in the handover folder", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "[InternetShortcut]\r\nURL=http://127.0.0.1:45678/?s=abc123\r\n"
	if string(data) != want {
		t.Fatalf("handover content = %q, want %q", data, want)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("handover file mode = %o, want 600", info.Mode().Perm())
		}
		dirInfo, err := os.Stat(root)
		if err != nil {
			t.Fatal(err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Errorf("handover folder mode = %o, want 700", dirInfo.Mode().Perm())
		}
	}
	removeSetupHandover(path)
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("handover file was not removed: %v", statErr)
	}
}

func stubSetupPairFolder(t *testing.T) {
	t.Helper()
	stubPairFolderHooks(t, nil,
		func(dir string) error {
			return os.MkdirAll(dir, 0o700)
		},
		func(string) error {
			return nil
		},
		nil,
	)
}

func TestPairForSetupChecksConfigFolderBeforeSendingCode(t *testing.T) {
	var mu sync.Mutex
	requests := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(pairExchangeResponse{PrintPCID: "harbour-front-pc", PrinterID: "harbour-front", PrinterName: "Front office", Token: "pair-setup-token"})
	}))
	defer server.Close()
	trustPairTestServer(t, server)
	configPath := filepath.Join(t.TempDir(), "Open Print Room", "print-pc.json")
	stubPairFolderHooks(t, nil, nil, func(string) error {
		return errors.New("the config folder is owned by an account other than SYSTEM or Administrators")
	}, nil)
	result, err := pairForSetup(context.Background(), configPath, server.URL, "23456-789AB", "Harbour Front", "Front office", true)
	if err == nil || !strings.Contains(err.Error(), "owned by an account other than SYSTEM") {
		t.Fatalf("pairForSetup() = %v, want the folder rule message", err)
	}
	if result.codeSent {
		t.Fatal("pairForSetup reported the code was sent although the folder rule failed")
	}
	var svcErr *pairServiceError
	if errors.As(err, &svcErr) {
		t.Fatal("a folder rule failure was reported as a service refusal")
	}
	mu.Lock()
	sent := requests
	mu.Unlock()
	if sent != 0 {
		t.Fatalf("pair exchange was sent %d times before the folder rule passed", sent)
	}
}

func TestPairForSetupRefusesLockFailureBeforeSendingCode(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("pair exchange was sent although the config folder lock failed")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	trustPairTestServer(t, server)
	configPath := filepath.Join(t.TempDir(), "Open Print Room", "print-pc.json")
	stubPairFolderHooks(t, nil,
		func(string) error {
			return errors.New("lock refused for test")
		},
		func(string) error {
			return nil
		},
		nil,
	)
	result, err := pairForSetup(context.Background(), configPath, server.URL, "23456-789AB", "Harbour Front", "Front office", false)
	if err == nil || !strings.Contains(err.Error(), "lock refused for test") {
		t.Fatalf("pairForSetup() = %v, want the lock failure", err)
	}
	if result.codeSent {
		t.Fatal("pairForSetup reported the code was sent although the lock failed")
	}
}

func TestPairForSetupMapsServiceRefusalsLikePairPrintPC(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		message    string
		want       []string
		reject     []string
		wantStatus int
	}{
		{
			name:       "printer name refused",
			status:     http.StatusBadRequest,
			message:    "The printer name was refused. Use only letters, digits, space and -_.()/&, at most 60 characters.",
			want:       []string{"printer name", "letters, digits, space and -_.()/&", "-name", "pairing code was not used", "still good"},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "other 400 message included",
			status:     http.StatusBadRequest,
			message:    "A printer with this name already exists.",
			want:       []string{"pairing was refused: A printer with this name already exists.", "pairing code was not used", "still good"},
			reject:     []string{"printer name was refused"},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "not found",
			status:     http.StatusNotFound,
			message:    "private detail",
			want:       []string{"pairing code is not valid or could not be used"},
			reject:     []string{"private detail"},
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "too many requests",
			status:     http.StatusTooManyRequests,
			message:    "private detail",
			want:       []string{"pairing code is not valid or could not be used"},
			reject:     []string{"private detail"},
			wantStatus: http.StatusTooManyRequests,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]string{"code": "refused", "message": tc.message},
				})
			}))
			defer server.Close()
			trustPairTestServer(t, server)
			configPath := filepath.Join(t.TempDir(), "Open Print Room", "print-pc.json")
			stubSetupPairFolder(t)
			result, err := pairForSetup(context.Background(), configPath, server.URL, "23456-789AB", "Harbour Front", "Front office", false)
			if err == nil {
				t.Fatal("pairForSetup() returned nil for a refused exchange")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %q, want it to mention %q", err.Error(), want)
				}
			}
			for _, bad := range tc.reject {
				if strings.Contains(err.Error(), bad) {
					t.Errorf("error = %q, should not mention %q", err.Error(), bad)
				}
			}
			if !result.codeSent {
				t.Fatal("pairForSetup did not report that the code was sent")
			}
			var svcErr *pairServiceError
			if !errors.As(err, &svcErr) {
				t.Fatalf("error %v is not a pairServiceError", err)
			}
			if svcErr.status != tc.wantStatus {
				t.Errorf("pairServiceError status = %d, want %d", svcErr.status, tc.wantStatus)
			}
		})
	}
}

func TestPairForSetupUsesTrustedConfigCAAndIgnoresPlantedConfig(t *testing.T) {
	const token = "trusted-pair-token"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(pairExchangeResponse{PrintPCID: "harbour-front-pc", PrinterID: "harbour-front", PrinterName: "Front office", Token: token})
	}))
	defer server.Close()
	root, dir := pairTestConfigFolder(t)
	configPath := filepath.Join(dir, "print-pc.json")
	caPath := filepath.Join(root, "ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	trusted, err := json.Marshal(Config{CAFile: caPath, TimeoutMinutes: 8, PollSeconds: 12})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, trusted, 0600); err != nil {
		t.Fatal(err)
	}
	stubSetupPairFolder(t)
	oldCheckFile := checkConfigFile
	t.Cleanup(func() { checkConfigFile = oldCheckFile })
	checkConfigFile = func(path, dir string) error {
		return nil
	}
	result, err := pairForSetup(context.Background(), configPath, server.URL, "23456-789AB", "Harbour Front", "Front office", true)
	if err != nil {
		t.Fatalf("pairForSetup() with a trusted CA config = %v", err)
	}
	if result.config.CAFile != caPath {
		t.Errorf("trusted config CAFile = %q, want %q", result.config.CAFile, caPath)
	}
	if result.config.TimeoutMinutes != 8 || result.config.PollSeconds != 12 {
		t.Errorf("trusted config timing = %d/%d, want 8/12", result.config.TimeoutMinutes, result.config.PollSeconds)
	}
	if !result.codeSent || result.response.Token != token || result.response.PrinterID != "harbour-front" {
		t.Errorf("pairForSetup() result = %+v", result)
	}
	applied := applyPairResult(result.config, server.URL, "Harbour Front", result.response, dir)
	if applied.ServiceURL != server.URL || applied.Queue != "Harbour Front" || applied.Token != token || applied.PrintPCID != "harbour-front-pc" {
		t.Errorf("applied config = %+v", applied)
	}
	if applied.TimeoutMinutes != 8 || applied.PollSeconds != 12 {
		t.Errorf("applied config dropped trusted timing: %d/%d", applied.TimeoutMinutes, applied.PollSeconds)
	}
	if applied.TempDir != filepath.Join(dir, "tmp") {
		t.Errorf("applied TempDir = %q, want %q", applied.TempDir, filepath.Join(dir, "tmp"))
	}
	if err := writeConfigFile(configPath, applied); err != nil {
		t.Fatalf("writeConfigFile() = %v", err)
	}
	saved, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("LoadConfig(saved) = %v", err)
	}
	if saved.Token != token || saved.CAFile != caPath || saved.Queue != "Harbour Front" {
		t.Errorf("saved config = %+v", saved)
	}
}

func TestSetupFlowUsesPairRulesAndIgnoresUnwrittenConfig(t *testing.T) {
	const token = "flow-pair-token"
	var mu sync.Mutex
	requests := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		var req pairExchangeRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("pair request is not JSON: %v", err)
		}
		_ = json.NewEncoder(w).Encode(pairExchangeResponse{
			PrintPCID:   "harbour-front-pc",
			PrinterID:   "harbour-front",
			PrinterName: req.PrinterName,
			Token:       token,
		})
	}))
	defer server.Close()
	trustPairTestServer(t, server)
	stubSetupPairFolder(t)
	_, dir := pairTestConfigFolder(t)
	configPath := filepath.Join(dir, "print-pc.json")
	writeUntrustedConfig(t, configPath)
	oldCheckFile := checkConfigFile
	t.Cleanup(func() { checkConfigFile = oldCheckFile })
	checkConfigFile = func(path, dir string) error {
		return errors.New("config file is owned by an account other than SYSTEM or Administrators")
	}
	system := &setupFakeSystem{printers: []string{"Harbour Front"}}
	flow, client := newSetupTestFlow(t, system, nil)
	flow.configPath = configPath
	client.do(http.MethodGet, "/", nil)
	client.do(http.MethodPost, "/step1", url.Values{
		"service": {server.URL},
		"code":    {"23456-789AB"},
	})
	w := client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
		"color": {"yes"},
	})
	body := w.Body.String()
	assertSetupContains(t, body, "Step 3 of 5", "Installed")
	assertSetupMissing(t, body, "23456-789AB", token)
	mu.Lock()
	sent := requests
	mu.Unlock()
	if sent != 1 {
		t.Fatalf("pair requests = %d, want 1", sent)
	}
	configs := system.configs()
	if len(configs) != 1 {
		t.Fatalf("config writes = %d, want 1", len(configs))
	}
	cfg := configs[0]
	if cfg.CAFile != "" {
		t.Errorf("config kept the planted CAFile %q", cfg.CAFile)
	}
	if cfg.ServiceURL != server.URL || cfg.Queue != "Harbour Front" || cfg.Token != token || cfg.PrintPCID != "harbour-front-pc" || cfg.PrinterID != "harbour-front" {
		t.Errorf("config = %+v", cfg)
	}
	if cfg.TimeoutMinutes != 30 || cfg.PollSeconds != 25 {
		t.Errorf("config timing = %d/%d, want defaults 30/25", cfg.TimeoutMinutes, cfg.PollSeconds)
	}
	after, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var planted Config
	if err := json.Unmarshal(after, &planted); err != nil {
		t.Fatal(err)
	}
	if planted.CAFile == "" {
		t.Fatal("the planted config disappeared before step 3 wrote a new one")
	}
}

func TestSetupFlowFolderRuleFailureKeepsCodeAndStaysOnStep2(t *testing.T) {
	const code = "23456-789AB"
	stubPairFolderHooks(t, nil, nil, func(string) error {
		return errors.New("the config folder is owned by an account other than SYSTEM or Administrators")
	}, nil)
	system := &setupFakeSystem{printers: []string{"Harbour Front"}}
	flow, client := newSetupTestFlow(t, system, nil)
	client.do(http.MethodGet, "/", nil)
	client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {code},
	})
	w := client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	body := w.Body.String()
	assertSetupContains(t, body, "Step 2 of 5", "owned by an account other than SYSTEM or Administrators", "pairing code was not used and is still good")
	assertSetupMissing(t, body, code)
	if flow.step != stepPrinter || flow.pairCode != code {
		t.Fatalf("step/pairCode = %v/%q, want stepPrinter with the code kept", flow.step, flow.pairCode)
	}
	if len(system.configs()) != 0 || system.installCalls != 0 {
		t.Fatalf("folder refusal wrote config or installed: %d/%d", len(system.configs()), system.installCalls)
	}
}

func TestIsSetupExecutableAndModeSelection(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{path: `C:\Users\Harbour\Downloads\OpenPrintRoom-Setup.exe`, want: true},
		{path: `C:\Users\Harbour\Downloads\OpenPrintRoom-Setup (1).exe`, want: true},
		{path: `C:\Users\Harbour\Downloads\OpenPrintRoom-Setup (12).exe`, want: true},
		{path: `/tmp/openprintroom-setup.exe`, want: true},
		{path: `/tmp/OPENPRINTROOM-SETUP (3).EXE`, want: true},
		{path: `/tmp/OpenPrintRoom-Setup (1) (2).exe`, want: true},
		{path: `C:\Program Files\Open Print Room\print-pc.exe`, want: false},
		{path: `print-pc`, want: false},
		{path: `OpenPrintRoom-Setup.exe.bak`, want: false},
		{path: `OpenPrintRoom-Setup (x).exe`, want: false},
		{path: `OpenPrintRoom-Setup (1)`, want: false},
		{path: `OpenPrintRoom-Setup-extra.exe`, want: false},
		{path: `C:\Users\Harbour\Downloads\OpenPrintRoom-Setup.exe (1)`, want: false},
		{path: `OpenPrintRoom-Setup ().exe`, want: false},
		{path: `OpenPrintRoom-Setup.exe`, want: true},
	}
	for _, tc := range cases {
		if got := isSetupExecutable(tc.path); got != tc.want {
			t.Errorf("isSetupExecutable(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
	modeCases := []struct {
		name         string
		explicit     bool
		install      bool
		uninstall    bool
		uninstallAll bool
		pair         bool
		exe          string
		want         bool
	}{
		{name: "explicit flag", explicit: true, exe: `C:\Program Files\Open Print Room\print-pc.exe`, want: true},
		{name: "renamed download", exe: `C:\Users\Harbour\Downloads\OpenPrintRoom-Setup.exe`, want: true},
		{name: "renamed download with suffix", exe: `C:\Users\Harbour\Downloads\OpenPrintRoom-Setup (2).exe`, want: true},
		{name: "normal exe", exe: `C:\Program Files\Open Print Room\print-pc.exe`, want: false},
		{name: "pair flag on setup exe", pair: true, exe: `C:\Users\Harbour\Downloads\OpenPrintRoom-Setup.exe`, want: false},
		{name: "install flag on setup exe", install: true, exe: `C:\Users\Harbour\Downloads\OpenPrintRoom-Setup.exe`, want: false},
		{name: "uninstall flag on setup exe", uninstall: true, exe: `C:\Users\Harbour\Downloads\OpenPrintRoom-Setup.exe`, want: false},
		{name: "uninstall-all flag on setup exe", uninstallAll: true, exe: `C:\Users\Harbour\Downloads\OpenPrintRoom-Setup.exe`, want: false},
	}
	for _, tc := range modeCases {
		if got := setupModeSelected(tc.explicit, tc.install, tc.uninstall, tc.uninstallAll, tc.pair, tc.exe); got != tc.want {
			t.Errorf("%s: setupModeSelected() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestTestPagePDF(t *testing.T) {
	pdf := testPagePDF()
	text := string(pdf)
	if !strings.HasPrefix(text, "%PDF-1.4\n") {
		t.Errorf("test page does not start with a PDF header")
	}
	if !strings.Contains(text, "Open Print Room test page") {
		t.Errorf("test page does not contain its label")
	}
	if !strings.HasSuffix(text, "%%EOF\n") {
		t.Errorf("test page does not end with EOF")
	}
	if !strings.Contains(text, "startxref") || !strings.Contains(text, "xref\n0 ") {
		t.Errorf("test page has no cross-reference table")
	}
}
