package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	setupCookieName           = "opr_setup"
	setupIdleTimeout          = 15 * time.Minute
	setupIdleCheckInterval    = time.Second
	defaultSetupLockName      = "OpenPrintRoomSetup"
	setupHandoverFileName     = "setup.url"
	setupHandoverFolderName   = "Open Print Room"
	maxSetupPrinterNameLength = 60
)

var (
	errSetupAlreadyOpen = errors.New("setup is already open")
	errSetupWindowsOnly = errors.New("setup is only available on Windows")
)

type setupPairFunc func(ctx context.Context, configPath, service, code, queue, name string, color bool) (setupPairResult, error)

// setupPairForPage is the pairing step the setup page uses. Tests replace it
// so the page flow can be checked without a service.
var setupPairForPage setupPairFunc = pairForSetup

// setupSystem is the part of the computer the setup page changes. The Windows
// implementation uses the 55a install and uninstall code; tests use a fake.
type setupSystem interface {
	ExistingInstall(ctx context.Context, configPath string) (bool, error)
	ListPrinters(ctx context.Context) ([]string, error)
	WriteConfig(configPath string, cfg Config) error
	Install(ctx context.Context, configPath string) error
	VerifyInstalledManifest(ctx context.Context) error
	RegisterApp(ctx context.Context, version string) error
	PrintTestPage(queue, name string) error
	UninstallAll(ctx context.Context, confirmed bool) error
	Log(line string)
}

// setupAuth holds the one-time opening secret and the cookie issued in
// exchange for it. The secret is compared in constant time and can be used
// once; the cookie is required on every later request.
type setupAuth struct {
	mu       sync.Mutex
	secret   string
	cookie   string
	redeemed bool
}

func newSetupAuth() (*setupAuth, error) {
	secret, err := randomSetupHex(32)
	if err != nil {
		return nil, errors.New("cannot create the setup secret")
	}
	cookie, err := randomSetupHex(32)
	if err != nil {
		return nil, errors.New("cannot create the setup session")
	}
	return &setupAuth{secret: secret, cookie: cookie}, nil
}

func randomSetupHex(size int) (string, error) {
	raw := make([]byte, size)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

func constantTimeEqual(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

func (a *setupAuth) openingSecret() string {
	return a.secret
}

func (a *setupAuth) redeem(candidate string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if candidate == "" || a.redeemed {
		return "", false
	}
	if !constantTimeEqual(candidate, a.secret) {
		return "", false
	}
	a.redeemed = true
	return a.cookie, true
}

func (a *setupAuth) validCookie(value string) bool {
	if value == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return constantTimeEqual(value, a.cookie)
}

// setupIdle is the server-side inactivity timer. Every authenticated request
// resets it; once it expires the listener closes and setup ends.
type setupIdle struct {
	mu      sync.Mutex
	now     func() time.Time
	timeout time.Duration
	last    time.Time
}

func newSetupIdle(now func() time.Time, timeout time.Duration) *setupIdle {
	if now == nil {
		now = time.Now
	}
	if timeout <= 0 {
		timeout = setupIdleTimeout
	}
	return &setupIdle{now: now, timeout: timeout, last: now()}
}

func (i *setupIdle) touch() {
	i.mu.Lock()
	i.last = i.now()
	i.mu.Unlock()
}

func (i *setupIdle) expired() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return !i.now().Before(i.last.Add(i.timeout))
}

type setupStep int

const (
	stepPair setupStep = iota
	stepPrinter
	stepInstallError
	stepInstalled
	stepTestError
	stepDone
	stepExisting
	stepRepaired
	stepUninstallConfirm
	stepRemoved
	stepClosed
	stepCheckError
)

type setupFlow struct {
	mu             sync.Mutex
	system         setupSystem
	configPath     string
	origin         string
	host           string
	auth           *setupAuth
	pair           setupPairFunc
	idle           *setupIdle
	step           setupStep
	detected       bool
	existing       bool
	serviceURL     string
	pairCode       string
	printers       []string
	printersErr    string
	queue          string
	printerName    string
	color          bool
	trustedConfig  Config
	paired         pairExchangeResponse
	installed      bool
	configWritten  bool
	retryArmed     bool
	message        string
	closed         bool
	closedCh       chan struct{}
	closeOnce      sync.Once
	removeHandover func()
}

func newSetupFlow(system setupSystem, configPath, origin string, auth *setupAuth, now func() time.Time, idleTimeout time.Duration) *setupFlow {
	host := strings.TrimPrefix(origin, "http://")
	if parsed, err := url.Parse(origin); err == nil && parsed.Host != "" {
		host = parsed.Host
	}
	return &setupFlow{
		system:     system,
		configPath: configPath,
		origin:     origin,
		host:       host,
		auth:       auth,
		pair:       setupPairForPage,
		idle:       newSetupIdle(now, idleTimeout),
		step:       stepPair,
		closedCh:   make(chan struct{}),
	}
}

func (f *setupFlow) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", f.handleRoot)
	mux.HandleFunc("/step1", f.handleStep1)
	mux.HandleFunc("/step2", f.handleStep2)
	mux.HandleFunc("/step3", f.handleStep3)
	mux.HandleFunc("/step4", f.handleStep4)
	mux.HandleFunc("/rescan", f.handleRescan)
	mux.HandleFunc("/repair", f.handleRepair)
	mux.HandleFunc("/uninstall", f.handleUninstall)
	mux.HandleFunc("/uninstall/confirm", f.handleUninstallConfirm)
	mux.HandleFunc("/cancel", f.handleCancel)
	mux.HandleFunc("/close", f.handleClose)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.setSecurityHeaders(w)
		if !strings.EqualFold(r.Host, f.host) {
			f.writeForbidden(w)
			return
		}
		cookie, cookieErr := r.Cookie(setupCookieName)
		authenticated := cookieErr == nil && f.auth.validCookie(cookie.Value)
		if !authenticated {
			if r.Method == http.MethodGet && r.URL.Path == "/" {
				if secret := r.URL.Query().Get("s"); secret != "" {
					f.handleArrival(w, r, secret)
					return
				}
			}
			f.writeForbidden(w)
			return
		}
		if r.Method == http.MethodPost && r.Header.Get("Origin") != f.origin {
			f.writeForbidden(w)
			return
		}
		f.idle.touch()
		mux.ServeHTTP(w, r)
	})
}

func (f *setupFlow) setSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
}

func (f *setupFlow) writeForbidden(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	_, _ = io.WriteString(w, "Forbidden.\n")
}

func (f *setupFlow) handleArrival(w http.ResponseWriter, r *http.Request, secret string) {
	cookie, ok := f.auth.redeem(secret)
	if !ok {
		f.writeForbidden(w)
		return
	}
	f.idle.touch()
	f.mu.Lock()
	remove := f.removeHandover
	f.removeHandover = nil
	f.mu.Unlock()
	if remove != nil {
		remove()
	}
	http.SetCookie(w, &http.Cookie{
		Name:     setupCookieName,
		Value:    cookie,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	w.Header().Set("Location", "/")
	w.WriteHeader(http.StatusSeeOther)
}

func (f *setupFlow) detectLocked(ctx context.Context) {
	f.detected = true
	existing, err := f.system.ExistingInstall(ctx, f.configPath)
	if err != nil {
		f.step = stepCheckError
		f.retryArmed = false
		f.message = "Open Print Room could not check whether it is already installed: " + err.Error()
		return
	}
	f.existing = existing
	if existing {
		f.step = stepExisting
		f.retryArmed = true
		return
	}
	f.step = stepPair
}

func (f *setupFlow) ensureDetectedLocked(ctx context.Context) {
	if !f.detected {
		f.detectLocked(ctx)
	}
}

func (f *setupFlow) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		f.renderClosedLocked(w)
		return
	}
	if !f.detected {
		f.detectLocked(r.Context())
	} else if f.step == stepCheckError {
		f.detected = false
		f.detectLocked(r.Context())
	}
	if f.step == stepInstallError || f.step == stepTestError || f.step == stepExisting {
		f.retryArmed = true
	}
	f.renderLocked(w)
}

func (f *setupFlow) handleStep1(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		f.renderClosedLocked(w)
		return
	}
	f.ensureDetectedLocked(r.Context())
	if f.step != stepPair {
		f.renderLocked(w)
		return
	}
	service := strings.TrimSpace(r.FormValue("service"))
	code := strings.TrimSpace(r.FormValue("code"))
	f.serviceURL = service
	if code == "" {
		f.message = "Enter the pairing code from the service."
		f.renderLocked(w)
		return
	}
	if validateServiceURL(service) != nil {
		f.message = "Enter the service address as an https address, for example https://prints.harbour-house.example."
		f.renderLocked(w)
		return
	}
	f.serviceURL = service
	f.message = ""
	f.pairCode = code
	f.queue = ""
	f.printerName = ""
	f.printers = nil
	f.printersErr = ""
	printers, err := f.system.ListPrinters(r.Context())
	if err != nil {
		f.printersErr = "The printers installed on this computer could not be read."
	} else {
		f.printers = printers
	}
	f.step = stepPrinter
	f.renderLocked(w)
}

func (f *setupFlow) queueInstalled(queue string) bool {
	for _, printer := range f.printers {
		if printer == queue {
			return true
		}
	}
	return false
}

func (f *setupFlow) handleStep2(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		f.renderClosedLocked(w)
		return
	}
	f.ensureDetectedLocked(r.Context())
	if f.step != stepPrinter {
		f.renderLocked(w)
		return
	}
	queue := r.FormValue("queue")
	name := strings.TrimSpace(r.FormValue("name"))
	color := r.FormValue("color") == "yes"
	f.queue = queue
	f.printerName = name
	f.color = color
	if !f.queueInstalled(queue) {
		f.message = "Choose a printer from the list."
		f.renderLocked(w)
		return
	}
	if name == "" {
		f.message = "Give the printer a name."
		f.renderLocked(w)
		return
	}
	if !validSetupPrinterName(name) {
		f.message = "The printer name can use only letters, digits, space and -_.()/&, at most 60 characters."
		f.renderLocked(w)
		return
	}
	code := f.pairCode
	if code == "" {
		f.step = stepPair
		f.message = "Get a new pairing code from the service and try again."
		f.renderLocked(w)
		return
	}
	f.message = ""
	result, err := f.pair(r.Context(), f.configPath, f.serviceURL, code, queue, name, color)
	if err != nil {
		var svcErr *pairServiceError
		if errors.As(err, &svcErr) && svcErr.status == http.StatusBadRequest {
			f.message = err.Error()
			f.renderLocked(w)
			return
		}
		if result.codeSent {
			f.pairCode = ""
			f.step = stepPair
			if errors.As(err, &svcErr) && (svcErr.status == http.StatusNotFound || svcErr.status == http.StatusTooManyRequests) {
				f.message = "The pairing code is not valid or has expired. Get a new code from the service and try again."
			} else {
				f.message = "Pairing could not be completed. Check the service address and the network, get a new code from the service, and try again."
			}
			f.renderLocked(w)
			return
		}
		f.message = "The data folder is not ready: " + err.Error() + " The pairing code was not used and is still good."
		f.renderLocked(w)
		return
	}
	f.pairCode = ""
	f.trustedConfig = result.config
	f.paired = result.response
	f.runInstallLocked(r.Context(), w)
}

func (f *setupFlow) runInstallLocked(ctx context.Context, w http.ResponseWriter) {
	if !f.configWritten {
		cfg := applyPairResult(f.trustedConfig, f.serviceURL, f.queue, f.paired, filepath.Dir(f.configPath))
		if err := f.system.WriteConfig(f.configPath, cfg); err != nil {
			f.installFailedLocked("Open Print Room could not be installed: " + err.Error())
			f.renderLocked(w)
			return
		}
		f.configWritten = true
		f.trustedConfig = Config{}
		f.paired = pairExchangeResponse{}
	}
	if !f.installed {
		if err := f.system.Install(ctx, f.configPath); err != nil {
			f.installFailedLocked("Open Print Room could not be installed: " + err.Error())
			f.renderLocked(w)
			return
		}
		if err := f.system.VerifyInstalledManifest(ctx); err != nil {
			f.installFailedLocked("Open Print Room could not be installed: the administrator rights manifest check failed: " + err.Error())
			f.renderLocked(w)
			return
		}
		f.installed = true
	}
	if err := f.system.RegisterApp(ctx, programVersion); err != nil {
		f.installFailedLocked("Open Print Room could not be installed: the Installed apps entry could not be registered: " + err.Error())
		f.renderLocked(w)
		return
	}
	f.step = stepInstalled
	f.retryArmed = false
	f.message = ""
	f.system.Log("Open Print Room installed")
	f.renderLocked(w)
}

func (f *setupFlow) installFailedLocked(message string) {
	f.step = stepInstallError
	f.retryArmed = false
	f.message = message
	f.system.Log(message)
}

func (f *setupFlow) handleStep3(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		f.renderClosedLocked(w)
		return
	}
	f.ensureDetectedLocked(r.Context())
	if f.step == stepInstallError {
		if !f.retryArmed {
			f.renderLocked(w)
			return
		}
		f.retryArmed = false
		f.runInstallLocked(r.Context(), w)
		return
	}
	f.renderLocked(w)
}

func (f *setupFlow) handleStep4(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		f.renderClosedLocked(w)
		return
	}
	f.ensureDetectedLocked(r.Context())
	switch f.step {
	case stepInstalled:
		f.runTestLocked(w)
	case stepTestError:
		if !f.retryArmed {
			f.renderLocked(w)
			return
		}
		f.retryArmed = false
		f.runTestLocked(w)
	default:
		f.renderLocked(w)
	}
}

func (f *setupFlow) runTestLocked(w http.ResponseWriter) {
	if err := f.system.PrintTestPage(f.queue, f.printerName); err != nil {
		f.step = stepTestError
		f.retryArmed = false
		f.message = "The test page could not be printed: " + err.Error()
		f.system.Log(f.message)
		f.renderLocked(w)
		return
	}
	f.step = stepDone
	f.retryArmed = false
	f.message = ""
	f.system.Log("Test page sent to the printer")
	f.renderLocked(w)
}

func (f *setupFlow) handleRescan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		f.renderClosedLocked(w)
		return
	}
	f.ensureDetectedLocked(r.Context())
	if f.step != stepPrinter {
		f.renderLocked(w)
		return
	}
	printers, err := f.system.ListPrinters(r.Context())
	if err != nil {
		f.printers = nil
		f.printersErr = "The printers installed on this computer could not be read."
	} else {
		f.printers = printers
		f.printersErr = ""
		if !f.queueInstalled(f.queue) {
			f.queue = ""
		}
	}
	f.renderLocked(w)
}

func (f *setupFlow) handleRepair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		f.renderClosedLocked(w)
		return
	}
	f.ensureDetectedLocked(r.Context())
	if f.step != stepExisting {
		f.renderLocked(w)
		return
	}
	if !f.retryArmed {
		f.renderLocked(w)
		return
	}
	f.retryArmed = false
	if err := f.system.Install(r.Context(), f.configPath); err != nil {
		f.repairFailedLocked(err)
		f.renderLocked(w)
		return
	}
	if err := f.system.VerifyInstalledManifest(r.Context()); err != nil {
		f.repairFailedLocked(err)
		f.renderLocked(w)
		return
	}
	if err := f.system.RegisterApp(r.Context(), programVersion); err != nil {
		f.repairFailedLocked(err)
		f.renderLocked(w)
		return
	}
	f.step = stepRepaired
	f.retryArmed = false
	f.message = ""
	f.system.Log("Open Print Room repaired")
	f.renderLocked(w)
}

func (f *setupFlow) repairFailedLocked(err error) {
	f.step = stepExisting
	f.retryArmed = false
	f.message = "Repair could not reinstall Open Print Room: " + err.Error()
	f.system.Log(f.message)
}

func (f *setupFlow) handleUninstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		f.renderClosedLocked(w)
		return
	}
	f.ensureDetectedLocked(r.Context())
	if f.step == stepExisting || f.step == stepRepaired {
		f.step = stepUninstallConfirm
		f.message = ""
	}
	f.renderLocked(w)
}

func (f *setupFlow) handleCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		f.renderClosedLocked(w)
		return
	}
	f.ensureDetectedLocked(r.Context())
	if f.step == stepUninstallConfirm {
		f.step = stepExisting
		f.retryArmed = true
		f.message = ""
	}
	f.renderLocked(w)
}

func (f *setupFlow) handleUninstallConfirm(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		f.renderClosedLocked(w)
		return
	}
	f.ensureDetectedLocked(r.Context())
	if f.step != stepUninstallConfirm {
		f.renderLocked(w)
		return
	}
	if err := f.system.UninstallAll(r.Context(), true); err != nil {
		f.step = stepExisting
		f.retryArmed = false
		f.message = "Open Print Room could not be removed: " + err.Error()
		f.system.Log(f.message)
		f.renderLocked(w)
		return
	}
	f.step = stepRemoved
	f.retryArmed = false
	f.message = ""
	f.system.Log("Open Print Room removed")
	f.renderLocked(w)
}

func (f *setupFlow) handleClose(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	f.mu.Lock()
	first := !f.closed
	f.closed = true
	f.step = stepClosed
	f.renderClosedLocked(w)
	f.mu.Unlock()
	if first {
		f.closeOnce.Do(func() {
			close(f.closedCh)
		})
	}
}

func (f *setupFlow) renderLocked(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, f.pageLocked())
}

func (f *setupFlow) renderClosedLocked(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, setupPageStart("Setup is closed")+
		"<h1>Setup is closed</h1>\n"+
		"<p>You can close this page.</p>\n"+
		setupPageEnd)
}

func setupPageStart(title string) string {
	return "<!DOCTYPE html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n<title>" +
		html.EscapeString(title) +
		"</title>\n</head>\n<body>\n"
}

const setupPageEnd = "</body>\n</html>\n"

func (f *setupFlow) messageHTML() string {
	if f.message == "" {
		return ""
	}
	return "<p class=\"message\">" + html.EscapeString(f.message) + "</p>\n"
}

func (f *setupFlow) pageLocked() string {
	switch f.step {
	case stepPair:
		return f.stepPairPage()
	case stepPrinter:
		return f.stepPrinterPage()
	case stepInstallError:
		return f.stepInstallErrorPage()
	case stepInstalled:
		return f.stepInstalledPage()
	case stepTestError:
		return f.stepTestErrorPage()
	case stepDone:
		return f.stepDonePage()
	case stepExisting:
		return f.stepExistingPage()
	case stepRepaired:
		return f.stepRepairedPage()
	case stepUninstallConfirm:
		return f.stepUninstallConfirmPage()
	case stepRemoved:
		return f.stepRemovedPage()
	case stepClosed:
		return setupPageStart("Setup is closed") +
			"<h1>Setup is closed</h1>\n" +
			"<p>You can close this page.</p>\n" +
			setupPageEnd
	case stepCheckError:
		return setupPageStart("Open Print Room setup") +
			"<h1>Open Print Room setup</h1>\n" +
			f.messageHTML() +
			"<p>Refresh this page to try again.</p>\n" +
			setupPageEnd
	default:
		return setupPageStart("Open Print Room setup") +
			"<h1>Open Print Room setup</h1>\n" +
			"<p>Refresh this page to try again.</p>\n" +
			setupPageEnd
	}
}

func (f *setupFlow) stepPairPage() string {
	var b strings.Builder
	b.WriteString(setupPageStart("Open Print Room setup"))
	b.WriteString("<h1>Open Print Room setup</h1>\n")
	b.WriteString("<h2>Step 1 of 5: Connect to the service</h2>\n")
	b.WriteString(f.messageHTML())
	b.WriteString("<form method=\"post\" action=\"/step1\">\n")
	b.WriteString("<p><label>Service address <input type=\"text\" name=\"service\" value=\"" + html.EscapeString(f.serviceURL) + "\"></label></p>\n")
	b.WriteString("<p><label>Pairing code <input type=\"text\" name=\"code\" value=\"\"></label></p>\n")
	b.WriteString("<p><button type=\"submit\">Continue</button></p>\n")
	b.WriteString("</form>\n")
	b.WriteString(setupPageEnd)
	return b.String()
}

func (f *setupFlow) stepPrinterPage() string {
	var b strings.Builder
	b.WriteString(setupPageStart("Open Print Room setup"))
	b.WriteString("<h1>Open Print Room setup</h1>\n")
	b.WriteString("<h2>Step 2 of 5: Choose the printer</h2>\n")
	b.WriteString(f.messageHTML())
	b.WriteString("<p>Service: " + html.EscapeString(f.serviceURL) + "</p>\n")
	if f.printersErr != "" {
		b.WriteString("<p>" + html.EscapeString(f.printersErr) + "</p>\n")
		b.WriteString("<form method=\"post\" action=\"/rescan\"><p><button type=\"submit\">Check again</button></p></form>\n")
		b.WriteString("<form method=\"post\" action=\"/close\"><p><button type=\"submit\">Close</button></p></form>\n")
		b.WriteString(setupPageEnd)
		return b.String()
	}
	if len(f.printers) == 0 {
		b.WriteString("<p>No printers are installed on this computer.</p>\n")
		b.WriteString("<form method=\"post\" action=\"/rescan\"><p><button type=\"submit\">Check again</button></p></form>\n")
		b.WriteString("<form method=\"post\" action=\"/close\"><p><button type=\"submit\">Close</button></p></form>\n")
		b.WriteString(setupPageEnd)
		return b.String()
	}
	b.WriteString("<form method=\"post\" action=\"/step2\">\n")
	b.WriteString("<p><label>Printer installed on this computer <select name=\"queue\">\n")
	for _, printer := range f.printers {
		selected := ""
		if printer == f.queue {
			selected = " selected"
		}
		b.WriteString("<option value=\"" + html.EscapeString(printer) + "\"" + selected + ">" + html.EscapeString(printer) + "</option>\n")
	}
	b.WriteString("</select></label></p>\n")
	b.WriteString("<p><label>Name for this printer <input type=\"text\" name=\"name\" value=\"" + html.EscapeString(f.printerName) + "\"></label></p>\n")
	checked := ""
	if f.color {
		checked = " checked"
	}
	b.WriteString("<p><label><input type=\"checkbox\" name=\"color\" value=\"yes\"" + checked + "> This printer prints color</label></p>\n")
	b.WriteString("<p><button type=\"submit\">Pair and install</button></p>\n")
	b.WriteString("</form>\n")
	b.WriteString("<form method=\"post\" action=\"/rescan\"><p><button type=\"submit\">Check again</button></p></form>\n")
	b.WriteString("<form method=\"post\" action=\"/close\"><p><button type=\"submit\">Close</button></p></form>\n")
	b.WriteString(setupPageEnd)
	return b.String()
}

func (f *setupFlow) stepInstalledPage() string {
	var b strings.Builder
	b.WriteString(setupPageStart("Open Print Room setup"))
	b.WriteString("<h1>Open Print Room setup</h1>\n")
	b.WriteString("<h2>Step 3 of 5: Install Open Print Room</h2>\n")
	b.WriteString(f.messageHTML())
	b.WriteString("<p>Installed. Open Print Room is installed and running as a Windows service.</p>\n")
	b.WriteString("<p>Printer: " + html.EscapeString(f.printerName) + "</p>\n")
	b.WriteString("<form method=\"post\" action=\"/step4\"><p><button type=\"submit\">Print a test page</button></p></form>\n")
	b.WriteString(setupPageEnd)
	return b.String()
}

func (f *setupFlow) stepInstallErrorPage() string {
	var b strings.Builder
	b.WriteString(setupPageStart("Open Print Room setup"))
	b.WriteString("<h1>Open Print Room setup</h1>\n")
	b.WriteString("<h2>Step 3 of 5: Install Open Print Room</h2>\n")
	b.WriteString(f.messageHTML())
	if f.retryArmed {
		b.WriteString("<form method=\"post\" action=\"/step3\"><p><button type=\"submit\">Try again</button></p></form>\n")
	} else {
		b.WriteString("<p>Refresh this page to try again.</p>\n")
	}
	b.WriteString(setupPageEnd)
	return b.String()
}

func (f *setupFlow) stepTestErrorPage() string {
	var b strings.Builder
	b.WriteString(setupPageStart("Open Print Room setup"))
	b.WriteString("<h1>Open Print Room setup</h1>\n")
	b.WriteString("<h2>Step 4 of 5: Print a test page</h2>\n")
	b.WriteString(f.messageHTML())
	if f.retryArmed {
		b.WriteString("<form method=\"post\" action=\"/step4\"><p><button type=\"submit\">Try the test page again</button></p></form>\n")
	} else {
		b.WriteString("<p>Refresh this page to try again.</p>\n")
	}
	b.WriteString(setupPageEnd)
	return b.String()
}

func (f *setupFlow) stepDonePage() string {
	var b strings.Builder
	b.WriteString(setupPageStart("Open Print Room setup"))
	b.WriteString("<h1>Open Print Room setup</h1>\n")
	b.WriteString("<h2>Step 5 of 5: Done</h2>\n")
	b.WriteString("<p>Open Print Room is ready.</p>\n")
	b.WriteString("<p>Printer: " + html.EscapeString(f.printerName) + "</p>\n")
	service := html.EscapeString(f.serviceURL)
	b.WriteString("<p>To add the printer on a phone or PC, open <a href=\"" + service + "\">" + service + "</a>.</p>\n")
	b.WriteString("<form method=\"post\" action=\"/close\"><p><button type=\"submit\">Close</button></p></form>\n")
	b.WriteString(setupPageEnd)
	return b.String()
}

func (f *setupFlow) stepExistingPage() string {
	var b strings.Builder
	b.WriteString(setupPageStart("Open Print Room setup"))
	b.WriteString("<h1>Open Print Room setup</h1>\n")
	b.WriteString("<h2>Open Print Room is already installed</h2>\n")
	b.WriteString(f.messageHTML())
	if f.retryArmed {
		b.WriteString("<form method=\"post\" action=\"/repair\"><p><button type=\"submit\">Repair</button></p></form>\n")
	} else if f.message != "" {
		b.WriteString("<p>Refresh this page to try again.</p>\n")
	}
	b.WriteString("<form method=\"post\" action=\"/uninstall\"><p><button type=\"submit\">Uninstall</button></p></form>\n")
	b.WriteString("<form method=\"post\" action=\"/close\"><p><button type=\"submit\">Close</button></p></form>\n")
	b.WriteString(setupPageEnd)
	return b.String()
}

func (f *setupFlow) stepRepairedPage() string {
	var b strings.Builder
	b.WriteString(setupPageStart("Open Print Room setup"))
	b.WriteString("<h1>Open Print Room setup</h1>\n")
	b.WriteString("<h2>Repair finished</h2>\n")
	b.WriteString("<p>Open Print Room is installed and running as a Windows service.</p>\n")
	b.WriteString("<form method=\"post\" action=\"/uninstall\"><p><button type=\"submit\">Uninstall</button></p></form>\n")
	b.WriteString("<form method=\"post\" action=\"/close\"><p><button type=\"submit\">Close</button></p></form>\n")
	b.WriteString(setupPageEnd)
	return b.String()
}

func (f *setupFlow) stepUninstallConfirmPage() string {
	var b strings.Builder
	b.WriteString(setupPageStart("Open Print Room setup"))
	b.WriteString("<h1>Open Print Room setup</h1>\n")
	b.WriteString("<h2>Remove Open Print Room?</h2>\n")
	b.WriteString("<p>This removes the print-pc service, the program and all settings. This cannot be undone.</p>\n")
	b.WriteString("<form method=\"post\" action=\"/uninstall/confirm\"><p><button type=\"submit\">Uninstall</button></p></form>\n")
	b.WriteString("<form method=\"post\" action=\"/cancel\"><p><button type=\"submit\">Cancel</button></p></form>\n")
	b.WriteString(setupPageEnd)
	return b.String()
}

func (f *setupFlow) stepRemovedPage() string {
	var b strings.Builder
	b.WriteString(setupPageStart("Open Print Room setup"))
	b.WriteString("<h1>Open Print Room setup</h1>\n")
	b.WriteString("<h2>Open Print Room was removed</h2>\n")
	b.WriteString("<p>Open Print Room was removed from this computer.</p>\n")
	b.WriteString("<form method=\"post\" action=\"/close\"><p><button type=\"submit\">Close</button></p></form>\n")
	b.WriteString(setupPageEnd)
	return b.String()
}

// validSetupPrinterName applies the service's printer name rules on the page
// before the pairing exchange is sent: letters, digits, space and -_.()/&, at
// most 60 characters, no leading or trailing space and no combining marks.
func validSetupPrinterName(name string) bool {
	if name == "" || strings.TrimSpace(name) != name {
		return false
	}
	if utf8.RuneCountInString(name) > maxSetupPrinterNameLength {
		return false
	}
	for _, r := range name {
		if unicode.In(r, unicode.Mn, unicode.Mc, unicode.Me) {
			return false
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' {
			continue
		}
		switch r {
		case '-', '_', '.', '(', ')', '/', '&':
			continue
		}
		return false
	}
	return true
}

func allSetupDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// isSetupExecutable reports whether the executable name is the setup program,
// including a browser-renamed download such as OpenPrintRoom-Setup (1).exe.
func isSetupExecutable(path string) bool {
	base := path
	if i := strings.LastIndexAny(base, `/\`); i >= 0 {
		base = base[i+1:]
	}
	base = strings.ToLower(base)
	if !strings.HasSuffix(base, ".exe") {
		return false
	}
	name := strings.TrimSuffix(base, ".exe")
	for {
		trimmed := strings.TrimRight(name, " ")
		open := strings.LastIndex(trimmed, " (")
		if open > 0 && strings.HasSuffix(trimmed, ")") {
			inner := trimmed[open+2 : len(trimmed)-1]
			if allSetupDigits(inner) {
				name = trimmed[:open]
				continue
			}
		}
		name = trimmed
		break
	}
	return name == "openprintroom-setup"
}

func setupModeSelected(explicitSetup, install, uninstall, uninstallAll, pair bool, exe string) bool {
	if explicitSetup {
		return true
	}
	if install || uninstall || uninstallAll || pair {
		return false
	}
	return isSetupExecutable(exe)
}

// setupServeOptions lets tests drive the idle timer with a fake clock and
// tick channel.
type setupServeOptions struct {
	tick         func(time.Duration) <-chan time.Time
	tickInterval time.Duration
}

// serveSetup serves the setup page and closes the listener when the idle
// timer expires, the context is cancelled or the server fails.
func serveSetup(ctx context.Context, listener net.Listener, flow *setupFlow, opts setupServeOptions) error {
	tick := opts.tick
	if tick == nil {
		tick = time.After
	}
	interval := opts.tickInterval
	if interval <= 0 {
		interval = setupIdleCheckInterval
	}
	server := &http.Server{
		Handler:           flow.handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	serveErr := make(chan error, 1)
	go func() {
		err := server.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()
	var runErr error
	stopped := false
	for !stopped {
		select {
		case <-ctx.Done():
			stopped = true
		case err := <-serveErr:
			runErr = err
			stopped = true
		case <-tick(interval):
			if flow.idle.expired() {
				flow.system.Log("setup page closed after inactivity")
				stopped = true
			}
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = server.Shutdown(shutdownCtx)
	cancel()
	_ = listener.Close()
	return runErr
}

// setupRunOptions lets tests replace the system, the browser start, the
// clock and the handover folder.
type setupRunOptions struct {
	system       setupSystem
	configPath   string
	lockName     string
	idleTimeout  time.Duration
	tickInterval time.Duration
	now          func() time.Time
	tick         func(time.Duration) <-chan time.Time
	openBrowser  func(handoverPath string) error
	handoverRoot string
}

// runSetupPage opens the local setup page on 127.0.0.1, hands the one-time
// opening address to the signed-in user through a private shortcut file,
// starts the browser through the desktop shell, and ends when the page is
// closed, the idle timer expires or the context is cancelled.
func runSetupPage(ctx context.Context, opts setupRunOptions) error {
	if opts.system == nil {
		return errors.New("setup has no system to change")
	}
	lockName := opts.lockName
	if lockName == "" {
		lockName = defaultSetupLockName
	}
	release, err := acquireSetupLock(lockName)
	if err != nil {
		return err
	}
	defer release()
	configPath := opts.configPath
	if configPath == "" {
		configPath = defaultConfigPath()
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return errors.New("cannot open the local setup page")
	}
	origin := "http://" + listener.Addr().String()
	auth, err := newSetupAuth()
	if err != nil {
		_ = listener.Close()
		return err
	}
	handoverRoot := opts.handoverRoot
	if handoverRoot == "" {
		dir, dirErr := setupHandoverDir()
		if dirErr != nil {
			_ = listener.Close()
			return dirErr
		}
		handoverRoot = dir
	}
	handoverPath, err := writeSetupHandover(origin+"/?s="+auth.openingSecret(), handoverRoot)
	if err != nil {
		_ = listener.Close()
		return err
	}
	defer removeSetupHandover(handoverPath)
	idleTimeout := opts.idleTimeout
	if idleTimeout <= 0 {
		idleTimeout = setupIdleTimeout
	}
	flow := newSetupFlow(opts.system, configPath, origin, auth, opts.now, idleTimeout)
	flow.removeHandover = func() {
		removeSetupHandover(handoverPath)
	}
	serveCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- serveSetup(serveCtx, listener, flow, setupServeOptions{
			tick:         opts.tick,
			tickInterval: opts.tickInterval,
		})
	}()
	opts.system.Log("setup page opened")
	openBrowser := opts.openBrowser
	if openBrowser == nil {
		openBrowser = openSetupBrowser
	}
	if err := openBrowser(handoverPath); err != nil {
		cancel()
		<-serveDone
		return fmt.Errorf("cannot open the browser: %w", err)
	}
	select {
	case <-flow.closedCh:
		cancel()
		<-serveDone
		return nil
	case err := <-serveDone:
		return err
	case <-ctx.Done():
		cancel()
		<-serveDone
		return ctx.Err()
	}
}

// writeSetupHandover writes the opening address into a private Internet
// shortcut file inside root, readable only by the signed-in user, SYSTEM and
// Administrators. The address is never on a command line.
func writeSetupHandover(openingURL, root string) (string, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", errors.New("cannot create the setup handover folder")
	}
	if err := secureSetupHandoverDir(root); err != nil {
		return "", err
	}
	path := filepath.Join(root, setupHandoverFileName)
	_ = os.Remove(path)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", errors.New("cannot write the setup handover file")
	}
	content := "[InternetShortcut]\r\nURL=" + openingURL + "\r\n"
	_, writeErr := io.WriteString(file, content)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(path)
		return "", errors.New("cannot write the setup handover file")
	}
	if err := secureSetupHandoverFile(path); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

func removeSetupHandover(path string) {
	if path == "" {
		return
	}
	_ = os.Remove(path)
}

func sanitizeSetupLockName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "setup"
	}
	return b.String()
}

// testPagePDF builds the one-page test page the setup page prints.
func testPagePDF() []byte {
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offsets := make([]int, 6)
	offsets[1] = b.Len()
	b.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")
	offsets[2] = b.Len()
	b.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n")
	offsets[3] = b.Len()
	b.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>\nendobj\n")
	offsets[4] = b.Len()
	b.WriteString("4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n")
	offsets[5] = b.Len()
	stream := "BT /F1 24 Tf 72 760 Td (Open Print Room test page) Tj ET\n"
	fmt.Fprintf(&b, "5 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(stream), stream)
	xref := b.Len()
	b.WriteString("xref\n0 6\n0000000000 65535 f \n")
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(&b, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&b, "trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)
	return b.Bytes()
}
