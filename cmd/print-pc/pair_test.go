package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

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
		caPath := filepath.Join(dir, "ca.pem")
		if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
			t.Fatal(err)
		}
		configPath := filepath.Join(dir, "config.json")
		initial := Config{CAFile: caPath, TimeoutMinutes: 8, PollSeconds: 12}
		data, _ := json.Marshal(initial)
		if err := os.WriteFile(configPath, data, 0600); err != nil {
			t.Fatal(err)
		}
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
	mu.Lock()
	sent := requests
	mu.Unlock()
	if sent != 0 {
		t.Fatalf("pair exchange was sent %d times before the config folder was checked", sent)
	}
}

func trustPairTestServer(t *testing.T, server *httptest.Server) {
	t.Helper()
	oldTransport := pairTransport
	t.Cleanup(func() { pairTransport = oldTransport })
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	pairTransport = func(tlsConfig *tls.Config) *http.Transport {
		tlsConfig.RootCAs = pool
		return &http.Transport{TLSClientConfig: tlsConfig}
	}
}

func stubPairFolderHooks(t *testing.T, lock, checkFolder func(string) error, checkFile func(string, string) error) {
	t.Helper()
	oldLock, oldCheckFolder, oldCheckFile := lockConfigFolder, checkConfigFolder, checkConfigFile
	t.Cleanup(func() {
		lockConfigFolder, checkConfigFolder, checkConfigFile = oldLock, oldCheckFolder, oldCheckFile
	})
	if lock != nil {
		lockConfigFolder = lock
	}
	if checkFolder != nil {
		checkConfigFolder = checkFolder
	}
	if checkFile != nil {
		checkConfigFile = checkFile
	}
}

func TestPairRefusesConfigFolderFailingRule(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing bool
	}{
		{"existing config stays unchanged", true},
		{"no config stays absent", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			requests := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requests++
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(pairExchangeResponse{PrintPCID: "pc-test", PrinterID: "printer-test", Token: "pair-test-token"})
			}))
			defer server.Close()
			trustPairTestServer(t, server)
			dir := t.TempDir()
			configPath := filepath.Join(dir, "print-pc.json")
			original := []byte(`{"service_url":"https://kept.example","print_pc_id":"kept-pc","token":"kept-token","queue":"Kept","printer_id":"kept-printer","temp_dir":"/tmp/kept","timeout_minutes":9,"poll_seconds":9}`)
			if tc.existing {
				if err := os.WriteFile(configPath, original, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			lockCalls := 0
			stubPairFolderHooks(t,
				func(dir string) error {
					lockCalls++
					return nil
				},
				func(dir string) error {
					return errors.New("the config folder is owned by an account other than SYSTEM or Administrators")
				},
				nil,
			)
			err := pairPrintPC(context.Background(), server.URL, "23456-789AB", configPath, "", "", false)
			if err == nil {
				t.Fatal("pairing into a folder failing the rule returned nil")
			}
			if !strings.Contains(err.Error(), "owned by an account other than SYSTEM") {
				t.Fatalf("pairing error = %v, want the plain folder rule message", err)
			}
			if strings.Contains(err.Error(), "pair-test-token") || strings.Contains(err.Error(), "23456-789AB") {
				t.Fatalf("pairing error leaked a code or token: %v", err)
			}
			mu.Lock()
			sent := requests
			mu.Unlock()
			if sent != 0 {
				t.Fatalf("pair exchange was sent %d times before the folder rule passed", sent)
			}
			if lockCalls != 0 {
				t.Errorf("lock ran %d times for a folder that failed the rule, want 0", lockCalls)
			}
			if tc.existing {
				after, readErr := os.ReadFile(configPath)
				if readErr != nil || string(after) != string(original) {
					t.Fatalf("config changed after folder refusal: %q %v", after, readErr)
				}
			} else if _, statErr := os.Stat(configPath); !os.IsNotExist(statErr) {
				t.Fatalf("config file was created after folder refusal: %v", statErr)
			}
		})
	}
}

func TestPairLocksAndChecksFolderBeforePost(t *testing.T) {
	var mu sync.Mutex
	var steps []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		steps = append(steps, "request")
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(pairExchangeResponse{PrintPCID: "pc-test", PrinterID: "printer-test", Token: "pair-test-token"})
	}))
	defer server.Close()
	trustPairTestServer(t, server)
	dir := t.TempDir()
	configPath := filepath.Join(dir, "print-pc.json")
	oldLock, oldCheckFolder := lockConfigFolder, checkConfigFolder
	t.Cleanup(func() {
		lockConfigFolder, checkConfigFolder = oldLock, oldCheckFolder
	})
	lockConfigFolder = func(dir string) error {
		mu.Lock()
		steps = append(steps, "lock")
		mu.Unlock()
		return os.MkdirAll(dir, 0o700)
	}
	checkConfigFolder = func(dir string) error {
		mu.Lock()
		steps = append(steps, "check")
		mu.Unlock()
		return nil
	}
	if err := pairPrintPC(context.Background(), server.URL, "23456-789AB", configPath, "", "", false); err != nil {
		t.Fatalf("pairPrintPC() = %v", err)
	}
	mu.Lock()
	got := append([]string(nil), steps...)
	mu.Unlock()
	lockIndex := -1
	checkIndex := -1
	requestIndex := -1
	for i, step := range got {
		switch step {
		case "lock":
			if lockIndex < 0 {
				lockIndex = i
			}
		case "check":
			if lockIndex >= 0 && checkIndex < 0 {
				checkIndex = i
			}
		case "request":
			requestIndex = i
		}
	}
	if lockIndex < 0 || checkIndex < 0 || requestIndex < 0 {
		t.Fatalf("steps = %v, want a lock, a check after the lock and the request", got)
	}
	if !(lockIndex < checkIndex && checkIndex < requestIndex) {
		t.Fatalf("steps = %v, want lock (%d), then check (%d), then request (%d)", got, lockIndex, checkIndex, requestIndex)
	}
	if got[0] != "check" {
		t.Errorf("steps = %v, want the folder rule checked before locking", got)
	}
}

func writeUntrustedConfig(t *testing.T, path string) {
	t.Helper()
	missingCA := filepath.Join(filepath.Dir(path), "planted-ca.pem")
	cfg := Config{
		CAFile:         missingCA,
		TimeoutMinutes: 8,
		PollSeconds:    12,
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPairIgnoresUntrustedExistingConfig(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, configPath, dir string)
	}{
		{
			name: "config file fails rule",
			setup: func(t *testing.T, configPath, dir string) {
				writeUntrustedConfig(t, configPath)
				checkFile := checkConfigFile
				t.Cleanup(func() { checkConfigFile = checkFile })
				checkConfigFile = func(path, dir string) error {
					if strings.EqualFold(filepath.Clean(path), filepath.Clean(configPath)) {
						return errors.New("config file is owned by an account other than SYSTEM or Administrators")
					}
					return checkFile(path, dir)
				}
			},
		},
		{
			name: "config file is a link",
			setup: func(t *testing.T, configPath, dir string) {
				realPath := filepath.Join(dir, "real-config.json")
				writeUntrustedConfig(t, realPath)
				if runtime.GOOS != "windows" {
					if err := os.Symlink(realPath, configPath); err == nil {
						return
					}
				}
				writeUntrustedConfig(t, configPath)
				checkFile := checkConfigFile
				t.Cleanup(func() { checkConfigFile = checkFile })
				checkConfigFile = func(path, dir string) error {
					if strings.EqualFold(filepath.Clean(path), filepath.Clean(configPath)) {
						return errors.New("config file is a link")
					}
					return checkFile(path, dir)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			requests := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requests++
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(pairExchangeResponse{PrintPCID: "pc-test", PrinterID: "printer-test", Token: "pair-test-token"})
			}))
			defer server.Close()
			trustPairTestServer(t, server)
			dir := t.TempDir()
			configPath := filepath.Join(dir, "print-pc.json")
			tc.setup(t, configPath, dir)
			if err := pairPrintPC(context.Background(), server.URL, "23456-789AB", configPath, "", "", false); err != nil {
				t.Fatalf("pairPrintPC() = %v", err)
			}
			mu.Lock()
			sent := requests
			mu.Unlock()
			if sent != 1 {
				t.Fatalf("pair requests = %d, want 1", sent)
			}
			cfg, err := LoadConfig(configPath)
			if err != nil {
				t.Fatalf("LoadConfig() = %v", err)
			}
			if cfg.CAFile != "" {
				t.Errorf("saved ca_file = %q, want empty; the untrusted config was trusted", cfg.CAFile)
			}
			if cfg.Token != "pair-test-token" || cfg.TimeoutMinutes != 30 || cfg.PollSeconds != 25 {
				t.Errorf("saved config = %+v, want a fresh config with defaults", cfg)
			}
		})
	}
}
