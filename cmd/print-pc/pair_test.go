package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
			err := pairPrintPC(context.Background(), server.URL, "bad", configPath, "", "", false)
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
			dir := t.TempDir()
			caPath := filepath.Join(dir, "ca.pem")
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
