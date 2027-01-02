package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type fakePairCall struct {
	service string
	code    string
	queue   string
	name    string
	color   bool
}

type fakePrintCall struct {
	queue string
	name  string
}

type fakeSetupSystem struct {
	mu             sync.Mutex
	existing       bool
	existingErr    error
	printers       []string
	listErr        error
	listCalls      int
	pairFn         func(service, code, queue, name string, color bool) (pairExchangeResponse, error)
	pairCalls      []fakePairCall
	prepareCalls   int
	prepareErr     error
	writeConfigs   []Config
	writeConfigErr error
	installCalls   int
	installErr     error
	printCalls     []fakePrintCall
	printErr       error
	printFn        func(queue, name string) error
	registerCalls  int
	registerErr    error
	uninstallCalls []bool
	uninstallErr   error
	logs           []string
	opened         []string
}

func (f *fakeSetupSystem) ExistingInstall(ctx context.Context, configPath string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.existing, f.existingErr
}

func (f *fakeSetupSystem) ListPrinters(ctx context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]string(nil), f.printers...), nil
}

func (f *fakeSetupSystem) Pair(ctx context.Context, service, code, queue, name string, color bool) (pairExchangeResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pairCalls = append(f.pairCalls, fakePairCall{
		service: service,
		code:    code,
		queue:   queue,
		name:    name,
		color:   color,
	})
	if f.pairFn != nil {
		return f.pairFn(service, code, queue, name, color)
	}
	return pairExchangeResponse{
		PrintPCID:   "harbour-front-pc",
		PrinterID:   "harbour-front",
		PrinterName: name,
		Token:       "setup-secret-token",
	}, nil
}

func (f *fakeSetupSystem) PrepareConfigFolder(configPath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prepareCalls++
	return f.prepareErr
}

func (f *fakeSetupSystem) WriteConfig(configPath string, cfg Config) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writeConfigs = append(f.writeConfigs, cfg)
	return f.writeConfigErr
}

func (f *fakeSetupSystem) Install(ctx context.Context, configPath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.installCalls++
	return f.installErr
}

func (f *fakeSetupSystem) PrintTestPage(queue, name string) error {
	f.mu.Lock()
	f.printCalls = append(f.printCalls, fakePrintCall{queue: queue, name: name})
	fn := f.printFn
	err := f.printErr
	f.mu.Unlock()
	if fn != nil {
		return fn(queue, name)
	}
	return err
}

func (f *fakeSetupSystem) RegisterApp(ctx context.Context, version string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.registerCalls++
	return f.registerErr
}

func (f *fakeSetupSystem) UninstallAll(ctx context.Context, confirmed bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uninstallCalls = append(f.uninstallCalls, confirmed)
	return f.uninstallErr
}

func (f *fakeSetupSystem) Log(line string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs = append(f.logs, line)
}

func (f *fakeSetupSystem) OpenBrowser(url string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opened = append(f.opened, url)
	return nil
}

func (f *fakeSetupSystem) logText() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.logs, "\n")
}

type setupPageClient struct {
	t      *testing.T
	h      http.Handler
	mu     sync.Mutex
	bodies []string
	token  string
	origin string
	host   string
}

func (c *setupPageClient) do(method, path string, form url.Values) *httptest.ResponseRecorder {
	c.t.Helper()
	return c.doWith(method, path, form, c.token, c.origin, c.host)
}

func (c *setupPageClient) doWith(method, path string, form url.Values, token, origin, host string) *httptest.ResponseRecorder {
	c.t.Helper()
	values := url.Values{}
	for key, list := range form {
		values[key] = append([]string(nil), list...)
	}
	if method == http.MethodPost && token != "" {
		values.Set("csrf", token)
	}
	var body io.Reader
	if len(values) > 0 {
		body = strings.NewReader(values.Encode())
	}
	req := httptest.NewRequest(method, path, body)
	if len(values) > 0 {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Host = host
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

func newSetupTestClient(t *testing.T, system *fakeSetupSystem) (*setupFlow, *setupPageClient) {
	t.Helper()
	configPath := filepath.Join(t.TempDir(), "Open Print Room", "print-pc.json")
	flow, err := newSetupFlow(system, configPath)
	if err != nil {
		t.Fatal(err)
	}
	flow.origin = "http://127.0.0.1:54321"
	return flow, &setupPageClient{
		t:      t,
		h:      flow.handler(),
		token:  flow.csrfToken,
		origin: flow.origin,
		host:   "127.0.0.1:54321",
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
		if strings.Contains(text, secret) {
			t.Errorf("text leaks %q", secret)
		}
	}
}

func TestSetupFlowPairsInstallsAndPrintsTestPage(t *testing.T) {
	const code = "23456-789AB"
	const token = "setup-secret-token"
	system := &fakeSetupSystem{printers: []string{"Harbour Front", "Harbour Copy"}}
	flow, client := newSetupTestClient(t, system)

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

	w = client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
		"color": {"yes"},
	})
	body = w.Body.String()
	assertSetupContains(t, body, "Step 3 of 5", "Installed", "Front office")
	assertSetupMissing(t, body, code, token)

	if len(system.pairCalls) != 1 {
		t.Fatalf("pair calls = %d, want 1", len(system.pairCalls))
	}
	pairCall := system.pairCalls[0]
	if pairCall.service != "https://prints.harbour-house.example" {
		t.Errorf("pair service = %q", pairCall.service)
	}
	if pairCall.code != code {
		t.Errorf("pair code = %q, want the entered code", pairCall.code)
	}
	if pairCall.queue != "Harbour Front" || pairCall.name != "Front office" || !pairCall.color {
		t.Errorf("pair call = %+v", pairCall)
	}
	if len(system.writeConfigs) != 1 {
		t.Fatalf("config writes = %d, want 1", len(system.writeConfigs))
	}
	cfg := system.writeConfigs[0]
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
		t.Errorf("config timing = %d/%d", cfg.TimeoutMinutes, cfg.PollSeconds)
	}
	if !strings.HasSuffix(filepath.ToSlash(cfg.TempDir), "/Open Print Room/tmp") {
		t.Errorf("config TempDir = %q", cfg.TempDir)
	}
	if system.installCalls != 1 || system.registerCalls != 1 {
		t.Errorf("install/register calls = %d/%d", system.installCalls, system.registerCalls)
	}
	if flow.pairCode != "" {
		t.Error("pairing code was kept after the pairing step")
	}
	if flow.paired.Token != "" {
		t.Error("token was kept after install succeeded")
	}

	w = client.do(http.MethodPost, "/step4", nil)
	body = w.Body.String()
	assertSetupContains(t, body, "Step 5 of 5", "Front office", "https://prints.harbour-house.example", "Close")
	assertSetupMissing(t, body, code, token)
	if len(system.printCalls) != 1 {
		t.Fatalf("test page calls = %d, want 1", len(system.printCalls))
	}
	if system.printCalls[0].queue != "Harbour Front" || system.printCalls[0].name != "Front office" {
		t.Errorf("test page call = %+v", system.printCalls[0])
	}

	w = client.do(http.MethodPost, "/close", nil)
	if w.Code != http.StatusOK || !flow.closed {
		t.Fatalf("close status = %d, closed = %v", w.Code, flow.closed)
	}
	assertSetupContains(t, w.Body.String(), "Setup is closed")

	logs := system.logText()
	if logs == "" {
		t.Fatal("setup wrote no log lines")
	}
	assertSetupMissing(t, logs, code, token)
	assertSetupMissing(t, strings.Join(client.bodies, "\n"), code, token)
}

func TestSetupFlowWrongCodeAllowsRetry(t *testing.T) {
	const badCode = "BAD-CODE-1"
	const goodCode = "23456-789AB"
	const token = "retry-secret-token"
	attempt := 0
	system := &fakeSetupSystem{printers: []string{"Harbour Front"}}
	system.pairFn = func(service, code, queue, name string, color bool) (pairExchangeResponse, error) {
		attempt++
		if code == badCode {
			return pairExchangeResponse{}, errors.New("pairing code is not valid or could not be used")
		}
		if code != goodCode {
			return pairExchangeResponse{}, errors.New("unexpected pairing code")
		}
		return pairExchangeResponse{
			PrintPCID:   "harbour-front-pc",
			PrinterID:   "harbour-front",
			PrinterName: name,
			Token:       token,
		}, nil
	}
	flow, client := newSetupTestClient(t, system)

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
	assertSetupContains(t, body, "Step 1 of 5", "The pairing code is not valid or has expired", `value="https://prints.harbour-house.example"`)
	assertSetupMissing(t, body, badCode, token)
	if flow.step != stepPair {
		t.Errorf("step after wrong code = %v, want stepPair", flow.step)
	}
	if len(system.writeConfigs) != 0 || system.installCalls != 0 {
		t.Errorf("wrong code wrote config or installed: %d/%d", len(system.writeConfigs), system.installCalls)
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
	if attempt != 2 {
		t.Errorf("pair attempts = %d, want 2", attempt)
	}
	if len(system.writeConfigs) != 1 || system.installCalls != 1 {
		t.Errorf("config writes/install calls = %d/%d", len(system.writeConfigs), system.installCalls)
	}
}

func TestSetupFlowEscapesPrinterAndName(t *testing.T) {
	const hostilePrinter = `<script>alert("printer")</script>`
	const hostileName = `<b>Front</b> & "desk"`
	system := &fakeSetupSystem{printers: []string{hostilePrinter}}
	flow, client := newSetupTestClient(t, system)
	flow.serviceURL = "https://prints.harbour-house.example"

	w := client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	})
	body := w.Body.String()
	if strings.Contains(body, "<script>") {
		t.Fatalf("step 2 page did not escape the printer:\n%s", body)
	}
	assertSetupContains(t, body, "Step 2 of 5", "&lt;script&gt;", "&lt;/script&gt;")

	w = client.do(http.MethodPost, "/step2", url.Values{
		"queue": {hostilePrinter},
		"name":  {hostileName},
	})
	body = w.Body.String()
	if strings.Contains(body, "<b>Front</b>") {
		t.Fatalf("step 3 page did not escape the name:\n%s", body)
	}
	assertSetupContains(t, body, "Step 3 of 5", "&lt;b&gt;Front&lt;/b&gt;", "&amp;", "&#34;")

	w = client.do(http.MethodPost, "/step4", nil)
	body = w.Body.String()
	if strings.Contains(body, "<b>Front</b>") {
		t.Fatalf("done page did not escape the name:\n%s", body)
	}
	assertSetupContains(t, body, "&lt;b&gt;Front&lt;/b&gt;")
}

func TestSetupFlowExistingInstallOffersRepairAndUninstall(t *testing.T) {
	system := &fakeSetupSystem{existing: true}
	_, client := newSetupTestClient(t, system)

	w := client.do(http.MethodGet, "/", nil)
	body := w.Body.String()
	assertSetupContains(t, body, "already installed", "Repair", "Uninstall")

	w = client.do(http.MethodPost, "/repair", nil)
	body = w.Body.String()
	assertSetupContains(t, body, "Repair finished", "Installed and running.")
	if system.installCalls != 1 || system.registerCalls != 1 {
		t.Errorf("repair install/register calls = %d/%d", system.installCalls, system.registerCalls)
	}
	if len(system.writeConfigs) != 0 || len(system.pairCalls) != 0 {
		t.Errorf("repair paired or wrote config: %d/%d", len(system.pairCalls), len(system.writeConfigs))
	}

	w = client.do(http.MethodPost, "/uninstall", nil)
	assertSetupContains(t, w.Body.String(), "Remove Open Print Room?", "Remove Open Print Room")
	if len(system.uninstallCalls) != 0 {
		t.Fatalf("uninstall ran before confirmation: %v", system.uninstallCalls)
	}

	w = client.do(http.MethodPost, "/cancel", nil)
	assertSetupContains(t, w.Body.String(), "already installed")
	if len(system.uninstallCalls) != 0 {
		t.Fatalf("uninstall ran after cancel: %v", system.uninstallCalls)
	}

	w = client.do(http.MethodPost, "/uninstall", nil)
	assertSetupContains(t, w.Body.String(), "Remove Open Print Room?")
	w = client.do(http.MethodPost, "/uninstall/confirm", nil)
	assertSetupContains(t, w.Body.String(), "was removed")
	if len(system.uninstallCalls) != 1 || !system.uninstallCalls[0] {
		t.Errorf("uninstall calls = %v, want [true]", system.uninstallCalls)
	}
}

func TestSetupFlowSecondRunDetectsInstallAndDoesNotDuplicate(t *testing.T) {
	system := &fakeSetupSystem{printers: []string{"Harbour Front"}}
	flow, client := newSetupTestClient(t, system)
	client.do(http.MethodGet, "/", nil)
	client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	})
	client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	if system.installCalls != 1 {
		t.Fatalf("first run install calls = %d", system.installCalls)
	}

	system.existing = true
	secondFlow, err := newSetupFlow(system, flow.configPath)
	if err != nil {
		t.Fatal(err)
	}
	secondFlow.origin = flow.origin
	secondClient := &setupPageClient{
		t:      t,
		h:      secondFlow.handler(),
		token:  secondFlow.csrfToken,
		origin: secondFlow.origin,
		host:   "127.0.0.1:54321",
	}
	w := secondClient.do(http.MethodGet, "/", nil)
	assertSetupContains(t, w.Body.String(), "already installed", "Repair", "Uninstall")
	if len(system.pairCalls) != 1 || system.installCalls != 1 || len(system.writeConfigs) != 1 {
		t.Errorf("second run duplicated work: pair=%d install=%d config=%d", len(system.pairCalls), system.installCalls, len(system.writeConfigs))
	}
}

func TestSetupFlowValidatesInputs(t *testing.T) {
	system := &fakeSetupSystem{printers: []string{"Harbour Front"}}
	_, client := newSetupTestClient(t, system)
	client.do(http.MethodGet, "/", nil)

	w := client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"   "},
	})
	assertSetupContains(t, w.Body.String(), "Step 1 of 5", "Enter the pairing code")
	if system.listCalls != 0 {
		t.Errorf("printers listed before a code was entered: %d", system.listCalls)
	}

	w = client.do(http.MethodPost, "/step1", url.Values{
		"service": {"http://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	})
	assertSetupContains(t, w.Body.String(), "Step 1 of 5", "Enter the service address")
	if len(system.pairCalls) != 0 {
		t.Errorf("pair ran with an http service address")
	}

	w = client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	})
	assertSetupContains(t, w.Body.String(), "Step 2 of 5")

	w = client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Not Installed"},
		"name":  {"Front office"},
	})
	assertSetupContains(t, w.Body.String(), "Choose a printer from the list")
	if len(system.pairCalls) != 0 {
		t.Errorf("pair ran with a queue that is not installed")
	}

	w = client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"   "},
	})
	assertSetupContains(t, w.Body.String(), "Give the printer a name")
	if len(system.pairCalls) != 0 {
		t.Errorf("pair ran with an empty printer name")
	}

	system.pairFn = func(service, code, queue, name string, color bool) (pairExchangeResponse, error) {
		return pairExchangeResponse{}, errors.New("pair request failed")
	}
	w = client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	assertSetupContains(t, w.Body.String(), "Step 1 of 5", "The service could not be reached")
}

func TestSetupFlowNoPrintersAllowsRescan(t *testing.T) {
	system := &fakeSetupSystem{}
	_, client := newSetupTestClient(t, system)
	client.do(http.MethodGet, "/", nil)
	w := client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	})
	assertSetupContains(t, w.Body.String(), "No printers are installed", "Check again")

	system.printers = []string{"Harbour Copy"}
	w = client.do(http.MethodPost, "/rescan", nil)
	assertSetupContains(t, w.Body.String(), "Harbour Copy")
	if system.listCalls != 2 {
		t.Errorf("printer list calls = %d, want 2", system.listCalls)
	}
}

func TestSetupFlowRefusesPairingWhenConfigFolderNotReady(t *testing.T) {
	system := &fakeSetupSystem{printers: []string{"Harbour Front"}}
	system.prepareErr = errors.New("data folder is not writable")
	flow, client := newSetupTestClient(t, system)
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
	assertSetupContains(t, body, "Step 2 of 5", "config file could not be written")
	assertSetupMissing(t, body, "23456-789AB")
	if len(system.pairCalls) != 0 {
		t.Fatalf("pair ran although the config folder is not ready: %d calls", len(system.pairCalls))
	}
	if len(system.writeConfigs) != 0 {
		t.Fatalf("config written although the config folder is not ready")
	}
	if flow.pairCode == "" {
		t.Fatal("pairing code was dropped before the pairing exchange")
	}

	system.prepareErr = nil
	w = client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	assertSetupContains(t, w.Body.String(), "Step 3 of 5", "Installed")
	if len(system.pairCalls) != 1 || system.prepareCalls != 2 {
		t.Errorf("pair/prepare calls = %d/%d, want 1/2", len(system.pairCalls), system.prepareCalls)
	}
}

func TestSetupFlowInstallFailureCanRetry(t *testing.T) {
	system := &fakeSetupSystem{printers: []string{"Harbour Front"}}
	system.installErr = errors.New("sc create failed")
	flow, client := newSetupTestClient(t, system)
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
	assertSetupContains(t, body, "Step 3 of 5", "Try again", "could not be installed")
	assertSetupMissing(t, body, "23456-789AB", "setup-secret-token")
	if flow.installOK {
		t.Fatal("install marked successful after an error")
	}

	system.installErr = nil
	w = client.do(http.MethodPost, "/step3", nil)
	assertSetupContains(t, w.Body.String(), "Step 3 of 5", "Installed")
	if system.installCalls != 2 || len(system.pairCalls) != 1 || len(system.writeConfigs) != 2 {
		t.Errorf("retry calls install/pair/config = %d/%d/%d", system.installCalls, len(system.pairCalls), len(system.writeConfigs))
	}
}

func TestSetupFlowTestPageFailureAllowsRetry(t *testing.T) {
	system := &fakeSetupSystem{printers: []string{"Harbour Front"}}
	system.printErr = errors.New("spool failed")
	_, client := newSetupTestClient(t, system)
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
	assertSetupContains(t, w.Body.String(), "Step 4 of 5", "Try the test page again", "could not be printed")
	if len(system.printCalls) != 1 {
		t.Fatalf("test page calls = %d, want 1", len(system.printCalls))
	}

	system.printErr = nil
	w = client.do(http.MethodPost, "/step4", nil)
	assertSetupContains(t, w.Body.String(), "Step 5 of 5", "Done")
	if len(system.printCalls) != 2 {
		t.Errorf("test page calls = %d, want 2", len(system.printCalls))
	}
}

func TestSetupFlowRefusesPostWithoutCSRFToken(t *testing.T) {
	system := &fakeSetupSystem{printers: []string{"Harbour Front"}}
	_, client := newSetupTestClient(t, system)
	client.do(http.MethodGet, "/", nil)
	w := client.doWith(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	}, "", client.origin, client.host)
	if w.Code != http.StatusForbidden {
		t.Fatalf("POST /step1 without token status = %d, want %d", w.Code, http.StatusForbidden)
	}
	if system.listCalls != 0 {
		t.Errorf("printers listed after a refused step 1: %d", system.listCalls)
	}
	client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	})
	w = client.doWith(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	}, "", client.origin, client.host)
	if w.Code != http.StatusForbidden {
		t.Fatalf("POST /step2 without token status = %d, want %d", w.Code, http.StatusForbidden)
	}
	if len(system.pairCalls) != 0 || len(system.writeConfigs) != 0 || system.installCalls != 0 {
		t.Fatalf("state changed after a refused step 2: pair=%d config=%d install=%d", len(system.pairCalls), len(system.writeConfigs), system.installCalls)
	}
	client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	w = client.doWith(http.MethodPost, "/step4", nil, "", client.origin, client.host)
	if w.Code != http.StatusForbidden {
		t.Fatalf("POST /step4 without token status = %d, want %d", w.Code, http.StatusForbidden)
	}
	if len(system.printCalls) != 0 {
		t.Fatalf("test page printed after a refused step 4: %d calls", len(system.printCalls))
	}
	w = client.do(http.MethodPost, "/step4", nil)
	assertSetupContains(t, w.Body.String(), "Step 5 of 5", "Done")
	if len(system.printCalls) != 1 {
		t.Fatalf("test page calls = %d, want 1", len(system.printCalls))
	}
}

func TestSetupFlowRefusesUninstallWithoutCSRFToken(t *testing.T) {
	system := &fakeSetupSystem{existing: true}
	flow, client := newSetupTestClient(t, system)
	client.do(http.MethodGet, "/", nil)
	w := client.doWith(http.MethodPost, "/uninstall/confirm", nil, "", client.origin, client.host)
	if w.Code != http.StatusForbidden {
		t.Fatalf("POST /uninstall/confirm without token status = %d, want %d", w.Code, http.StatusForbidden)
	}
	if len(system.uninstallCalls) != 0 {
		t.Fatalf("uninstall ran after a refused request: %v", system.uninstallCalls)
	}
	if flow.step == stepRemoved {
		t.Fatal("flow moved to removed after a refused request")
	}
	w = client.do(http.MethodPost, "/uninstall/confirm", nil)
	assertSetupContains(t, w.Body.String(), "was removed")
	if len(system.uninstallCalls) != 1 {
		t.Fatalf("uninstall calls = %d, want 1", len(system.uninstallCalls))
	}
}

func TestSetupFlowRefusesForeignOriginAndHost(t *testing.T) {
	system := &fakeSetupSystem{existing: true}
	_, client := newSetupTestClient(t, system)
	client.do(http.MethodGet, "/", nil)
	cases := []struct {
		name   string
		token  string
		origin string
		host   string
	}{
		{name: "foreign origin", token: client.token, origin: "http://evil.example", host: client.host},
		{name: "missing origin", token: client.token, origin: "", host: client.host},
		{name: "foreign host", token: client.token, origin: client.origin, host: "evil.example:54321"},
		{name: "wrong token", token: "not-the-token", origin: client.origin, host: client.host},
	}
	for _, tc := range cases {
		w := client.doWith(http.MethodPost, "/uninstall/confirm", nil, tc.token, tc.origin, tc.host)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s status = %d, want %d", tc.name, w.Code, http.StatusForbidden)
		}
	}
	w := client.doWith(http.MethodGet, "/", nil, "", "", "evil.example:54321")
	if w.Code != http.StatusForbidden {
		t.Errorf("GET / with foreign host status = %d, want %d", w.Code, http.StatusForbidden)
	}
	if len(system.uninstallCalls) != 0 {
		t.Fatalf("uninstall ran after refused requests: %v", system.uninstallCalls)
	}
	w = client.do(http.MethodPost, "/uninstall/confirm", nil)
	assertSetupContains(t, w.Body.String(), "was removed")
	if len(system.uninstallCalls) != 1 {
		t.Fatalf("uninstall calls = %d, want 1", len(system.uninstallCalls))
	}
}

func TestSetupFlowTestPagePrintsOnlyOnce(t *testing.T) {
	system := &fakeSetupSystem{printers: []string{"Harbour Front"}}
	flow, client := newSetupTestClient(t, system)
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
	assertSetupContains(t, w.Body.String(), "Step 5 of 5", "Done")
	if len(system.printCalls) != 1 {
		t.Fatalf("test page calls = %d, want 1", len(system.printCalls))
	}
	if flow.step != stepDone {
		t.Fatalf("step after test page = %v, want stepDone", flow.step)
	}
	w = client.do(http.MethodPost, "/step4", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("second POST /step4 status = %d", w.Code)
	}
	assertSetupContains(t, w.Body.String(), "Step 5 of 5", "Done")
	if len(system.printCalls) != 1 {
		t.Fatalf("second POST /step4 printed again: %d calls", len(system.printCalls))
	}
	w = client.do(http.MethodGet, "/", nil)
	assertSetupContains(t, w.Body.String(), "Step 5 of 5", "Done")
	if len(system.printCalls) != 1 {
		t.Fatalf("GET / after done printed again: %d calls", len(system.printCalls))
	}
}

func TestSetupFlowRefusesTestPageWhilePrinting(t *testing.T) {
	system := &fakeSetupSystem{printers: []string{"Harbour Front"}}
	entered := make(chan struct{})
	release := make(chan struct{})
	system.printFn = func(queue, name string) error {
		close(entered)
		<-release
		return nil
	}
	_, client := newSetupTestClient(t, system)
	client.do(http.MethodGet, "/", nil)
	client.do(http.MethodPost, "/step1", url.Values{
		"service": {"https://prints.harbour-house.example"},
		"code":    {"23456-789AB"},
	})
	client.do(http.MethodPost, "/step2", url.Values{
		"queue": {"Harbour Front"},
		"name":  {"Front office"},
	})
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		first <- client.do(http.MethodPost, "/step4", nil)
	}()
	select {
	case <-entered:
	case w := <-first:
		t.Fatalf("first test page request ended before printing: status %d", w.Code)
	}
	second := client.do(http.MethodPost, "/step4", nil)
	if second.Code != http.StatusConflict {
		t.Fatalf("POST /step4 while printing status = %d, want %d", second.Code, http.StatusConflict)
	}
	close(release)
	w := <-first
	assertSetupContains(t, w.Body.String(), "Step 5 of 5", "Done")
	if len(system.printCalls) != 1 {
		t.Fatalf("test page calls = %d, want 1", len(system.printCalls))
	}
}

func TestSetupFlowRejectsWrongMethod(t *testing.T) {
	system := &fakeSetupSystem{}
	_, client := newSetupTestClient(t, system)
	w := client.do(http.MethodPost, "/", nil)
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST / status = %d, want %d", w.Code, http.StatusMethodNotAllowed)
	}
	w = client.do(http.MethodGet, "/step1", nil)
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /step1 status = %d, want %d", w.Code, http.StatusMethodNotAllowed)
	}
	w = client.do(http.MethodGet, "/missing", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("GET /missing status = %d, want %d", w.Code, http.StatusNotFound)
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
}

func TestIsSetupExecutable(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{path: `C:\Users\Harbour\Downloads\OpenPrintRoom-Setup.exe`, want: true},
		{path: `/tmp/openprintroom-setup.exe`, want: true},
		{path: `C:\Program Files\Open Print Room\print-pc.exe`, want: false},
		{path: `print-pc`, want: false},
	}
	for _, tc := range cases {
		if got := isSetupExecutable(tc.path); got != tc.want {
			t.Errorf("isSetupExecutable(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}
