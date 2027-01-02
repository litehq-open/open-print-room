package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/litehq-open/open-print-room/internal/ipp"
	"github.com/litehq-open/open-print-room/internal/protocol"
)

func TestPairingCodeSingleUseAndTokenHashStored(t *testing.T) {
	env := newTestEnv(t, nil)
	code, _, err := env.svc.issuePairing("", "desk")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(pairRequest{Code: code, Version: "1.0.0", Queue: "Desk", PrinterName: "Desk"})
	request := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/print-pc/v1/pair", bytes.NewReader(body))
		r.RemoteAddr = "192.0.2.1:1234"
		w := httptest.NewRecorder()
		env.svc.handlePair(w, r)
		return w
	}
	first := request()
	if first.Code != http.StatusOK {
		t.Fatalf("first exchange status %d", first.Code)
	}
	var out pairResponse
	if err := json.Unmarshal(first.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Token == "" || out.PrintPCID == "" {
		t.Fatal("pair response omitted credentials")
	}
	stored, err := os.ReadFile(filepath.Join(env.dir, "print_pcs.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stored), out.Token) || !strings.Contains(string(stored), hashPairCode(out.Token)) {
		t.Fatal("stored print PC token is not hash-only")
	}
	second := request()
	if second.Code != http.StatusNotFound {
		t.Fatalf("second exchange status %d", second.Code)
	}
}

func TestPairingPrinterNameRules(t *testing.T) {
	accepted := []string{
		"Desk",
		"Front desk",
		"Front office color",
		"Café",
		"2nd floor",
		"Front-Desk_1.0 (2)/&",
		strings.Repeat("a", 60),
	}
	for i, name := range accepted {
		t.Run("accept_"+strconv.Itoa(i), func(t *testing.T) {
			env := newTestEnv(t, nil)
			code, _, err := env.svc.issuePairing("", "desk")
			if err != nil {
				t.Fatal(err)
			}
			w := pairExchangeNamed(t, env, code, "192.0.2.50:1", name)
			if w.Code != http.StatusOK {
				t.Fatalf("pairing name %q status = %d, want 200 (body %s)", name, w.Code, w.Body.String())
			}
			var out pairResponse
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatalf("pairing name %q response is not JSON: %v", name, err)
			}
			if out.PrinterName != name {
				t.Errorf("pairing name %q response printer_name = %q", name, out.PrinterName)
			}
		})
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
	for i, name := range refused {
		t.Run("refuse_"+strconv.Itoa(i), func(t *testing.T) {
			env := newTestEnv(t, nil)
			code, _, err := env.svc.issuePairing("", "desk")
			if err != nil {
				t.Fatal(err)
			}
			w := pairExchangeNamed(t, env, code, "192.0.2.51:1", name)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("pairing name %q status = %d, want 400 (body %s)", name, w.Code, w.Body.String())
			}
			if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("pairing name %q Content-Type = %q, want application/json", name, ct)
			}
			apiErr := decodeAPIError(t, w.Body.Bytes())
			if apiErr.Error.Code != protocol.CodeBadRequest {
				t.Errorf("pairing name %q error code = %q, want %q", name, apiErr.Error.Code, protocol.CodeBadRequest)
			}
			if name == "" {
				if apiErr.Error.Message != "A printer name is required." {
					t.Errorf("empty pairing name message = %q, want the plain required error", apiErr.Error.Message)
				}
			} else {
				for _, want := range []string{
					"printer name was refused",
					"letters, digits, space and -_.()/&",
					"at most 60 characters",
				} {
					if !strings.Contains(apiErr.Error.Message, want) {
						t.Errorf("pairing name %q message = %q, want it to contain %q", name, apiErr.Error.Message, want)
					}
				}
			}
			env.svc.mu.Lock()
			paired := len(env.svc.pairedPrinters)
			printers := len(env.svc.printers)
			env.svc.mu.Unlock()
			if paired != 0 || printers != 3 {
				t.Errorf("pairing name %q created a printer: paired %d, printers %d", name, paired, printers)
			}
			retry := pairExchangeNamed(t, env, code, "192.0.2.51:2", "Recovered desk")
			if retry.Code != http.StatusOK {
				t.Fatalf("pairing name %q: code was not usable after the 400 (status %d, body %s)", name, retry.Code, retry.Body.String())
			}
		})
	}
}

func TestPairingRefusesDuplicateNewPrinterName(t *testing.T) {
	env := newTestEnv(t, nil)
	code, _, err := env.svc.issuePairing("", "new desk")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Front office", "fRoNt OfFiCe"} {
		w := pairExchangeNamed(t, env, code, "192.0.2.52:1", name)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("duplicate config printer name %q status = %d, want 400 (body %s)", name, w.Code, w.Body.String())
		}
		apiErr := decodeAPIError(t, w.Body.Bytes())
		if apiErr.Error.Code != protocol.CodeBadRequest || apiErr.Error.Message != "A printer with this name already exists." {
			t.Errorf("duplicate config printer name %q error = %+v", name, apiErr.Error)
		}
	}
	if w := pairExchangeNamed(t, env, code, "192.0.2.52:2", "Desk"); w.Code != http.StatusOK {
		t.Fatalf("code after duplicate refusals status = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	pairedCode, _, err := env.svc.issuePairing("", "second desk")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Desk", "DESK"} {
		w := pairExchangeNamed(t, env, pairedCode, "192.0.2.52:3", name)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("duplicate paired printer name %q status = %d, want 400 (body %s)", name, w.Code, w.Body.String())
		}
		apiErr := decodeAPIError(t, w.Body.Bytes())
		if apiErr.Error.Message != "A printer with this name already exists." {
			t.Errorf("duplicate paired printer name %q message = %q", name, apiErr.Error.Message)
		}
	}
	if w := pairExchangeNamed(t, env, pairedCode, "192.0.2.52:4", "Desk 2"); w.Code != http.StatusOK {
		t.Fatalf("code after paired duplicate refusals status = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	existingCode, _, err := env.svc.issuePairing("harbour-front", "front")
	if err != nil {
		t.Fatal(err)
	}
	w := pairExchangeNamed(t, env, existingCode, "192.0.2.52:5", "Desk 2")
	if w.Code != http.StatusOK {
		t.Fatalf("pairing an existing printer with a duplicate name status = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	var out pairResponse
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.PrinterID != "harbour-front" || out.PrinterName != "Front office" {
		t.Errorf("existing printer pairing = %+v, want harbour-front / Front office", out)
	}
}

func TestPairingQueueTooLongIsNotANameError(t *testing.T) {
	env := newTestEnv(t, nil)
	code, _, err := env.svc.issuePairing("", "desk")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(pairRequest{Code: code, Version: "1.0.0", Queue: strings.Repeat("q", 121), PrinterName: "Desk"})
	r := httptest.NewRequest(http.MethodPost, "/print-pc/v1/pair", bytes.NewReader(body))
	r.RemoteAddr = "192.0.2.53:1"
	w := httptest.NewRecorder()
	env.svc.handlePair(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("long queue status = %d, want 400 (body %s)", w.Code, w.Body.String())
	}
	apiErr := decodeAPIError(t, w.Body.Bytes())
	if apiErr.Error.Message != "The printer queue name is too long." {
		t.Errorf("long queue message = %q, want the plain queue error", apiErr.Error.Message)
	}
	if retry := pairExchangeNamed(t, env, code, "192.0.2.53:2", "Desk"); retry.Code != http.StatusOK {
		t.Fatalf("code after long queue status = %d, want 200 (body %s)", retry.Code, retry.Body.String())
	}
}

func TestPairingFormatNormalizationAndRateReservation(t *testing.T) {
	code, err := randomPairCode()
	if err != nil {
		t.Fatal(err)
	}
	if len(code) != 10 || strings.ContainsAny(code, "01ILO") {
		t.Fatalf("generated pairing code %q has wrong format", code)
	}
	if got, ok := normalizePairCode(strings.ToLower(code[:5]) + " - " + strings.ToLower(code[5:])); !ok || got != code {
		t.Fatalf("normalized code = %q, %v; want %q", got, ok, code)
	}
	if _, ok := normalizePairCode("00000-00000"); ok {
		t.Fatal("invalid pairing characters were accepted")
	}
	env := newTestEnv(t, nil)
	var wg sync.WaitGroup
	statuses := make(chan int, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodPost, "/print-pc/v1/pair", strings.NewReader(`{"code":"bad"}`))
			r.RemoteAddr = "192.0.2.45:1234"
			w := httptest.NewRecorder()
			env.svc.handlePair(w, r)
			statuses <- w.Code
		}()
	}
	wg.Wait()
	close(statuses)
	notFound, limited := 0, 0
	for status := range statuses {
		if status == http.StatusNotFound {
			notFound++
		}
		if status == http.StatusTooManyRequests {
			limited++
		}
	}
	if notFound != pairingRateLimit || limited != 10 {
		t.Fatalf("concurrent statuses: not-found=%d limited=%d", notFound, limited)
	}
	env.svc.mu.Lock()
	for i := 0; i < pairingFailureIPs+20; i++ {
		env.svc.reservePairAttemptLocked("198.51.100."+strconv.Itoa(i), env.svc.now())
	}
	if len(env.svc.pairFailures) > pairingFailureIPs {
		t.Fatalf("pair failure map grew to %d", len(env.svc.pairFailures))
	}
	env.svc.reservePairAttemptLocked("203.0.113.8", env.svc.now().Add(2*time.Minute))
	if len(env.svc.pairFailures) != 1 {
		t.Fatalf("expired IP entries were not pruned: %d", len(env.svc.pairFailures))
	}
	env.svc.mu.Unlock()
	validEnv := newTestEnv(t, nil)
	validCode, _, err := validEnv.svc.issuePairing("harbour-front", "front")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < pairingRateLimit-1; i++ {
		r := httptest.NewRequest(http.MethodPost, "/print-pc/v1/pair", strings.NewReader(`{"code":"bad"}`))
		r.RemoteAddr = "192.0.2.46:1234"
		w := httptest.NewRecorder()
		validEnv.svc.handlePair(w, r)
		if w.Code != http.StatusNotFound {
			t.Fatalf("invalid attempt %d status %d", i, w.Code)
		}
	}
	if w := pairExchange(t, validEnv, validCode, "192.0.2.46:1235"); w.Code != http.StatusOK {
		t.Fatalf("valid tenth reserved attempt was blocked: %d", w.Code)
	}
}

func TestUniqueGeneratedIDsSkipCollisions(t *testing.T) {
	candidates := []string{"deadbeef00000000", "0102030400000000"}
	next := func() (string, error) {
		v := candidates[0]
		candidates = candidates[1:]
		return v, nil
	}
	used := map[string]bool{"pc-deadbeef": true}
	id, err := uniqueGeneratedID("pc-", func(id string) bool { return used[id] }, next)
	if err != nil || id != "pc-01020304" {
		t.Fatalf("print PC id = %q, %v", id, err)
	}
	candidates = []string{"cafebabe00000000", "1111111100000000"}
	used = map[string]bool{"printer-cafebabe": true}
	id, err = uniqueGeneratedID("printer-", func(id string) bool { return used[id] }, next)
	if err != nil || id != "printer-11111111" {
		t.Fatalf("printer id = %q, %v", id, err)
	}
}

func TestUniqueGeneratedIDsSkipConfigAndPairedIDs(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.PrintPCs = append(cfg.PrintPCs, PrintPCConfig{ID: "pc-aaaaaaaa", Printer: "harbour-front", TokenSHA256: protocol.HashToken("extra-config-pc-token")})
		cfg.Printers = append(cfg.Printers, protocol.Printer{ID: "printer-aaaaaaaa", Name: "Config printer", Paper: []string{"A4"}})
	})
	env.svc.mu.Lock()
	defer env.svc.mu.Unlock()
	env.svc.printPCs = append(env.svc.printPCs, PrintPCConfig{ID: "pc-bbbbbbbb", Printer: "harbour-front", Paired: true})
	env.svc.pairedPrinterIDs["printer-bbbbbbbb"] = true
	env.svc.printersByID["printer-bbbbbbbb"] = protocol.Printer{ID: "printer-bbbbbbbb", Name: "Paired printer", Paper: []string{"A4"}}
	seq := []string{"aaaaaaaa0000", "bbbbbbbb0000", "cccccccc0000"}
	env.svc.newIDSecret = func() (string, error) {
		v := seq[0]
		seq = seq[1:]
		return v, nil
	}
	id, err := env.svc.uniquePrintPCIDLocked()
	if err != nil || id != "pc-cccccccc" {
		t.Fatalf("print PC id = %q, %v; want pc-cccccccc", id, err)
	}
	seq = []string{"aaaaaaaa0000", "bbbbbbbb0000", "dddddddd0000"}
	id, err = env.svc.uniquePrinterIDLocked()
	if err != nil || id != "printer-dddddddd" {
		t.Fatalf("printer id = %q, %v; want printer-dddddddd", id, err)
	}
}

func TestPairingSaveFailuresLeaveCodeRetryable(t *testing.T) {
	t.Run("new printer is removed when print computer write fails", func(t *testing.T) {
		env := newTestEnv(t, nil)
		code, _, err := env.svc.issuePairing("", "new desk")
		if err != nil {
			t.Fatal(err)
		}
		env.svc.savePrintPCsHook = func() error { return errors.New("injected save failure") }
		w := pairExchange(t, env, code, "192.0.2.69:1")
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status %d", w.Code)
		}
		env.svc.mu.Lock()
		defer env.svc.mu.Unlock()
		if len(env.svc.printers) != 3 || len(env.svc.printersByID) != 3 {
			t.Fatalf("printer remained after failed pairing: %d / %d", len(env.svc.printers), len(env.svc.printersByID))
		}
	})
	t.Run("print computer write fails", func(t *testing.T) {
		env := newTestEnv(t, nil)
		code, _, err := env.svc.issuePairing("harbour-front", "front")
		if err != nil {
			t.Fatal(err)
		}
		env.svc.savePrintPCsHook = func() error { return errors.New("injected save failure") }
		w := pairExchange(t, env, code, "192.0.2.70:1")
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status %d", w.Code)
		}
		rows, err := readPairings(env.dir)
		if err != nil || rows[0].Used {
			t.Fatalf("pairing after failed PC save = %+v, %v", rows, err)
		}
		env.svc.savePrintPCsHook = nil
		if retry := pairExchange(t, env, code, "192.0.2.70:2"); retry.Code != http.StatusOK {
			t.Fatalf("retry status %d", retry.Code)
		}
	})
	t.Run("atomic commit write fails", func(t *testing.T) {
		env := newTestEnv(t, nil)
		firstCode, _, err := env.svc.issuePairing("harbour-front", "front")
		if err != nil {
			t.Fatal(err)
		}
		if w := pairExchange(t, env, firstCode, "192.0.2.70:0"); w.Code != http.StatusOK {
			t.Fatalf("first pair status %d", w.Code)
		}
		code, _, err := env.svc.issuePairing("", "new desk")
		if err != nil {
			t.Fatal(err)
		}
		env.svc.savePrintPCsHook = func() error { return errors.New("injected commit failure") }
		w := pairExchange(t, env, code, "192.0.2.71:1")
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status %d", w.Code)
		}
		var store printPCStore
		data, err := os.ReadFile(filepath.Join(env.dir, "print_pcs.json"))
		if err != nil || json.Unmarshal(data, &store) != nil {
			t.Fatalf("read PC store: %v %s", err, data)
		}
		if len(store.PrintPCs) != 1 || !store.PrintPCs[0].Paired {
			t.Fatalf("PC store after failed commit = %+v, want only the first paired computer", store.PrintPCs)
		}
		if len(store.PairedPrinters) != 0 {
			t.Fatalf("paired printers on disk after failed commit = %d, want 0", len(store.PairedPrinters))
		}
		for _, used := range store.UsedCodes {
			if used.Hash == hashPairCode(code) {
				t.Fatal("failed code was marked used on disk")
			}
		}
		env.svc.mu.Lock()
		if len(env.svc.printPCs) != 3 {
			t.Fatalf("in-memory PC count %d, want 3", len(env.svc.printPCs))
		}
		if len(env.svc.printers) != 3 || len(env.svc.printersByID) != 3 {
			t.Fatalf("printer remained in memory after failed commit: %d / %d", len(env.svc.printers), len(env.svc.printersByID))
		}
		if len(env.svc.pairedPrinters) != 0 {
			t.Fatalf("paired printer records in memory = %d, want 0", len(env.svc.pairedPrinters))
		}
		env.svc.mu.Unlock()
		restarted, err := NewService(env.cfg, log.New(io.Discard, "", 0))
		if err != nil {
			t.Fatal(err)
		}
		restarted.mu.Lock()
		if len(restarted.printPCs) != 3 || len(restarted.printers) != 3 || len(restarted.pairedPrinters) != 0 {
			t.Fatalf("restart after failed commit: pcs=%d printers=%d paired=%d", len(restarted.printPCs), len(restarted.printers), len(restarted.pairedPrinters))
		}
		for _, row := range restarted.pairings {
			if row.Hash == hashPairCode(code) && row.Used {
				t.Fatal("failed code marked used after restart")
			}
		}
		restarted.mu.Unlock()
		restarted.Close()
		env.svc.savePrintPCsHook = nil
		if retry := pairExchange(t, env, code, "192.0.2.71:2"); retry.Code != http.StatusOK {
			t.Fatalf("retry status %d", retry.Code)
		}
		restarted, err = NewService(env.cfg, log.New(io.Discard, "", 0))
		if err != nil {
			t.Fatal(err)
		}
		restarted.mu.Lock()
		if len(restarted.printPCs) != 4 || len(restarted.pairedPrinters) != 1 {
			t.Fatalf("restart after retry: pcs=%d paired=%d", len(restarted.printPCs), len(restarted.pairedPrinters))
		}
		for _, row := range restarted.pairings {
			if row.Hash == hashPairCode(code) && !row.Used {
				t.Fatal("committed code usable after restart")
			}
		}
		restarted.mu.Unlock()
		restarted.Close()
	})
}

func TestPairingRestartPreservesUsedStateAndExpiry(t *testing.T) {
	env := newTestEnv(t, nil)
	used, _, err := env.svc.issuePairing("harbour-front", "front")
	if err != nil {
		t.Fatal(err)
	}
	unused, expiry, err := env.svc.issuePairing("harbour-copy", "copy")
	if err != nil {
		t.Fatal(err)
	}
	if w := pairExchange(t, env, used, "192.0.2.72:1"); w.Code != http.StatusOK {
		t.Fatalf("exchange status %d", w.Code)
	}
	restarted, err := NewService(env.cfg, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	restarted.mu.Lock()
	defer restarted.mu.Unlock()
	usedFound, unusedFound := false, false
	for _, row := range restarted.pairings {
		if row.Hash == hashPairCode(used) {
			usedFound = true
			if !row.Used {
				t.Error("used pairing became usable after restart")
			}
		}
		if row.Hash == hashPairCode(unused) {
			unusedFound = true
			if row.Used || !row.Expires.Equal(expiry) {
				t.Errorf("unused pairing changed after restart: %+v", row)
			}
		}
	}
	if !usedFound || !unusedFound {
		t.Fatalf("restart lost records: used=%v unused=%v", usedFound, unusedFound)
	}
}

func TestConsumedCodeHashTakesPrecedenceOverPairingFile(t *testing.T) {
	env := newTestEnv(t, nil)
	code, _, err := env.svc.issuePairing("harbour-front", "front")
	if err != nil {
		t.Fatal(err)
	}
	if w := pairExchange(t, env, code, "192.0.2.73:1"); w.Code != http.StatusOK {
		t.Fatalf("pair status %d", w.Code)
	}
	rows, err := readPairings(env.dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := range rows {
		if rows[i].Hash == hashPairCode(code) {
			rows[i].Used = false
		}
	}
	data, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.dir, "pairing.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	restarted, err := NewService(env.cfg, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	body, _ := json.Marshal(pairRequest{Code: code, Version: "1.0.0", Queue: "Desk", PrinterName: "Desk"})
	r := httptest.NewRequest(http.MethodPost, "/print-pc/v1/pair", bytes.NewReader(body))
	r.RemoteAddr = "192.0.2.73:2"
	w := httptest.NewRecorder()
	restarted.handlePair(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("reused code after restart status %d, want 404", w.Code)
	}
	restarted.mu.Lock()
	used := false
	for _, row := range restarted.pairings {
		if row.Hash == hashPairCode(code) {
			used = row.Used
		}
	}
	restarted.mu.Unlock()
	if !used {
		t.Fatal("consumed hash was not marked used on load")
	}
}

func TestAdminPairAndWithdrawRequireSessionAndCSRF(t *testing.T) {
	env := newTestEnv(t, nil)
	resp, _ := env.doForm(http.MethodPost, "/admin/print-pcs/pair", "", url.Values{"csrf": {"x"}, "label": {"<b>desk</b>"}})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated create status %d", resp.StatusCode)
	}
	cookie, csrf := env.adminLogin()
	resp, _ = env.doForm(http.MethodPost, "/admin/print-pcs/pair", cookie, url.Values{"csrf": {"bad"}, "label": {"<b>desk</b>"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad CSRF create status %d", resp.StatusCode)
	}
	resp, body := env.doForm(http.MethodPost, "/admin/print-pcs/pair", cookie, url.Values{"csrf": {csrf}, "label": {"<b>desk</b>"}})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("pair create status %d: %s", resp.StatusCode, body)
	}
	code := extractPairCode(t, body)
	// A paired printer name may contain & and parentheses; the admin page
	// must still escape it. Characters like < and > are refused at pairing.
	const pairedName = `Desk & (front)`
	w := pairExchangeNamed(t, env, code, "192.0.2.80:1", pairedName)
	if w.Code != http.StatusOK {
		t.Fatalf("pair exchange status %d", w.Code)
	}
	var paired pairResponse
	if json.Unmarshal(w.Body.Bytes(), &paired) != nil {
		t.Fatal("invalid pair response")
	}
	// The printer name and admin label are both rendered as text.
	env.svc.mu.Lock()
	env.svc.printPCs[len(env.svc.printPCs)-1].Label = `<img src=x>`
	env.svc.mu.Unlock()
	resp, body = env.do(http.MethodGet, "/admin", cookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK || strings.Contains(string(body), "<img src=x>") || !strings.Contains(string(body), "&lt;img src=x&gt;") || strings.Contains(string(body), pairedName) || !strings.Contains(string(body), "Desk &amp; (front)") {
		t.Fatalf("admin did not escape paired label and printer name: %s", body)
	}
	line := adminLineFor(string(body), paired.PrintPCID)
	if !strings.Contains(line, "Desk &amp; (front)") || !strings.Contains(line, "&lt;img src=x&gt;") {
		t.Fatalf("admin print computer line missing printer name or label: %s", line)
	}
	if !strings.Contains(line, "Waiting print jobs of this printer are cancelled.") {
		t.Fatalf("admin print computer line missing the withdraw note: %s", line)
	}
	path := "/admin/print-pcs/" + paired.PrintPCID + "/withdraw"
	resp, _ = env.doForm(http.MethodPost, path, "", url.Values{"csrf": {"x"}})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated withdraw status %d", resp.StatusCode)
	}
	resp, _ = env.doForm(http.MethodPost, path, cookie, url.Values{"csrf": {"bad"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad CSRF withdraw status %d", resp.StatusCode)
	}
	resp, _ = env.doForm(http.MethodPost, path, cookie, url.Values{"csrf": {csrf}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("withdraw status %d", resp.StatusCode)
	}
	resp, _ = env.do(http.MethodPost, "/print-pc/v1/claim", "", map[string]string{"Authorization": "Bearer " + paired.Token}, strings.NewReader(`{"print_pc":"`+paired.PrintPCID+`","wait_seconds":0}`), "application/json")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("withdrawn token status %d", resp.StatusCode)
	}
}

func TestWithdrawRevokesConcurrentAuthenticatedRequests(t *testing.T) {
	env := newTestEnv(t, nil)
	code, _, err := env.svc.issuePairing("harbour-front", "front")
	if err != nil {
		t.Fatal(err)
	}
	w := pairExchange(t, env, code, "192.0.2.90:1")
	var paired pairResponse
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &paired) != nil {
		t.Fatalf("pairing failed: %d", w.Code)
	}
	cookie, csrf := env.adminLogin()
	path := "/admin/print-pcs/" + paired.PrintPCID + "/withdraw"
	start := make(chan struct{})
	var wg sync.WaitGroup
	statuses := make(chan int, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		resp, _ := env.doForm(http.MethodPost, path, cookie, url.Values{"csrf": {csrf}})
		statuses <- resp.StatusCode
	}()
	go func() {
		defer wg.Done()
		<-start
		resp, _ := env.do(http.MethodPost, "/print-pc/v1/claim", "", map[string]string{"Authorization": "Bearer " + paired.Token}, strings.NewReader(`{"print_pc":"`+paired.PrintPCID+`","wait_seconds":0}`), "application/json")
		statuses <- resp.StatusCode
	}()
	close(start)
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if status != http.StatusSeeOther && status != http.StatusNoContent && status != http.StatusUnauthorized {
			t.Errorf("concurrent request status %d", status)
		}
	}
	resp, _ := env.do(http.MethodPost, "/print-pc/v1/claim", "", map[string]string{"Authorization": "Bearer " + paired.Token}, strings.NewReader(`{"print_pc":"`+paired.PrintPCID+`","wait_seconds":0}`), "application/json")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("request after withdrawal status %d", resp.StatusCode)
	}
}

func TestWithdrawStopsWaitingJobsFromBeingOfferedAgain(t *testing.T) {
	env := newTestEnv(t, nil)
	code, _, err := env.svc.issuePairing("harbour-front", "front")
	if err != nil {
		t.Fatal(err)
	}
	w := pairExchange(t, env, code, "192.0.2.91:1")
	var paired pairResponse
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &paired) != nil {
		t.Fatalf("pairing failed: %d", w.Code)
	}
	when := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	env.svc.now = func() time.Time { return when }
	env.printAt(t, "member-002", when, 1, 2, "true", "A4")
	env.uploadOK(env.memberCookieAt("member-001", when, "harbour-front"), uploadOpts{printer: "harbour-front", copies: "1", color: "true", paper: "A4", pdf: makeTestPDF(2)})
	claimed := env.claimOK(paired.Token, paired.PrintPCID)
	if claimed.JobID == "" {
		t.Fatal("paired print computer received no job")
	}
	cookie, csrf := env.adminLogin()
	resp, _ := env.doForm(http.MethodPost, "/admin/print-pcs/"+paired.PrintPCID+"/withdraw", cookie, url.Values{"csrf": {csrf}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("withdraw status %d", resp.StatusCode)
	}
	resp, body := env.do(http.MethodGet, "/admin", cookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Detail: printer removed") {
		t.Fatalf("queue did not show printer removed: %s", body)
	}
	resp, _, _ = env.claim(testPCFrontToken, "harbour-front-pc", 0)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("another PC received withdrawn job: %d", resp.StatusCode)
	}
	if jobs := env.jobsFor("member-001"); len(jobs) != 1 || jobs[0].State != protocol.StateFailed || jobs[0].Detail != "printer removed" {
		t.Fatalf("withdrawn job state = %+v", jobs)
	}
	printed := env.jobsFor("member-002")
	if len(printed) != 1 || printed[0].State != protocol.StatePrinted || printed[0].PagesPrinted != 2 {
		t.Fatalf("printed job changed during withdrawal: %+v", printed)
	}
}

func TestWithdrawLastPairedComputerRemovesPairedPrinter(t *testing.T) {
	for _, order := range [][]int{{0, 1}, {1, 0}} {
		env := newTestEnv(t, nil)
		code, _, err := env.svc.issuePairing("", "paired desk")
		if err != nil {
			t.Fatal(err)
		}
		w := pairExchange(t, env, code, "192.0.2.92:1")
		var first pairResponse
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &first) != nil {
			t.Fatalf("first pair status %d", w.Code)
		}
		code, _, err = env.svc.issuePairing(first.PrinterID, "paired desk")
		if err != nil {
			t.Fatal(err)
		}
		w = pairExchange(t, env, code, "192.0.2.92:2")
		var second pairResponse
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &second) != nil {
			t.Fatalf("second pair status %d", w.Code)
		}
		if second.PrinterID != first.PrinterID {
			t.Fatalf("second printer id = %q, want %q", second.PrinterID, first.PrinterID)
		}
		addressToken := env.ippNewAddress("member-001", first.PrinterID)
		cookie, csrf := env.adminLogin()
		pcs := []pairResponse{first, second}
		for _, which := range order {
			resp, _ := env.doForm(http.MethodPost, "/admin/print-pcs/"+pcs[which].PrintPCID+"/withdraw", cookie, url.Values{"csrf": {csrf}})
			if resp.StatusCode != http.StatusSeeOther {
				t.Fatalf("withdraw status %d", resp.StatusCode)
			}
			env.svc.mu.Lock()
			_, exists := env.svc.printersByID[first.PrinterID]
			pairedCount := len(env.svc.pairedPrinters)
			env.svc.mu.Unlock()
			if which == order[0] {
				if !exists || pairedCount != 1 {
					t.Fatal("paired printer removed while another paired computer remained")
				}
				restarted, err := NewService(env.cfg, log.New(io.Discard, "", 0))
				if err != nil {
					t.Fatal(err)
				}
				restarted.mu.Lock()
				_, restartExists := restarted.printersByID[first.PrinterID]
				restartPaired := restarted.pairedPrinterIDs[first.PrinterID]
				restarted.mu.Unlock()
				restarted.Close()
				if !restartExists || !restartPaired {
					t.Fatal("paired printer ownership was not durable after creator withdrawal")
				}
			} else {
				if exists || pairedCount != 0 {
					t.Fatal("paired printer remained after last computer was withdrawn")
				}
				_, _, ippResp := ippDo(t, env, addressToken, ippGetPrinterRequest(1))
				if ippResp.Status != ipp.StatusClientErrorNotAuthorized {
					t.Fatalf("address after printer removal status = 0x%04X, want 0x0403", uint16(ippResp.Status))
				}
				restarted, err := NewService(env.cfg, log.New(io.Discard, "", 0))
				if err != nil {
					t.Fatal(err)
				}
				restarted.mu.Lock()
				_, restartExists := restarted.printersByID[first.PrinterID]
				restartPairedCount := len(restarted.pairedPrinters)
				restarted.mu.Unlock()
				restarted.Close()
				if restartExists || restartPairedCount != 0 {
					t.Fatal("removed paired printer returned after restart")
				}
			}
		}
	}
	t.Run("config-file printer is never removed", func(t *testing.T) {
		env := newTestEnv(t, nil)
		code, _, err := env.svc.issuePairing("harbour-front", "front")
		if err != nil {
			t.Fatal(err)
		}
		w := pairExchange(t, env, code, "192.0.2.92:3")
		var paired pairResponse
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &paired) != nil {
			t.Fatalf("pair status %d", w.Code)
		}
		cookie, csrf := env.adminLogin()
		resp, _ := env.doForm(http.MethodPost, "/admin/print-pcs/"+paired.PrintPCID+"/withdraw", cookie, url.Values{"csrf": {csrf}})
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("withdraw status %d", resp.StatusCode)
		}
		env.svc.mu.Lock()
		_, exists := env.svc.printersByID["harbour-front"]
		env.svc.mu.Unlock()
		if !exists {
			t.Fatal("config-file printer was removed")
		}
		resp, _ = env.doForm(http.MethodPost, "/admin/print-pcs/harbour-front-pc/withdraw", cookie, url.Values{"csrf": {csrf}})
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("config-file PC withdrawal status %d", resp.StatusCode)
		}
		env.svc.mu.Lock()
		_, exists = env.svc.printersByID["harbour-front"]
		env.svc.mu.Unlock()
		if !exists {
			t.Fatal("config-file printer was removed after config PC withdrawal attempt")
		}
	})
}

func pcHeartbeat(t *testing.T, env *testEnv, token, pcID string) int {
	t.Helper()
	return heartbeatStatus(t, env, token, pcID, "1.0.0")
}

func heartbeatStatus(t *testing.T, env *testEnv, token, pcID, version string) int {
	t.Helper()
	body, _ := json.Marshal(protocol.HeartbeatRequest{PrintPC: pcID, Version: version})
	resp, _ := env.do(http.MethodPost, "/print-pc/v1/heartbeat", "", map[string]string{"Authorization": "Bearer " + token}, bytes.NewReader(body), "application/json")
	return resp.StatusCode
}

func TestWithdrawSaveFailures(t *testing.T) {
	t.Run("revocation save failure keeps token and waiting job", func(t *testing.T) {
		env := newTestEnv(t, nil)
		code, _, err := env.svc.issuePairing("harbour-front", "front")
		if err != nil {
			t.Fatal(err)
		}
		w := pairExchange(t, env, code, "192.0.2.93:1")
		var paired pairResponse
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &paired) != nil {
			t.Fatalf("pair status %d", w.Code)
		}
		when := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
		env.svc.now = func() time.Time { return when }
		env.uploadOK(env.memberCookieAt("member-001", when, "harbour-front"), uploadOpts{printer: "harbour-front", copies: "1", color: "true", paper: "A4", pdf: makeTestPDF(1)})
		env.svc.savePrintPCsHook = func() error { return errors.New("injected revocation write failure") }
		cookie, csrf := env.adminLogin()
		resp, _ := env.doForm(http.MethodPost, "/admin/print-pcs/"+paired.PrintPCID+"/withdraw", cookie, url.Values{"csrf": {csrf}})
		if resp.StatusCode != http.StatusInternalServerError {
			t.Fatalf("withdraw status %d, want 500", resp.StatusCode)
		}
		if status := pcHeartbeat(t, env, paired.Token, paired.PrintPCID); status != http.StatusOK {
			t.Fatalf("token after failed withdrawal status %d, want 200", status)
		}
		if jobs := env.jobsFor("member-001"); len(jobs) != 1 || jobs[0].State != protocol.StateQueued {
			t.Fatalf("job after failed withdrawal = %+v", jobs)
		}
		env.svc.mu.Lock()
		withdrawals := len(env.svc.withdrawals)
		pcs := len(env.svc.printPCs)
		env.svc.mu.Unlock()
		if withdrawals != 0 || pcs != 3 {
			t.Fatalf("failed withdrawal changed memory: withdrawals=%d pcs=%d", withdrawals, pcs)
		}
		env.svc.savePrintPCsHook = nil
		resp, _ = env.doForm(http.MethodPost, "/admin/print-pcs/"+paired.PrintPCID+"/withdraw", cookie, url.Values{"csrf": {csrf}})
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("withdraw retry status %d", resp.StatusCode)
		}
		if status := pcHeartbeat(t, env, paired.Token, paired.PrintPCID); status != http.StatusUnauthorized {
			t.Fatalf("token after withdrawal status %d, want 401", status)
		}
		if jobs := env.jobsFor("member-001"); len(jobs) != 1 || jobs[0].State != protocol.StateFailed || jobs[0].Detail != "printer removed" {
			t.Fatalf("job after withdrawal = %+v", jobs)
		}
	})
	t.Run("job save failure after revocation", func(t *testing.T) {
		env := newTestEnv(t, nil)
		code, _, err := env.svc.issuePairing("harbour-front", "front")
		if err != nil {
			t.Fatal(err)
		}
		w := pairExchange(t, env, code, "192.0.2.93:2")
		var paired pairResponse
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &paired) != nil {
			t.Fatalf("pair status %d", w.Code)
		}
		when := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
		env.svc.now = func() time.Time { return when }
		env.uploadOK(env.memberCookieAt("member-001", when, "harbour-front"), uploadOpts{printer: "harbour-front", copies: "1", color: "true", paper: "A4", pdf: makeTestPDF(1)})
		env.svc.saveJobHook = func(*JobRecord) error { return errors.New("injected job write failure") }
		cookie, csrf := env.adminLogin()
		resp, _ := env.doForm(http.MethodPost, "/admin/print-pcs/"+paired.PrintPCID+"/withdraw", cookie, url.Values{"csrf": {csrf}})
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("withdraw status %d, want 303", resp.StatusCode)
		}
		if status := pcHeartbeat(t, env, paired.Token, paired.PrintPCID); status != http.StatusUnauthorized {
			t.Fatalf("token after withdrawal status %d, want 401", status)
		}
		if files := env.jobFiles(); len(files) != 1 {
			t.Fatalf("files after failed job save = %d, want 1", len(files))
		}
		resp, job, _ := env.claim(testPCFrontToken, "harbour-front-pc", 0)
		if resp.StatusCode != http.StatusNoContent || job != nil {
			t.Fatalf("other PC claim status %d, want 204", resp.StatusCode)
		}
		resp, body := env.do(http.MethodGet, "/admin", cookie, nil, nil, "")
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Detail: printer removed") {
			t.Fatalf("admin queue missing printer removed: %s", body)
		}
		restarted := newTestEnvInDir(t, env.dir, nil)
		jobs := restarted.jobsFor("member-001")
		if len(jobs) != 1 || jobs[0].State != protocol.StateFailed || jobs[0].Detail != "printer removed" || jobs[0].FileID != "" {
			t.Fatalf("recovered job = %+v", jobs)
		}
		if files := restarted.jobFiles(); len(files) != 0 {
			t.Fatalf("files after recovery = %v", files)
		}
		cookie2, _ := restarted.adminLogin()
		resp2, body2 := restarted.do(http.MethodGet, "/admin", cookie2, nil, nil, "")
		if resp2.StatusCode != http.StatusOK || !strings.Contains(string(body2), "Detail: printer removed") {
			t.Fatalf("admin queue after restart missing printer removed: %s", body2)
		}
	})
	t.Run("second job save failure leaves no job claimable", func(t *testing.T) {
		env := newTestEnv(t, nil)
		code, _, err := env.svc.issuePairing("harbour-front", "front")
		if err != nil {
			t.Fatal(err)
		}
		w := pairExchange(t, env, code, "192.0.2.93:3")
		var paired pairResponse
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &paired) != nil {
			t.Fatalf("pair status %d", w.Code)
		}
		when := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
		env.svc.now = func() time.Time { return when }
		memberCookie := env.memberCookieAt("member-001", when, "harbour-front")
		env.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1)})
		env.uploadOK(memberCookie, uploadOpts{printer: "harbour-front", pdf: makeTestPDF(1)})
		calls := 0
		env.svc.saveJobHook = func(*JobRecord) error {
			calls++
			if calls >= 2 {
				return errors.New("injected second job write failure")
			}
			return nil
		}
		cookie, csrf := env.adminLogin()
		resp, _ := env.doForm(http.MethodPost, "/admin/print-pcs/"+paired.PrintPCID+"/withdraw", cookie, url.Values{"csrf": {csrf}})
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("withdraw status %d, want 303", resp.StatusCode)
		}
		jobs := env.jobsFor("member-001")
		if len(jobs) != 2 {
			t.Fatalf("jobs = %d, want 2", len(jobs))
		}
		for _, job := range jobs {
			if job.State != protocol.StateFailed || job.Detail != "printer removed" {
				t.Fatalf("job after partial failure = %+v", job)
			}
		}
		if files := env.jobFiles(); len(files) != 1 {
			t.Fatalf("files after partial job save failure = %d, want 1", len(files))
		}
		resp, job, _ := env.claim(testPCFrontToken, "harbour-front-pc", 0)
		if resp.StatusCode != http.StatusNoContent || job != nil {
			t.Fatalf("claim after partial failure status %d, want 204", resp.StatusCode)
		}
		restarted := newTestEnvInDir(t, env.dir, nil)
		for _, job := range restarted.jobsFor("member-001") {
			if job.State != protocol.StateFailed || job.Detail != "printer removed" || job.FileID != "" {
				t.Fatalf("recovered job = %+v", job)
			}
		}
		if files := restarted.jobFiles(); len(files) != 0 {
			t.Fatalf("files after recovery = %v", files)
		}
	})
}

func pairExchange(t *testing.T, env *testEnv, code, remote string) *httptest.ResponseRecorder {
	return pairExchangeNamed(t, env, code, remote, "Desk")
}

func pairExchangeNamed(t *testing.T, env *testEnv, code, remote, name string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(pairRequest{Code: code, Version: "1.0.0", Queue: "Desk", PrinterName: name})
	r := httptest.NewRequest(http.MethodPost, "/print-pc/v1/pair", bytes.NewReader(body))
	r.RemoteAddr = remote
	w := httptest.NewRecorder()
	env.svc.handlePair(w, r)
	return w
}

func readPairings(dir string) ([]pairingRecord, error) {
	data, err := os.ReadFile(filepath.Join(dir, "pairing.json"))
	if err != nil {
		return nil, err
	}
	var rows []pairingRecord
	err = json.Unmarshal(data, &rows)
	return rows, err
}

func extractPairCode(t *testing.T, body []byte) string {
	t.Helper()
	parts := strings.Split(string(body), "<strong>")
	if len(parts) != 2 {
		t.Fatalf("no pairing code in page: %s", body)
	}
	rest := strings.SplitN(parts[1], "</strong>", 2)
	if len(rest) != 2 {
		t.Fatalf("no pairing code in page: %s", body)
	}
	return strings.ReplaceAll(strings.TrimSpace(rest[0]), "-", "")
}

func adminLineFor(body, needle string) string {
	for _, line := range strings.Split(body, "\n") {
		if strings.Contains(line, needle) {
			return line
		}
	}
	return ""
}

func TestPairingExpiryAndVersionComparison(t *testing.T) {
	env := newTestEnv(t, nil)
	now := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	env.svc.now = func() time.Time { return now }
	code, expires, err := env.svc.issuePairing("harbour-front", "front")
	if err != nil {
		t.Fatal(err)
	}
	if !expires.Equal(now.Add(pairingLifetime)) {
		t.Fatal("unexpected expiry")
	}
	now = expires
	body, _ := json.Marshal(pairRequest{Code: code, Version: "1.0.0"})
	r := httptest.NewRequest(http.MethodPost, "/print-pc/v1/pair", bytes.NewReader(body))
	r.RemoteAddr = "192.0.2.2:1234"
	w := httptest.NewRecorder()
	env.svc.handlePair(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expired exchange status %d", w.Code)
	}
	if !numericVersionLess("1.0.9", "1.1.0") || numericVersionLess("1.10.0", "1.9.99") {
		t.Fatal("numeric version comparison is incorrect")
	}
}

func TestPairingUnknownExpiredUsedResponsesIdentical(t *testing.T) {
	env := newTestEnv(t, nil)
	now := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	env.svc.now = func() time.Time { return now }
	usedCode, _, err := env.svc.issuePairing("harbour-front", "front")
	if err != nil {
		t.Fatal(err)
	}
	expiredCode, _, err := env.svc.issuePairing("harbour-front", "front")
	if err != nil {
		t.Fatal(err)
	}
	if w := pairExchange(t, env, usedCode, "192.0.2.10:1"); w.Code != http.StatusOK {
		t.Fatalf("used code exchange status %d", w.Code)
	}
	env.svc.mu.Lock()
	for i := range env.svc.pairings {
		if env.svc.pairings[i].Hash == hashPairCode(expiredCode) {
			env.svc.pairings[i].Expires = now.Add(-time.Second)
		}
	}
	env.svc.mu.Unlock()
	unknownCode, err := randomPairCode()
	if err != nil {
		t.Fatal(err)
	}
	expiredResp := pairExchange(t, env, expiredCode, "192.0.2.10:2")
	usedResp := pairExchange(t, env, usedCode, "192.0.2.10:3")
	unknownResp := pairExchange(t, env, unknownCode, "192.0.2.10:4")
	for name, resp := range map[string]*httptest.ResponseRecorder{
		"expired": expiredResp,
		"used":    usedResp,
		"unknown": unknownResp,
	} {
		if resp.Code != http.StatusNotFound {
			t.Fatalf("%s exchange status %d, want 404", name, resp.Code)
		}
		if resp.Body.String() != expiredResp.Body.String() {
			t.Fatalf("%s body %q differs from expired body %q", name, resp.Body.String(), expiredResp.Body.String())
		}
		if resp.Header().Get("Content-Type") != expiredResp.Header().Get("Content-Type") {
			t.Fatalf("%s content type %q differs", name, resp.Header().Get("Content-Type"))
		}
	}
}

func TestUnusedCodeAndPairedTokenSurviveRestart(t *testing.T) {
	env := newTestEnv(t, nil)
	code, _, err := env.svc.issuePairing("", "desk")
	if err != nil {
		t.Fatal(err)
	}
	restarted := newTestEnvInDir(t, env.dir, nil)
	w := pairExchange(t, restarted, code, "192.0.2.20:1")
	if w.Code != http.StatusOK {
		t.Fatalf("unused code after restart status %d", w.Code)
	}
	var paired pairResponse
	if err := json.Unmarshal(w.Body.Bytes(), &paired); err != nil {
		t.Fatal(err)
	}
	again := newTestEnvInDir(t, env.dir, nil)
	if status := heartbeatStatus(t, again, paired.Token, paired.PrintPCID, "1.0.0"); status != http.StatusOK {
		t.Fatalf("paired token after restart status %d, want 200", status)
	}
	resp, _ := again.do(http.MethodPost, "/print-pc/v1/claim", "", map[string]string{"Authorization": "Bearer " + paired.Token}, strings.NewReader(`{"print_pc":"`+paired.PrintPCID+`","wait_seconds":0}`), "application/json")
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("claim with paired token after restart status %d, want 204", resp.StatusCode)
	}
}

func TestPairingNoCodeOrTokenInLogs(t *testing.T) {
	env := newTestEnv(t, nil)
	cookie, csrf := env.adminLogin()
	resp, body := env.doForm(http.MethodPost, "/admin/print-pcs/pair", cookie, url.Values{"csrf": {csrf}, "label": {"Desk"}})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("pair create status %d: %s", resp.StatusCode, body)
	}
	code := extractPairCode(t, body)
	w := pairExchange(t, env, code, "192.0.2.30:1")
	if w.Code != http.StatusOK {
		t.Fatalf("pair exchange status %d", w.Code)
	}
	var paired pairResponse
	if err := json.Unmarshal(w.Body.Bytes(), &paired); err != nil {
		t.Fatal(err)
	}
	if status := heartbeatStatus(t, env, paired.Token, paired.PrintPCID, "1.0.0"); status != http.StatusOK {
		t.Fatalf("heartbeat status %d", status)
	}
	logs := env.logs.String()
	for _, secret := range []string{code, displayPairCode(code), paired.Token} {
		if strings.Contains(logs, secret) {
			t.Fatalf("logs contain a pairing code or token %q: %s", secret, logs)
		}
	}
}

func TestHeartbeatVersionLastSeenAndWriteBound(t *testing.T) {
	env := newTestEnv(t, nil)
	base := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	current := base
	env.svc.now = func() time.Time { return current }
	writes := 0
	env.svc.savePrintPCsHook = func() error {
		writes++
		return nil
	}
	if status := heartbeatStatus(t, env, testPCFrontToken, "harbour-front-pc", "1.0.0"); status != http.StatusOK {
		t.Fatalf("first heartbeat status %d", status)
	}
	if writes != 1 {
		t.Fatalf("first heartbeat writes = %d, want 1", writes)
	}
	current = base.Add(10 * time.Second)
	if status := heartbeatStatus(t, env, testPCFrontToken, "harbour-front-pc", "0.9.0"); status != http.StatusOK {
		t.Fatalf("second heartbeat status %d", status)
	}
	if writes != 1 {
		t.Fatalf("heartbeat within a minute wrote %d times, want 1", writes)
	}
	cookie, _ := env.adminLogin()
	resp, body := env.do(http.MethodGet, "/admin", cookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin page status %d", resp.StatusCode)
	}
	line := adminLineFor(string(body), "harbour-front-pc")
	if !strings.Contains(line, "version 0.9.0") || !strings.Contains(line, "behind") || !strings.Contains(line, "last seen 2027-01-02 12:00:00 UTC") {
		t.Fatalf("admin print computer line = %q", line)
	}
	current = base.Add(61 * time.Second)
	if status := heartbeatStatus(t, env, testPCFrontToken, "harbour-front-pc", "1.0.0"); status != http.StatusOK {
		t.Fatalf("third heartbeat status %d", status)
	}
	if writes != 2 {
		t.Fatalf("heartbeat after a minute writes = %d, want 2", writes)
	}
	resp, body = env.do(http.MethodGet, "/admin", cookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin page status %d", resp.StatusCode)
	}
	line = adminLineFor(string(body), "harbour-front-pc")
	if !strings.Contains(line, "version 1.0.0") || !strings.Contains(line, "up to date") || !strings.Contains(line, "last seen 2027-01-02 12:01:01 UTC") {
		t.Fatalf("admin print computer line after a minute = %q", line)
	}
	restarted := newTestEnvInDir(t, env.dir, nil)
	restarted.svc.mu.Lock()
	var got PrintPCConfig
	for _, pc := range restarted.svc.printPCs {
		if pc.ID == "harbour-front-pc" {
			got = pc
		}
	}
	restarted.svc.mu.Unlock()
	if got.Version != "1.0.0" || !got.LastSeen.Equal(current) {
		t.Fatalf("restarted config print computer = %+v, want version 1.0.0 last seen %s", got, current)
	}
}

func TestConfigPrintPCNotPersistedOrResurrected(t *testing.T) {
	env := newTestEnv(t, nil)
	when := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	env.svc.now = func() time.Time { return when }
	if status := heartbeatStatus(t, env, testPCFrontToken, "harbour-front-pc", "1.0.0"); status != http.StatusOK {
		t.Fatalf("heartbeat status %d", status)
	}
	code, _, err := env.svc.issuePairing("", "paired desk")
	if err != nil {
		t.Fatal(err)
	}
	w := pairExchange(t, env, code, "192.0.2.60:1")
	if w.Code != http.StatusOK {
		t.Fatalf("pair status %d", w.Code)
	}
	var paired pairResponse
	if err := json.Unmarshal(w.Body.Bytes(), &paired); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(env.dir, "print_pcs.json"))
	if err != nil {
		t.Fatal(err)
	}
	var store printPCStore
	if err := json.Unmarshal(data, &store); err != nil {
		t.Fatal(err)
	}
	for _, pc := range store.PrintPCs {
		if !pc.Paired && pc.TokenSHA256 != "" {
			t.Fatalf("config print PC token was persisted: %+v", pc)
		}
		if pc.ID == "harbour-front-pc" && (pc.Paired || pc.TokenSHA256 != "" || pc.Printer != "") {
			t.Fatalf("config print PC stored in full: %+v", pc)
		}
	}
	same := newTestEnvInDir(t, env.dir, nil)
	same.svc.mu.Lock()
	var got PrintPCConfig
	for _, pc := range same.svc.printPCs {
		if pc.ID == "harbour-front-pc" {
			got = pc
		}
	}
	same.svc.mu.Unlock()
	if got.Version != "1.0.0" || !got.LastSeen.Equal(when) {
		t.Fatalf("config print computer after restart = %+v", got)
	}
	removed := newTestEnvInDir(t, env.dir, func(cfg *Config) {
		kept := make([]PrintPCConfig, 0, len(cfg.PrintPCs))
		for _, pc := range cfg.PrintPCs {
			if pc.ID != "harbour-front-pc" {
				kept = append(kept, pc)
			}
		}
		cfg.PrintPCs = kept
	})
	if status := heartbeatStatus(t, removed, testPCFrontToken, "harbour-front-pc", "1.0.0"); status != http.StatusUnauthorized {
		t.Fatalf("removed config print PC token status %d, want 401", status)
	}
	cookie, csrf := removed.adminLogin()
	resp, body := removed.do(http.MethodGet, "/admin", cookie, nil, nil, "")
	if resp.StatusCode != http.StatusOK || strings.Contains(string(body), "harbour-front-pc") {
		t.Fatalf("removed config print PC still listed: %s", body)
	}
	resp, _ = removed.doForm(http.MethodPost, "/admin/print-pcs/harbour-front-pc/withdraw", cookie, url.Values{"csrf": {csrf}})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("removed config print PC withdraw status %d, want 404", resp.StatusCode)
	}
	if status := heartbeatStatus(t, removed, paired.Token, paired.PrintPCID, "1.0.0"); status != http.StatusOK {
		t.Fatalf("paired token after restart status %d, want 200", status)
	}
}

func TestRemovedConfigPrinterNotRebuiltAsPaired(t *testing.T) {
	env := newTestEnv(t, nil)
	code, _, err := env.svc.issuePairing("harbour-front", "front")
	if err != nil {
		t.Fatal(err)
	}
	w := pairExchange(t, env, code, "192.0.2.50:1")
	if w.Code != http.StatusOK {
		t.Fatalf("pair status %d", w.Code)
	}
	env.svc.mu.Lock()
	var pc PrintPCConfig
	for _, p := range env.svc.printPCs {
		if p.Paired {
			pc = p
		}
	}
	env.svc.mu.Unlock()
	if !pc.Paired || pc.CreatedPrinter || pc.Printer != "harbour-front" {
		t.Fatalf("paired computer = %+v", pc)
	}
	restarted := newTestEnvInDir(t, env.dir, func(cfg *Config) {
		keptPrinters := make([]protocol.Printer, 0, len(cfg.Printers))
		for _, p := range cfg.Printers {
			if p.ID != "harbour-front" {
				keptPrinters = append(keptPrinters, p)
			}
		}
		cfg.Printers = keptPrinters
		keptPCs := make([]PrintPCConfig, 0, len(cfg.PrintPCs))
		for _, p := range cfg.PrintPCs {
			if p.Printer != "harbour-front" {
				keptPCs = append(keptPCs, p)
			}
		}
		cfg.PrintPCs = keptPCs
	})
	restarted.svc.mu.Lock()
	_, exists := restarted.svc.printersByID["harbour-front"]
	pairedCount := len(restarted.svc.pairedPrinters)
	restarted.svc.mu.Unlock()
	if exists || pairedCount != 0 {
		t.Fatalf("removed config printer came back: exists=%v paired=%d", exists, pairedCount)
	}
	cookie, _ := restarted.adminLogin()
	_, body := restarted.do(http.MethodGet, "/admin", cookie, nil, nil, "")
	if strings.Contains(string(body), `<option value="harbour-front">`) || strings.Contains(string(body), "<li>harbour-front (") {
		t.Fatalf("admin page still lists removed printer: %s", body)
	}
}

func TestAdminPairCodeCapReturns429(t *testing.T) {
	env := newTestEnv(t, nil)
	for i := 0; i < 32; i++ {
		if _, _, err := env.svc.issuePairing("harbour-front", "front"); err != nil {
			t.Fatalf("issue code %d: %v", i, err)
		}
	}
	cookie, csrf := env.adminLogin()
	resp, body := env.doForm(http.MethodPost, "/admin/print-pcs/pair", cookie, url.Values{"csrf": {csrf}, "label": {"Desk"}})
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("pair create at cap status %d, want 429 (body %s)", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("content type %q, want text/plain", ct)
	}
	if !strings.Contains(string(body), "Too many pairing codes") {
		t.Fatalf("body = %q", body)
	}
}

func TestPairingAndHeartbeatVersionValidation(t *testing.T) {
	env := newTestEnv(t, nil)
	code, _, err := env.svc.issuePairing("harbour-front", "front")
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("1", 65)
	for name, version := range map[string]string{
		"too long": long,
		"control":  "1.0\x010",
		"newline":  "1.0\n0",
	} {
		body, _ := json.Marshal(pairRequest{Code: code, Version: version, Queue: "Desk", PrinterName: "Desk"})
		r := httptest.NewRequest(http.MethodPost, "/print-pc/v1/pair", bytes.NewReader(body))
		r.RemoteAddr = "192.0.2.40:1"
		w := httptest.NewRecorder()
		env.svc.handlePair(w, r)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("pair version %s status %d, want 400", name, w.Code)
		}
	}
	if status := heartbeatStatus(t, env, testPCFrontToken, "harbour-front-pc", long); status != http.StatusBadRequest {
		t.Fatalf("heartbeat too long version status %d, want 400", status)
	}
	if status := heartbeatStatus(t, env, testPCFrontToken, "harbour-front-pc", "1.0\n0"); status != http.StatusBadRequest {
		t.Fatalf("heartbeat control version status %d, want 400", status)
	}
	if status := heartbeatStatus(t, env, testPCFrontToken, "harbour-front-pc", strings.Repeat("1", 64)); status != http.StatusOK {
		t.Fatalf("heartbeat 64-byte version status %d, want 200", status)
	}
}

func TestPairingAndEnterConcurrentNoRace(t *testing.T) {
	env := newTestEnv(t, nil)
	when := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	env.svc.now = func() time.Time { return when }
	const workers = 12
	codes := make([]string, 0, workers)
	for i := 0; i < workers; i++ {
		code, _, err := env.svc.issuePairing("", "Desk")
		if err != nil {
			t.Fatal(err)
		}
		codes = append(codes, code)
	}
	paired := make([]pairResponse, workers)
	statuses := make(chan int, workers*4)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		code := codes[i]
		remote := "192.0.2." + strconv.Itoa(100+i) + ":1234"
		printerName := "Desk " + strconv.Itoa(i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			body, _ := json.Marshal(pairRequest{Code: code, Version: "1.0.0", Queue: "Desk", PrinterName: printerName})
			r := httptest.NewRequest(http.MethodPost, "/print-pc/v1/pair", bytes.NewReader(body))
			r.RemoteAddr = remote
			w := httptest.NewRecorder()
			env.svc.handlePair(w, r)
			if w.Code == http.StatusOK {
				_ = json.Unmarshal(w.Body.Bytes(), &paired[i])
			}
			statuses <- w.Code
		}()
		jti := "jti-race-" + strconv.Itoa(i)
		pass := signTestPass(t, "member-001", []string{"harbour-front"}, when.Add(5*time.Minute).Unix(), jti)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			form := url.Values{"pass": {pass}}.Encode()
			r := httptest.NewRequest(http.MethodPost, "/enter", strings.NewReader(form))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.RemoteAddr = remote
			w := httptest.NewRecorder()
			env.svc.handleEnter(w, r)
			statuses <- w.Code
		}()
	}
	close(start)
	wg.Wait()
	for i := 0; i < workers*2; i++ {
		status := <-statuses
		if status != http.StatusOK && status != http.StatusSeeOther {
			t.Fatalf("concurrent pairing or enter status %d", status)
		}
	}
	cookie, csrf := env.adminLogin()
	start2 := make(chan struct{})
	for i := 0; i < workers; i++ {
		id := paired[i].PrintPCID
		if id == "" {
			t.Fatal("pairing returned no print PC id")
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start2
			form := url.Values{"csrf": {csrf}}.Encode()
			r := httptest.NewRequest(http.MethodPost, "/admin/print-pcs/"+id+"/withdraw", strings.NewReader(form))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Cookie", cookie)
			w := httptest.NewRecorder()
			env.svc.handleAdminWithdrawPC(w, r)
			statuses <- w.Code
		}()
		jti := "jti-race-withdraw-" + strconv.Itoa(i)
		pass := signTestPass(t, "member-001", []string{"harbour-front"}, when.Add(5*time.Minute).Unix(), jti)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start2
			form := url.Values{"pass": {pass}}.Encode()
			r := httptest.NewRequest(http.MethodPost, "/enter", strings.NewReader(form))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.RemoteAddr = "192.0.2." + strconv.Itoa(200+i) + ":1234"
			w := httptest.NewRecorder()
			env.svc.handleEnter(w, r)
			statuses <- w.Code
		}()
	}
	close(start2)
	wg.Wait()
	for i := 0; i < workers*2; i++ {
		status := <-statuses
		if status != http.StatusSeeOther {
			t.Fatalf("concurrent withdraw or enter status %d", status)
		}
	}
}

func TestWithdrawThenPairSamePrinterNameWithoutExistingPrinterCode(t *testing.T) {
	env := newTestEnv(t, nil)
	code, _, err := env.svc.issuePairing("", "desk again")
	if err != nil {
		t.Fatal(err)
	}
	w := pairExchangeNamed(t, env, code, "192.0.2.93:1", "Desk")
	if w.Code != http.StatusOK {
		t.Fatalf("first pair status = %d body: %s", w.Code, w.Body.String())
	}
	var first pairResponse
	if err := json.Unmarshal(w.Body.Bytes(), &first); err != nil {
		t.Fatalf("first pair response: %v", err)
	}
	if first.PrinterName != "Desk" || first.PrinterID == "" || first.PrintPCID == "" {
		t.Fatalf("first pair response = %+v", first)
	}
	cookie, csrf := env.adminLogin()
	resp, _ := env.doForm(http.MethodPost, "/admin/print-pcs/"+first.PrintPCID+"/withdraw", cookie, url.Values{"csrf": {csrf}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("withdraw status = %d, want 303", resp.StatusCode)
	}
	env.svc.mu.Lock()
	_, exists := env.svc.printersByID[first.PrinterID]
	env.svc.mu.Unlock()
	if exists {
		t.Fatalf("printer %q still exists after withdrawing its only paired computer", first.PrinterID)
	}

	code, _, err = env.svc.issuePairing("", "desk again")
	if err != nil {
		t.Fatal(err)
	}
	w = pairExchangeNamed(t, env, code, "192.0.2.93:2", "Desk")
	if w.Code != http.StatusOK {
		t.Fatalf("re-pair with the same printer name status = %d body: %s", w.Code, w.Body.String())
	}
	var second pairResponse
	if err := json.Unmarshal(w.Body.Bytes(), &second); err != nil {
		t.Fatalf("second pair response: %v", err)
	}
	if second.PrinterName != "Desk" || second.PrinterID == "" || second.PrintPCID == "" {
		t.Fatalf("second pair response = %+v", second)
	}
	if second.PrintPCID == first.PrintPCID {
		t.Errorf("second print-pc id = %q, want a new computer record", second.PrintPCID)
	}
	env.svc.mu.Lock()
	_, exists = env.svc.printersByID[second.PrinterID]
	env.svc.mu.Unlock()
	if !exists {
		t.Fatalf("printer %q is missing after re-pairing with the same name", second.PrinterID)
	}
}
