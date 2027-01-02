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
		root, dir := pairTestConfigFolder(t)
		caPath := filepath.Join(root, "ca.pem")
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
			root, dir := pairTestConfigFolder(t)
			caPath := filepath.Join(root, "ca.pem")
			_ = os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600)
			configPath := filepath.Join(dir, "config.json")
			original, err := json.Marshal(Config{
				ServiceURL:     "https://kept.example",
				PrintPCID:      "kept-pc",
				Token:          "kept-token",
				Queue:          "Kept",
				PrinterID:      "kept-printer",
				CAFile:         caPath,
				TempDir:        "/tmp/kept",
				TimeoutMinutes: 9,
				PollSeconds:    9,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(configPath, original, 0600); err != nil {
				t.Fatal(err)
			}
			err = pairPrintPC(context.Background(), server.URL, "bad", configPath, "", "", false)
			if err == nil {
				t.Fatal("pairing failure returned nil")
			}
			if strings.Contains(err.Error(), "private detail") || strings.Contains(err.Error(), "token") {
				t.Fatalf("error leaked server detail: %v", err)
			}
			if err.Error() != "pairing code is not valid or could not be used" {
				t.Errorf("pairing failure error = %q, want the plain old message", err.Error())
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
		root, dir := pairTestConfigFolder(t)
		caPath := filepath.Join(root, "ca.pem")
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

func TestPairPrintPCPrinterNameRefusedOn400(t *testing.T) {
	cases := []struct {
		name           string
		serviceMessage string
		queue          string
		want           []string
		reject         []string
	}{
		{
			name:           "printer name refused",
			serviceMessage: "The printer name was refused. Use only letters, digits, space and -_.()/&, at most 60 characters.",
			queue:          "HP LaserJet [5A2F]",
			want:           []string{"printer name", "letters, digits, space and -_.()/&", "-name", "pairing code was not used", "still good"},
		},
		{
			name:           "different 400 message included",
			serviceMessage: "The printer queue name is too long.",
			queue:          "Desk",
			want:           []string{"The printer queue name is too long.", "pairing code was not used", "still good"},
			reject:         []string{"printer name was refused"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]string{"code": "bad_request", "message": tc.serviceMessage},
				})
			}))
			defer server.Close()
			root, dir := pairTestConfigFolder(t)
			caPath := filepath.Join(root, "ca.pem")
			if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
				t.Fatal(err)
			}
			configPath := filepath.Join(dir, "config.json")
			original, err := json.Marshal(Config{
				ServiceURL:     "https://kept.example",
				PrintPCID:      "kept-pc",
				Token:          "kept-token",
				Queue:          "Kept",
				PrinterID:      "kept-printer",
				CAFile:         caPath,
				TempDir:        "/tmp/kept",
				TimeoutMinutes: 9,
				PollSeconds:    9,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(configPath, original, 0600); err != nil {
				t.Fatal(err)
			}
			err = pairPrintPC(context.Background(), server.URL, "23456-789AB", configPath, tc.queue, "", false)
			if err == nil {
				t.Fatal("pairing 400 returned nil")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("pairing 400 error = %q, want it to mention %q", err.Error(), want)
				}
			}
			for _, bad := range tc.reject {
				if strings.Contains(err.Error(), bad) {
					t.Errorf("pairing 400 error = %q, should not mention %q", err.Error(), bad)
				}
			}
			after, readErr := os.ReadFile(configPath)
			if readErr != nil || string(after) != string(original) {
				t.Fatalf("config was written on 400: %s %v", after, readErr)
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
	root := t.TempDir()
	t.Setenv("ProgramData", root)
	dataDir := filepath.Join(root, "Open Print Room")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(dataDir, "blocked")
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

func stubPairFolderHooks(t *testing.T, root, lock, checkFolder func(string) error, checkFile func(string, string) error) {
	t.Helper()
	oldRoot, oldLock, oldCheckFolder, oldCheckFile := checkConfigFolderRoot, lockConfigFolder, checkConfigFolder, checkConfigFile
	t.Cleanup(func() {
		checkConfigFolderRoot, lockConfigFolder, checkConfigFolder, checkConfigFile = oldRoot, oldLock, oldCheckFolder, oldCheckFile
	})
	if root != nil {
		checkConfigFolderRoot = root
	} else {
		checkConfigFolderRoot = func(string) error {
			return nil
		}
	}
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

func stubPairRootHook(t *testing.T) {
	t.Helper()
	old := checkConfigFolderRoot
	t.Cleanup(func() { checkConfigFolderRoot = old })
	checkConfigFolderRoot = func(string) error {
		return nil
	}
}

// pairTestConfigFolder makes a temporary ProgramData root with an "Open Print
// Room" config folder inside it, so the Windows install root check accepts the
// config folder on every platform.
func pairTestConfigFolder(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("ProgramData", root)
	configDir := filepath.Join(root, "Open Print Room")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return root, configDir
}

func capturePairStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	callErr := fn()
	_ = w.Close()
	os.Stdout = old
	out, readErr := io.ReadAll(r)
	_ = r.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	return string(out), callErr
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
				nil,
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
	stubPairRootHook(t)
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
			stubPairRootHook(t)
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

func TestPairRefusesConfigFolderOutsideInstallRoots(t *testing.T) {
	const refusal = "print-pc install only changes files inside C:\\Program Files\\Open Print Room and C:\\ProgramData\\Open Print Room, so the config file must be inside one of those folders"
	for _, tc := range []struct {
		name     string
		existing bool
	}{
		{"new folder is not created", false},
		{"existing config is unchanged", true},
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
			configDir := filepath.Join(dir, "outside")
			configPath := filepath.Join(configDir, "print-pc.json")
			original := []byte(`{"service_url":"https://kept.example","token":"kept-token","queue":"Kept"}`)
			if tc.existing {
				if err := os.MkdirAll(configDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(configPath, original, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			rootCalls := 0
			lockCalls := 0
			checkFolderCalls := 0
			checkFileCalls := 0
			stubPairFolderHooks(t,
				func(gotDir string) error {
					rootCalls++
					if filepath.Clean(gotDir) != filepath.Clean(configDir) {
						t.Errorf("root check dir = %q, want %q", gotDir, configDir)
					}
					return errors.New(refusal)
				},
				func(string) error {
					lockCalls++
					return nil
				},
				func(string) error {
					checkFolderCalls++
					return nil
				},
				func(string, string) error {
					checkFileCalls++
					return nil
				},
			)
			err := pairPrintPC(context.Background(), server.URL, "23456-789AB", configPath, "", "", false)
			if err == nil || err.Error() != refusal {
				t.Fatalf("pairPrintPC() = %v, want the plain install roots refusal", err)
			}
			if rootCalls != 1 {
				t.Errorf("root check calls = %d, want 1", rootCalls)
			}
			if lockCalls != 0 {
				t.Errorf("lock calls = %d, want 0", lockCalls)
			}
			if checkFolderCalls != 0 {
				t.Errorf("folder rule calls = %d, want 0", checkFolderCalls)
			}
			if checkFileCalls != 0 {
				t.Errorf("file rule calls = %d, want 0", checkFileCalls)
			}
			mu.Lock()
			sent := requests
			mu.Unlock()
			if sent != 0 {
				t.Errorf("pair requests = %d, want 0", sent)
			}
			if tc.existing {
				after, readErr := os.ReadFile(configPath)
				if readErr != nil || string(after) != string(original) {
					t.Fatalf("config changed after roots refusal: %q %v", after, readErr)
				}
			} else if _, statErr := os.Lstat(configDir); !os.IsNotExist(statErr) {
				t.Fatalf("config folder was created after roots refusal: %v", statErr)
			}
		})
	}
}

func TestPairRemovesConfigFolderOnlyWhenNewAndEmpty(t *testing.T) {
	for _, tc := range []struct {
		name      string
		preExists bool
		lockFile  bool
		wantGone  bool
	}{
		{"new empty folder is removed after failed lock", false, false, true},
		{"existing folder with file is left after failed lock", true, false, false},
		{"new folder with file is left after failed lock", false, true, false},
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
			configDir := filepath.Join(dir, "config")
			configPath := filepath.Join(configDir, "print-pc.json")
			keepPath := filepath.Join(configDir, "keep.txt")
			if tc.preExists {
				if err := os.MkdirAll(configDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(keepPath, []byte("keep"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			stubPairFolderHooks(t,
				nil,
				func(lockDir string) error {
					if err := os.MkdirAll(lockDir, 0o700); err != nil {
						return err
					}
					if tc.lockFile {
						if err := os.WriteFile(keepPath, []byte("keep"), 0o600); err != nil {
							return err
						}
					}
					return errors.New("config folder could not be secured")
				},
				func(string) error {
					return nil
				},
				nil,
			)
			err := pairPrintPC(context.Background(), server.URL, "23456-789AB", configPath, "", "", false)
			if err == nil || !strings.Contains(err.Error(), "config folder could not be secured") {
				t.Fatalf("pairPrintPC() = %v, want the lock failure", err)
			}
			mu.Lock()
			sent := requests
			mu.Unlock()
			if sent != 0 {
				t.Fatalf("pair requests = %d, want 0", sent)
			}
			_, statErr := os.Lstat(configDir)
			if tc.wantGone {
				if !os.IsNotExist(statErr) {
					t.Fatalf("config folder still exists after failed lock: %v", statErr)
				}
				return
			}
			if statErr != nil {
				t.Fatalf("config folder was removed after failed lock: %v", statErr)
			}
			if _, keepErr := os.Stat(keepPath); keepErr != nil {
				t.Fatalf("file in config folder was removed after failed lock: %v", keepErr)
			}
		})
	}
}

func TestPairPrintsOldConfigIgnoredLine(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configData string
		failRule   bool
		wantLine   bool
	}{
		{"failing rule prints one line with path", `{"token":"old-secret-token","ca_file":"planted.pem"}`, true, true},
		{"no config prints no ignored line", "", false, false},
		{"accepted config prints no ignored line", `{"token":"old-secret-token"}`, false, false},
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
			configDir := filepath.Join(dir, "config")
			if err := os.MkdirAll(configDir, 0o700); err != nil {
				t.Fatal(err)
			}
			configPath := filepath.Join(configDir, "print-pc.json")
			if tc.configData != "" {
				if err := os.WriteFile(configPath, []byte(tc.configData), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			checkFile := func(string, string) error {
				if tc.failRule {
					return errors.New("config file is owned by an account other than SYSTEM or Administrators")
				}
				return nil
			}
			stubPairFolderHooks(t,
				nil,
				func(lockDir string) error {
					return os.MkdirAll(lockDir, 0o700)
				},
				func(string) error {
					return nil
				},
				checkFile,
			)
			out, callErr := capturePairStdout(t, func() error {
				return pairPrintPC(context.Background(), server.URL, "23456-789AB", configPath, "", "", false)
			})
			if callErr != nil {
				t.Fatalf("pairPrintPC() = %v", callErr)
			}
			mu.Lock()
			sent := requests
			mu.Unlock()
			if sent != 1 {
				t.Fatalf("pair requests = %d, want 1", sent)
			}
			ignoredLines := []string{}
			for _, line := range strings.Split(out, "\n") {
				if strings.Contains(line, "Old config ignored") {
					ignoredLines = append(ignoredLines, line)
				}
			}
			if tc.wantLine {
				if len(ignoredLines) != 1 {
					t.Fatalf("stdout ignored lines = %q, want exactly one", out)
				}
				if !strings.Contains(ignoredLines[0], configPath) {
					t.Fatalf("ignored line = %q, want it to contain %q", ignoredLines[0], configPath)
				}
			} else if len(ignoredLines) != 0 {
				t.Fatalf("stdout ignored lines = %q, want none", out)
			}
			if strings.Contains(out, "old-secret-token") || strings.Contains(out, "pair-test-token") {
				t.Fatalf("stdout revealed a token or file content: %q", out)
			}
		})
	}
}
