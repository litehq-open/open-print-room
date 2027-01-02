package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
)

// setupSystem is everything the setup steps touch outside the local page:
// the service, the spooler, the filesystem and the command runner. The
// Windows implementation lives in setup_windows.go; tests replace it with a
// fake.
type setupSystem interface {
	ExistingInstall(ctx context.Context, configPath string) (bool, error)
	ListPrinters(ctx context.Context) ([]string, error)
	Pair(ctx context.Context, service, code, queue, name string, color bool) (pairExchangeResponse, error)
	PrepareConfigFolder(configPath string) error
	WriteConfig(configPath string, cfg Config) error
	Install(ctx context.Context, configPath string) error
	PrintTestPage(queue, name string) error
	RegisterApp(ctx context.Context, version string) error
	UninstallAll(ctx context.Context, confirmed bool) error
	Log(line string)
	OpenBrowser(url string) error
}

type setupStep int

const (
	stepUnknown setupStep = iota
	stepPair
	stepPrinter
	stepInstall
	stepTest
	stepDone
	stepExisting
	stepRepaired
	stepUninstallConfirm
	stepRemoved
	stepClosed
)

const setupPageStart = `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Open Print Room setup</title></head>
<body>
<h1>Open Print Room setup</h1>
`

const setupPageEnd = `</body>
</html>
`

const setupRefusedMessage = "Open Print Room setup refused this request."

// setupFlow is the state machine behind the local setup page. It holds the
// pairing code and the token only while they are needed, and never writes
// them into a page or a log line.
type setupFlow struct {
	mu          sync.Mutex
	system      setupSystem
	configPath  string
	csrfToken   string
	origin      string
	step        setupStep
	detected    bool
	existing    bool
	serviceURL  string
	pairCode    string
	printers    []string
	queue       string
	printerName string
	color       bool
	paired      pairExchangeResponse
	installOK   bool
	printing    bool
	message     string
	closed      bool
	onClose     func()
	closeOnce   sync.Once
}

func newSetupFlow(system setupSystem, configPath string) (*setupFlow, error) {
	token, err := newSetupToken()
	if err != nil {
		return nil, errors.New("cannot start the setup page")
	}
	return &setupFlow{
		system:     system,
		configPath: configPath,
		csrfToken:  token,
	}, nil
}

func newSetupToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

func (f *setupFlow) notifyClosed() {
	f.closeOnce.Do(func() {
		if f.onClose != nil {
			f.onClose()
		}
	})
}

func (f *setupFlow) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", f.handleIndex)
	mux.HandleFunc("/step1", f.guardPost(f.handleStep1))
	mux.HandleFunc("/step2", f.guardPost(f.handleStep2))
	mux.HandleFunc("/step3", f.guardPost(f.handleStep3))
	mux.HandleFunc("/step4", f.guardPost(f.handleStep4))
	mux.HandleFunc("/rescan", f.guardPost(f.handleRescan))
	mux.HandleFunc("/repair", f.guardPost(f.handleRepair))
	mux.HandleFunc("/uninstall", f.guardPost(f.handleUninstallConfirm))
	mux.HandleFunc("/uninstall/confirm", f.guardPost(f.handleUninstall))
	mux.HandleFunc("/cancel", f.guardPost(f.handleCancel))
	mux.HandleFunc("/close", f.guardPost(f.handleClose))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !f.sameOrigin(r, r.Method == http.MethodPost) {
			writeSetupPlain(w, http.StatusForbidden, setupRefusedMessage)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// sameOrigin accepts only requests addressed to the loopback address and
// port this setup run listens on. POST requests must also carry that exact
// Origin; a missing or foreign Origin is refused.
func (f *setupFlow) sameOrigin(r *http.Request, requireOrigin bool) bool {
	if f.origin == "" {
		return false
	}
	wantHost := strings.TrimPrefix(f.origin, "http://")
	if !strings.EqualFold(r.Host, wantHost) {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return !requireOrigin
	}
	return strings.EqualFold(origin, f.origin)
}

// guardPost requires the per-run token in the form body of every POST. The
// token is compared in constant time and never logged.
func (f *setupFlow) guardPost(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			next(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			writeSetupPlain(w, http.StatusBadRequest, "The form could not be read.")
			return
		}
		token := r.PostForm.Get("csrf")
		if f.csrfToken == "" || subtle.ConstantTimeCompare([]byte(token), []byte(f.csrfToken)) != 1 {
			writeSetupPlain(w, http.StatusForbidden, setupRefusedMessage)
			return
		}
		next(w, r)
	}
}

func (f *setupFlow) ensureDetectedLocked(ctx context.Context) error {
	if f.detected {
		return nil
	}
	existing, err := f.system.ExistingInstall(ctx, f.configPath)
	if err != nil {
		return err
	}
	f.detected = true
	f.existing = existing
	if existing {
		f.step = stepExisting
	} else {
		f.step = stepPair
	}
	return nil
}

func (f *setupFlow) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		writeSetupPlain(w, http.StatusNotFound, "Not found.")
		return
	}
	if r.Method != http.MethodGet {
		writeSetupPlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.ensureDetectedLocked(context.Background()); err != nil {
		writeSetupPlain(w, http.StatusInternalServerError, "Open Print Room setup could not check this computer.")
		return
	}
	switch f.step {
	case stepPair:
		writeSetupPage(w, f.renderStepPair())
	case stepPrinter:
		writeSetupPage(w, f.renderStepPrinter())
	case stepInstall:
		if f.installOK {
			writeSetupPage(w, f.renderStepInstallOK())
		} else {
			writeSetupPage(w, f.renderStepInstallError())
		}
	case stepTest:
		if f.installOK && f.message == "" {
			writeSetupPage(w, f.renderStepInstallOK())
		} else {
			writeSetupPage(w, f.renderStepTestError())
		}
	case stepDone:
		writeSetupPage(w, f.renderStepDone())
	case stepExisting:
		writeSetupPage(w, f.renderExisting())
	case stepRepaired:
		writeSetupPage(w, f.renderRepaired())
	case stepUninstallConfirm:
		writeSetupPage(w, f.renderUninstallConfirm())
	case stepRemoved:
		writeSetupPage(w, f.renderRemoved())
	case stepClosed:
		writeSetupPage(w, f.renderClosed())
	default:
		writeSetupPlain(w, http.StatusInternalServerError, "Open Print Room setup is not ready.")
	}
}

func (f *setupFlow) handleStep1(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeSetupPlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ctx := context.Background()
	if err := f.ensureDetectedLocked(ctx); err != nil {
		writeSetupPlain(w, http.StatusInternalServerError, "Open Print Room setup could not check this computer.")
		return
	}
	if f.existing {
		writeSetupPage(w, f.renderExisting())
		return
	}
	service := strings.TrimSpace(r.PostForm.Get("service"))
	code := strings.TrimSpace(r.PostForm.Get("code"))
	f.serviceURL = strings.TrimRight(service, "/")
	if validateServiceURL(service) != nil {
		f.message = "Enter the service address as an https address and the pairing code."
		f.step = stepPair
		writeSetupPage(w, f.renderStepPair())
		return
	}
	if code == "" {
		f.message = "Enter the pairing code from the admin page."
		f.step = stepPair
		writeSetupPage(w, f.renderStepPair())
		return
	}
	f.pairCode = code
	f.message = ""
	f.system.Log("step 1: service address and pairing code entered")
	printers, err := f.system.ListPrinters(ctx)
	if err != nil {
		f.printers = nil
		f.message = "The printers on this computer could not be listed."
	} else {
		f.printers = printers
	}
	f.step = stepPrinter
	writeSetupPage(w, f.renderStepPrinter())
}

func (f *setupFlow) handleRescan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeSetupPlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ctx := context.Background()
	if err := f.ensureDetectedLocked(ctx); err != nil {
		writeSetupPlain(w, http.StatusInternalServerError, "Open Print Room setup could not check this computer.")
		return
	}
	if f.step != stepPrinter {
		writeSetupPage(w, f.renderStepPair())
		return
	}
	printers, err := f.system.ListPrinters(ctx)
	if err != nil {
		f.printers = nil
		f.message = "The printers on this computer could not be listed."
	} else {
		f.printers = printers
		f.message = ""
	}
	writeSetupPage(w, f.renderStepPrinter())
}

func (f *setupFlow) handleStep2(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeSetupPlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ctx := context.Background()
	if err := f.ensureDetectedLocked(ctx); err != nil {
		writeSetupPlain(w, http.StatusInternalServerError, "Open Print Room setup could not check this computer.")
		return
	}
	if f.existing {
		writeSetupPage(w, f.renderExisting())
		return
	}
	if f.step != stepPrinter {
		writeSetupPage(w, f.renderStepPair())
		return
	}
	queue := r.PostForm.Get("queue")
	name := strings.TrimSpace(r.PostForm.Get("name"))
	color := r.PostForm.Get("color") != ""
	f.queue = queue
	f.printerName = name
	f.color = color
	if !setupContains(f.printers, queue) {
		f.message = "Choose a printer from the list."
		writeSetupPage(w, f.renderStepPrinter())
		return
	}
	if !validSetupPrinterName(name) {
		f.message = "Give the printer a name people will see in the service (1 to 120 characters)."
		writeSetupPage(w, f.renderStepPrinter())
		return
	}
	f.message = ""
	if err := f.system.PrepareConfigFolder(f.configPath); err != nil {
		f.system.Log("step 2: config folder not ready")
		f.message = "The config file could not be written to the data folder. Check the data folder and try again."
		writeSetupPage(w, f.renderStepPrinter())
		return
	}
	f.system.Log("step 2: pairing requested")
	result, err := f.system.Pair(ctx, f.serviceURL, f.pairCode, queue, name, color)
	if err != nil {
		f.system.Log("step 2: pairing failed")
		f.pairCode = ""
		f.paired = pairExchangeResponse{}
		f.step = stepPair
		if strings.Contains(err.Error(), "pairing code") {
			f.message = "The pairing code is not valid or has expired. Check the code and try again."
		} else {
			f.message = "The service could not be reached. Check the service address and try again."
		}
		writeSetupPage(w, f.renderStepPair())
		return
	}
	f.system.Log("step 2: paired")
	f.paired = result
	f.pairCode = ""
	f.runInstallLocked(ctx)
	if f.installOK {
		writeSetupPage(w, f.renderStepInstallOK())
	} else {
		writeSetupPage(w, f.renderStepInstallError())
	}
}

func (f *setupFlow) runInstallLocked(ctx context.Context) {
	f.step = stepInstall
	f.installOK = false
	cfg := Config{
		ServiceURL:     f.serviceURL,
		PrintPCID:      f.paired.PrintPCID,
		PrinterID:      f.paired.PrinterID,
		Token:          f.paired.Token,
		Queue:          f.queue,
		TempDir:        filepath.Join(filepath.Dir(f.configPath), "tmp"),
		TimeoutMinutes: 30,
		PollSeconds:    25,
	}
	if err := f.system.WriteConfig(f.configPath, cfg); err != nil {
		f.system.Log("step 3: config write failed")
		f.message = "The config file could not be written to the data folder."
		return
	}
	f.system.Log("step 3: config written")
	if err := f.system.Install(ctx, f.configPath); err != nil {
		f.system.Log("step 3: install failed")
		f.message = "The print-pc service could not be installed. Check that this computer allows services to be installed and try again."
		return
	}
	f.system.Log("step 3: installed")
	if err := f.system.RegisterApp(ctx, programVersion); err != nil {
		f.system.Log("step 3: Installed apps entry failed")
		f.message = "Open Print Room could not be added to Installed apps. Try again."
		return
	}
	f.system.Log("step 3: Installed apps entry saved")
	f.installOK = true
	f.message = ""
	f.paired.Token = ""
	f.step = stepTest
}

func (f *setupFlow) handleStep3(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeSetupPlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ctx := context.Background()
	if err := f.ensureDetectedLocked(ctx); err != nil {
		writeSetupPlain(w, http.StatusInternalServerError, "Open Print Room setup could not check this computer.")
		return
	}
	if f.existing {
		writeSetupPage(w, f.renderExisting())
		return
	}
	if f.installOK {
		writeSetupPage(w, f.renderStepInstallOK())
		return
	}
	if f.paired.Token == "" {
		f.step = stepPair
		f.message = "Start again with a new pairing code."
		writeSetupPage(w, f.renderStepPair())
		return
	}
	f.runInstallLocked(ctx)
	if f.installOK {
		writeSetupPage(w, f.renderStepInstallOK())
	} else {
		writeSetupPage(w, f.renderStepInstallError())
	}
}

func (f *setupFlow) handleStep4(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeSetupPlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
		return
	}
	f.mu.Lock()
	ctx := context.Background()
	if err := f.ensureDetectedLocked(ctx); err != nil {
		f.mu.Unlock()
		writeSetupPlain(w, http.StatusInternalServerError, "Open Print Room setup could not check this computer.")
		return
	}
	if f.existing {
		body := f.renderExisting()
		f.mu.Unlock()
		writeSetupPage(w, body)
		return
	}
	if f.step == stepDone {
		body := f.renderStepDone()
		f.mu.Unlock()
		writeSetupPage(w, body)
		return
	}
	if f.step == stepClosed {
		body := f.renderClosed()
		f.mu.Unlock()
		writeSetupPage(w, body)
		return
	}
	if !f.installOK {
		if f.paired.Token != "" {
			f.step = stepInstall
			body := f.renderStepInstallError()
			f.mu.Unlock()
			writeSetupPage(w, body)
		} else {
			f.step = stepPair
			body := f.renderStepPair()
			f.mu.Unlock()
			writeSetupPage(w, body)
		}
		return
	}
	if f.step != stepTest {
		body := f.renderStepInstallOK()
		f.mu.Unlock()
		writeSetupPage(w, body)
		return
	}
	if f.printing {
		f.mu.Unlock()
		writeSetupPlain(w, http.StatusConflict, "The test page is already being printed.")
		return
	}
	f.printing = true
	queue := f.queue
	printerName := f.printerName
	f.mu.Unlock()
	f.system.Log("step 4: test page requested")
	err := f.system.PrintTestPage(queue, printerName)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.printing = false
	if err != nil {
		f.system.Log("step 4: test page failed")
		f.message = "The test page could not be printed. Check that the printer is on and has paper, then try again."
		f.step = stepTest
		writeSetupPage(w, f.renderStepTestError())
		return
	}
	f.system.Log("step 4: test page sent")
	f.message = ""
	f.step = stepDone
	writeSetupPage(w, f.renderStepDone())
}

func (f *setupFlow) handleRepair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeSetupPlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ctx := context.Background()
	if err := f.ensureDetectedLocked(ctx); err != nil {
		writeSetupPlain(w, http.StatusInternalServerError, "Open Print Room setup could not check this computer.")
		return
	}
	if !f.existing {
		writeSetupPage(w, f.renderStepPair())
		return
	}
	f.system.Log("repair started")
	if err := f.system.Install(ctx, f.configPath); err != nil {
		f.system.Log("repair failed")
		f.message = "The repair could not finish. Check that this computer allows services to be installed and try again."
		f.step = stepExisting
		writeSetupPage(w, f.renderExisting())
		return
	}
	if err := f.system.RegisterApp(ctx, programVersion); err != nil {
		f.system.Log("repair failed")
		f.message = "The repair could not finish. Check that this computer allows services to be installed and try again."
		f.step = stepExisting
		writeSetupPage(w, f.renderExisting())
		return
	}
	f.system.Log("repair finished")
	f.message = ""
	f.step = stepRepaired
	writeSetupPage(w, f.renderRepaired())
}

func (f *setupFlow) handleUninstallConfirm(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeSetupPlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.ensureDetectedLocked(context.Background()); err != nil {
		writeSetupPlain(w, http.StatusInternalServerError, "Open Print Room setup could not check this computer.")
		return
	}
	if !f.existing {
		writeSetupPage(w, f.renderStepPair())
		return
	}
	f.message = ""
	f.step = stepUninstallConfirm
	writeSetupPage(w, f.renderUninstallConfirm())
}

func (f *setupFlow) handleCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeSetupPlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.existing {
		f.step = stepExisting
		f.message = ""
		writeSetupPage(w, f.renderExisting())
		return
	}
	writeSetupPage(w, f.renderStepPair())
}

func (f *setupFlow) handleUninstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeSetupPlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ctx := context.Background()
	if err := f.ensureDetectedLocked(ctx); err != nil {
		writeSetupPlain(w, http.StatusInternalServerError, "Open Print Room setup could not check this computer.")
		return
	}
	if !f.existing {
		writeSetupPage(w, f.renderStepPair())
		return
	}
	f.system.Log("uninstall started")
	if err := f.system.UninstallAll(ctx, true); err != nil {
		f.system.Log("uninstall failed")
		f.message = "Open Print Room could not be removed. Try again."
		f.step = stepExisting
		writeSetupPage(w, f.renderExisting())
		return
	}
	f.system.Log("uninstall finished")
	f.message = ""
	f.step = stepRemoved
	writeSetupPage(w, f.renderRemoved())
}

func (f *setupFlow) handleClose(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeSetupPlain(w, http.StatusMethodNotAllowed, "That method is not allowed here.")
		return
	}
	f.mu.Lock()
	f.step = stepClosed
	f.closed = true
	body := f.renderClosed()
	f.mu.Unlock()
	writeSetupPage(w, body)
	f.notifyClosed()
}

func (f *setupFlow) csrfField() string {
	return "<input type=\"hidden\" name=\"csrf\" value=\"" + html.EscapeString(f.csrfToken) + "\">\n"
}

func (f *setupFlow) renderStepPair() string {
	var b strings.Builder
	b.WriteString("<h2>Step 1 of 5: Service and pairing code</h2>\n")
	b.WriteString("<p>Ask the service admin for a one-time pairing code. The code lasts 15 minutes and works once.</p>\n")
	if f.message != "" {
		b.WriteString("<p role=\"alert\">" + html.EscapeString(f.message) + "</p>\n")
	}
	b.WriteString("<form method=\"post\" action=\"/step1\">\n")
	b.WriteString(f.csrfField())
	b.WriteString("<p><label>Service address <input type=\"url\" name=\"service\" value=\"" + html.EscapeString(f.serviceURL) + "\" required></label></p>\n")
	b.WriteString("<p><label>Pairing code <input type=\"text\" name=\"code\" autocomplete=\"off\" required></label></p>\n")
	b.WriteString("<p><button type=\"submit\">Continue</button></p>\n")
	b.WriteString("</form>\n")
	return b.String()
}

func (f *setupFlow) renderStepPrinter() string {
	var b strings.Builder
	b.WriteString("<h2>Step 2 of 5: Choose the printer</h2>\n")
	b.WriteString("<p>Service: " + html.EscapeString(f.serviceURL) + "</p>\n")
	if f.message != "" {
		b.WriteString("<p role=\"alert\">" + html.EscapeString(f.message) + "</p>\n")
	}
	if len(f.printers) == 0 {
		b.WriteString("<p>No printers are installed on this computer.</p>\n")
		b.WriteString("<form method=\"post\" action=\"/rescan\">\n")
		b.WriteString(f.csrfField())
		b.WriteString("<button type=\"submit\">Check again</button></form>\n")
		return b.String()
	}
	b.WriteString("<form method=\"post\" action=\"/step2\">\n")
	b.WriteString(f.csrfField())
	b.WriteString("<p><label>Printer on this computer <select name=\"queue\">\n")
	for _, printer := range f.printers {
		b.WriteString("<option value=\"" + html.EscapeString(printer) + "\">" + html.EscapeString(printer) + "</option>\n")
	}
	b.WriteString("</select></label></p>\n")
	b.WriteString("<p><label>Name people see in the service <input type=\"text\" name=\"name\" maxlength=\"120\" value=\"" + html.EscapeString(f.printerName) + "\" required></label></p>\n")
	checked := ""
	if f.color {
		checked = " checked"
	}
	b.WriteString("<p><label><input type=\"checkbox\" name=\"color\" value=\"yes\"" + checked + "> This printer prints color</label></p>\n")
	b.WriteString("<p><button type=\"submit\">Pair and install</button></p>\n")
	b.WriteString("</form>\n")
	return b.String()
}

func (f *setupFlow) renderStepInstallOK() string {
	var b strings.Builder
	b.WriteString("<h2>Step 3 of 5: Installed</h2>\n")
	b.WriteString("<p>Open Print Room is installed and the print-pc service is running for " + html.EscapeString(f.printerName) + ".</p>\n")
	b.WriteString("<form method=\"post\" action=\"/step4\">\n")
	b.WriteString(f.csrfField())
	b.WriteString("<button type=\"submit\">Print a test page</button></form>\n")
	return b.String()
}

func (f *setupFlow) renderStepInstallError() string {
	var b strings.Builder
	b.WriteString("<h2>Step 3 of 5: Install</h2>\n")
	b.WriteString("<p role=\"alert\">" + html.EscapeString(f.message) + "</p>\n")
	b.WriteString("<form method=\"post\" action=\"/step3\">\n")
	b.WriteString(f.csrfField())
	b.WriteString("<button type=\"submit\">Try again</button></form>\n")
	return b.String()
}

func (f *setupFlow) renderStepTestError() string {
	var b strings.Builder
	b.WriteString("<h2>Step 4 of 5: Test page</h2>\n")
	b.WriteString("<p role=\"alert\">" + html.EscapeString(f.message) + "</p>\n")
	b.WriteString("<form method=\"post\" action=\"/step4\">\n")
	b.WriteString(f.csrfField())
	b.WriteString("<button type=\"submit\">Try the test page again</button></form>\n")
	return b.String()
}

func (f *setupFlow) renderStepDone() string {
	var b strings.Builder
	b.WriteString("<h2>Step 5 of 5: Done</h2>\n")
	b.WriteString("<p>The printer <strong>" + html.EscapeString(f.printerName) + "</strong> is ready.</p>\n")
	b.WriteString("<p>To add the printer on a phone or PC, open the service at <a href=\"" + html.EscapeString(f.serviceURL) + "\">" + html.EscapeString(f.serviceURL) + "</a> and use the personal printer address from the admin page with the IPP printer settings.</p>\n")
	b.WriteString("<form method=\"post\" action=\"/close\">\n")
	b.WriteString(f.csrfField())
	b.WriteString("<button type=\"submit\">Close</button></form>\n")
	return b.String()
}

func (f *setupFlow) renderExisting() string {
	var b strings.Builder
	b.WriteString("<h2>Open Print Room is already installed</h2>\n")
	b.WriteString("<p>This computer already has Open Print Room installed. Repair keeps the existing service and config. Uninstall removes the service, program, settings and logs.</p>\n")
	if f.message != "" {
		b.WriteString("<p role=\"alert\">" + html.EscapeString(f.message) + "</p>\n")
	}
	b.WriteString("<form method=\"post\" action=\"/repair\">\n")
	b.WriteString(f.csrfField())
	b.WriteString("<button type=\"submit\">Repair</button></form>\n")
	b.WriteString("<form method=\"post\" action=\"/uninstall\">\n")
	b.WriteString(f.csrfField())
	b.WriteString("<button type=\"submit\">Uninstall</button></form>\n")
	return b.String()
}

func (f *setupFlow) renderRepaired() string {
	var b strings.Builder
	b.WriteString("<h2>Repair finished</h2>\n")
	b.WriteString("<p>Installed and running.</p>\n")
	b.WriteString("<form method=\"post\" action=\"/close\">\n")
	b.WriteString(f.csrfField())
	b.WriteString("<button type=\"submit\">Close</button></form>\n")
	return b.String()
}

func (f *setupFlow) renderUninstallConfirm() string {
	var b strings.Builder
	b.WriteString("<h2>Remove Open Print Room?</h2>\n")
	b.WriteString("<p>This removes the print-pc service, the program and all settings and logs in the data folder.</p>\n")
	b.WriteString("<form method=\"post\" action=\"/uninstall/confirm\">\n")
	b.WriteString(f.csrfField())
	b.WriteString("<button type=\"submit\">Remove Open Print Room</button></form>\n")
	b.WriteString("<form method=\"post\" action=\"/cancel\">\n")
	b.WriteString(f.csrfField())
	b.WriteString("<button type=\"submit\">Cancel</button></form>\n")
	return b.String()
}

func (f *setupFlow) renderRemoved() string {
	var b strings.Builder
	b.WriteString("<h2>Open Print Room was removed</h2>\n")
	b.WriteString("<p>The print-pc service, program, settings and logs were removed.</p>\n")
	b.WriteString("<form method=\"post\" action=\"/close\">\n")
	b.WriteString(f.csrfField())
	b.WriteString("<button type=\"submit\">Close</button></form>\n")
	return b.String()
}

func (f *setupFlow) renderClosed() string {
	return "<h2>Setup is closed</h2>\n<p>You can close this window.</p>\n"
}

func writeSetupPage(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, setupPageStart+body+setupPageEnd)
}

func writeSetupPlain(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, message+"\n")
}

func setupContains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func validSetupPrinterName(name string) bool {
	if name == "" || len(name) > 120 {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// testPagePDF builds a small one-page PDF for the setup test print. The test
// page is sent directly to the spooler with the same driver-version data type
// rule as a normal job, because no job exists in the service during setup and
// this proves the selected queue and spooler work before anyone prints.
func testPagePDF() []byte {
	content := "BT /F1 18 Tf 72 760 Td (Open Print Room test page) Tj ET\n"
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(content), content),
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects))
	for i, object := range objects {
		offsets[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, object)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n", len(objects)+1)
	b.WriteString("0000000000 65535 f \n")
	for _, offset := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return b.Bytes()
}
