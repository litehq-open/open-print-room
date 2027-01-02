package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func stubPairServiceRefresh(t *testing.T, message string, refreshErr error) *int {
	t.Helper()
	calls := 0
	old := refreshServiceAfterPair
	refreshServiceAfterPair = func(context.Context) (string, error) {
		calls++
		return message, refreshErr
	}
	t.Cleanup(func() { refreshServiceAfterPair = old })
	return &calls
}

func writePairTestCA(t *testing.T, dir string, server *httptest.Server) string {
	t.Helper()
	caPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	return caPath
}

func TestPairPrintPCExchange(t *testing.T) {
	t.Run("success writes config without printing token", func(t *testing.T) {
		const token = "pair-test-secret-token"
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/print-pc/v1/pair" {
				t.Errorf("path %q", r.URL.Path)
			}
			_ = json.NewEncoder(w).Encode(pairExchangeResponse{PrintPCID: "pc-test", PrinterID: "printer-test", PrinterName: "Desk", Token: token})
		}))
		defer server.Close()
		dir := t.TempDir()
		caPath := writePairTestCA(t, dir, server)
		configPath := filepath.Join(dir, "config.json")
		initial := Config{CAFile: caPath, TimeoutMinutes: 8, PollSeconds: 12}
		data, _ := json.Marshal(initial)
		if err := os.WriteFile(configPath, data, 0600); err != nil {
			t.Fatal(err)
		}
		stubPairServiceRefresh(t, " The print-pc service was restarted.", nil)
		old := os.Stdout
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Stdout = w
		callErr := pairPrintPC(context.Background(), server.URL, "23456-789AB", configPath, "Local queue", "Desk", true)
		_ = w.Close()
		os.Stdout = old
		out, _ := io.ReadAll(r)
		_ = r.Close()
		if callErr != nil {
			t.Fatal(callErr)
		}
		if strings.Contains(string(out), token) {
			t.Fatalf("stdout revealed token: %s", out)
		}
		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Token != token || cfg.PrintPCID != "pc-test" || cfg.PrinterID != "printer-test" || cfg.Queue != "Local queue" {
			t.Fatalf("saved config = %+v", cfg)
		}
		if cfg.TempDir != filepath.Join(dir, "tmp") {
			t.Fatalf("temp_dir = %q, want %q", cfg.TempDir, filepath.Join(dir, "tmp"))
		}
	})
	for _, status := range []int{http.StatusNotFound, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "private detail", status)
			}))
			defer server.Close()
			dir := t.TempDir()
			caPath := filepath.Join(dir, "ca.pem")
			_ = os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600)
			configPath := filepath.Join(dir, "config.json")
			original := []byte(`{"service_url":"https://kept.example","print_pc_id":"kept-pc","token":"kept-token","queue":"Kept","printer_id":"kept-printer","temp_dir":"/tmp/kept","timeout_minutes":9,"poll_seconds":9}`)
			if err := os.WriteFile(configPath, original, 0600); err != nil {
				t.Fatal(err)
			}
			err := pairPrintPC(context.Background(), server.URL, "bad", configPath, "", "", false)
			if err == nil {
				t.Fatal("pairing failure returned nil")
			}
			if strings.Contains(err.Error(), "private detail") || strings.Contains(err.Error(), "token") {
				t.Fatalf("error leaked server detail: %v", err)
			}
			after, readErr := os.ReadFile(configPath)
			if readErr != nil || string(after) != string(original) {
				t.Fatalf("config changed on failure: %s %v", after, readErr)
			}
		})
	}
	t.Run("redirect to another host is refused", func(t *testing.T) {
		var mu sync.Mutex
		hit := false
		target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hit = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(pairExchangeResponse{PrintPCID: "pc-test", PrinterID: "printer-test", Token: "redirect-token"})
		}))
		defer target.Close()
		redirector := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/print-pc/v1/pair", http.StatusFound)
		}))
		defer redirector.Close()
		dir := t.TempDir()
		caPath := filepath.Join(dir, "ca.pem")
		pool := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: redirector.Certificate().Raw}),
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: target.Certificate().Raw})...)
		if err := os.WriteFile(caPath, pool, 0600); err != nil {
			t.Fatal(err)
		}
		configPath := filepath.Join(dir, "config.json")
		initial := Config{CAFile: caPath}
		data, _ := json.Marshal(initial)
		if err := os.WriteFile(configPath, data, 0600); err != nil {
			t.Fatal(err)
		}
		err := pairPrintPC(context.Background(), redirector.URL, "23456-789AB", configPath, "", "", false)
		if err == nil {
			t.Fatal("pairing followed a redirect to another host")
		}
		mu.Lock()
		followed := hit
		mu.Unlock()
		if followed {
			t.Fatal("redirect target was reached")
		}
	})
}

func TestPairPrintPCUsesConfigQueueAsDefault(t *testing.T) {
	const token = "pair-default-queue-token"
	var mu sync.Mutex
	var seen pairExchangeRequest
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req pairExchangeRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode pair request: %v", err)
		}
		mu.Lock()
		seen = req
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(pairExchangeResponse{PrintPCID: "pc-test", PrinterID: "printer-test", PrinterName: "Front office", Token: token})
	}))
	defer server.Close()
	dir := t.TempDir()
	caPath := writePairTestCA(t, dir, server)
	configPath := filepath.Join(dir, "config.json")
	initial := Config{CAFile: caPath, Queue: "Harbour Front", TimeoutMinutes: 8, PollSeconds: 12}
	data, _ := json.Marshal(initial)
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	stubPairServiceRefresh(t, "", nil)
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	callErr := pairPrintPC(context.Background(), server.URL, "23456-789AB", configPath, "", "", false)
	_ = w.Close()
	os.Stdout = old
	_, _ = io.Copy(io.Discard, r)
	_ = r.Close()
	if callErr != nil {
		t.Fatal(callErr)
	}
	mu.Lock()
	got := seen
	mu.Unlock()
	if got.Queue != "Harbour Front" {
		t.Fatalf("pair request queue = %q, want the config queue %q", got.Queue, "Harbour Front")
	}
	if got.PrinterName != "Harbour Front" {
		t.Fatalf("pair request printer_name = %q, want the config queue %q", got.PrinterName, "Harbour Front")
	}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Queue != "Harbour Front" || cfg.Token != token {
		t.Fatalf("saved config = %+v", cfg)
	}
}

func TestPairPrintPCRefreshesServiceAndPrintsPlainMessage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message string
		err     error
		want    string
	}{
		{
			name:    "service restarted",
			message: " The print-pc service was restarted.",
			want:    "Print computer paired. Config saved. The print-pc service was restarted.",
		},
		{
			name:    "service not installed",
			message: " The print-pc service is not installed yet. Run print-pc -install to start it with the new pairing.",
			want:    "Print computer paired. Config saved. The print-pc service is not installed yet. Run print-pc -install to start it with the new pairing.",
		},
		{
			name: "restart failed falls back to plain instruction",
			err:  errors.New("service restart failed"),
			want: "Print computer paired. Config saved. Restart the print-pc service by hand to use the new pairing.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const token = "pair-refresh-secret-token"
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(pairExchangeResponse{PrintPCID: "pc-test", PrinterID: "printer-test", PrinterName: "Front office", Token: token})
			}))
			defer server.Close()
			dir := t.TempDir()
			caPath := writePairTestCA(t, dir, server)
			configPath := filepath.Join(dir, "config.json")
			initial := Config{CAFile: caPath}
			data, _ := json.Marshal(initial)
			if err := os.WriteFile(configPath, data, 0600); err != nil {
				t.Fatal(err)
			}
			calls := stubPairServiceRefresh(t, tc.message, tc.err)
			old := os.Stdout
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			os.Stdout = w
			callErr := pairPrintPC(context.Background(), server.URL, "23456-789AB", configPath, "Local queue", "Front office", false)
			_ = w.Close()
			os.Stdout = old
			out, _ := io.ReadAll(r)
			_ = r.Close()
			if callErr != nil {
				t.Fatal(callErr)
			}
			if *calls != 1 {
				t.Fatalf("service refresh calls = %d, want 1", *calls)
			}
			if !strings.Contains(string(out), tc.want) {
				t.Fatalf("pairing output = %q, want %q", out, tc.want)
			}
			if strings.Contains(string(out), token) || strings.Contains(string(out), "23456-789AB") {
				t.Fatalf("pairing output leaked a code or token: %q", out)
			}
		})
	}
}

func TestPairPrintPCRefusesUnwritableConfigFolderBeforeUsingCode(t *testing.T) {
	var mu sync.Mutex
	requests := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(pairExchangeResponse{PrintPCID: "pc-test", PrinterID: "printer-test", Token: "pair-test-token"})
	}))
	defer server.Close()
	dir := t.TempDir()
	blocked := filepath.Join(dir, "blocked")
	if err := os.WriteFile(blocked, []byte("not a folder"), 0600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(blocked, "config.json")
	before, beforeErr := os.ReadFile(configPath)
	err := pairPrintPC(context.Background(), server.URL, "23456-789AB", configPath, "", "", false)
	if err == nil {
		t.Fatal("pairing into an unwritable config folder returned nil")
	}
	if !strings.Contains(err.Error(), "config folder") {
		t.Fatalf("pairing error = %v, want a plain config folder error", err)
	}
	if strings.Contains(err.Error(), "pair-test-token") || strings.Contains(err.Error(), "23456-789AB") {
		t.Fatalf("pairing error leaked a code or token: %v", err)
	}
	after, afterErr := os.ReadFile(configPath)
	if beforeErr == nil {
		if afterErr != nil || string(after) != string(before) {
			t.Fatalf("config changed after a refused pairing: before=%q after=%q err=%v", before, after, afterErr)
		}
	} else if afterErr == nil {
		t.Fatalf("config file appeared after a refused pairing: %q", after)
	} else if _, statErr := os.Stat(configPath); statErr == nil {
		t.Fatal("config file exists after a refused pairing")
	}
	mu.Lock()
	sent := requests
	mu.Unlock()
	if sent != 0 {
		t.Fatalf("pair exchange was sent %d times before the config folder was checked", sent)
	}
}
