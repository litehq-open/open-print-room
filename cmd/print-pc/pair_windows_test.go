//go:build windows

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestPairLocksNewConfigFolderWithRealACL(t *testing.T) {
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
	root := t.TempDir()
	t.Setenv("ProgramData", root)
	configDir := filepath.Join(root, "Open Print Room")
	configPath := filepath.Join(configDir, "print-pc.json")
	if err := pairPrintPC(context.Background(), server.URL, "23456-789AB", configPath, "Local queue", "Desk", false); err != nil {
		t.Fatalf("pairPrintPC() = %v", err)
	}
	mu.Lock()
	sent := requests
	mu.Unlock()
	if sent != 1 {
		t.Fatalf("pair requests = %d, want 1", sent)
	}
	if err := CheckTokenFileACL(configDir); err != nil {
		t.Fatalf("config folder ACL = %v\n%s", err, icaclsListing(configDir))
	}
	assertOnlySystemAndAdministrators(t, configDir)
	if err := CheckTokenFileACL(configPath); err != nil {
		t.Fatalf("config file ACL = %v\n%s", err, icaclsListing(configPath))
	}
	assertOnlySystemAndAdministrators(t, configPath)
}

func TestPairRefusesFolderOwnedByNormalUserBeforeRequest(t *testing.T) {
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
	root := t.TempDir()
	t.Setenv("ProgramData", root)
	configDir := filepath.Join(root, "Open Print Room")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(configDir, "print-pc.json")
	original := []byte(`{"ca_file":"C:\\planted\\ca.pem"}`)
	if err := os.WriteFile(configPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	setOwner(t, configDir, "*S-1-5-32-545")
	err := pairPrintPC(context.Background(), server.URL, "23456-789AB", configPath, "", "", false)
	if err == nil || !strings.Contains(err.Error(), "owned by an account other than SYSTEM") {
		t.Fatalf("pairPrintPC() = %v, want owner refusal", err)
	}
	mu.Lock()
	sent := requests
	mu.Unlock()
	if sent != 0 {
		t.Fatalf("pair requests = %d, want 0", sent)
	}
	after, readErr := os.ReadFile(configPath)
	if readErr != nil || string(after) != string(original) {
		t.Fatalf("config changed after refusal: %q %v", after, readErr)
	}
}

func TestPairRefusesJunctionConfigFolderBeforeRequest(t *testing.T) {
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
	root := t.TempDir()
	t.Setenv("ProgramData", root)
	dataDir := filepath.Join(root, "Open Print Room")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "target")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dataDir, "junction")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v: %s", err, out)
	}
	configPath := filepath.Join(link, "print-pc.json")
	err := pairPrintPC(context.Background(), server.URL, "23456-789AB", configPath, "", "", false)
	if err == nil || !strings.Contains(err.Error(), "is a link") {
		t.Fatalf("pairPrintPC() = %v, want link refusal", err)
	}
	mu.Lock()
	sent := requests
	mu.Unlock()
	if sent != 0 {
		t.Fatalf("pair requests = %d, want 0", sent)
	}
	if _, statErr := os.Stat(filepath.Join(target, "print-pc.json")); !os.IsNotExist(statErr) {
		t.Fatalf("config file was written through the junction: %v", statErr)
	}
}

func TestPairRefusesConfigFolderOutsideInstallRootsWithRealACL(t *testing.T) {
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
	t.Setenv("ProgramData", t.TempDir())
	outside := t.TempDir()
	configDir := filepath.Join(outside, "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	setOwner(t, configDir, "*S-1-5-32-544")
	configPath := filepath.Join(configDir, "print-pc.json")
	original := []byte(`{"ca_file":"C:\\planted\\ca.pem"}`)
	if err := os.WriteFile(configPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	before := icaclsListing(configDir)
	err := pairPrintPC(context.Background(), server.URL, "23456-789AB", configPath, "", "", false)
	if err == nil || !strings.Contains(err.Error(), "must be inside one of those folders") {
		t.Fatalf("pairPrintPC() = %v, want the install roots refusal", err)
	}
	if strings.Contains(err.Error(), "23456-789AB") {
		t.Fatalf("pairing error leaked the code: %v", err)
	}
	mu.Lock()
	sent := requests
	mu.Unlock()
	if sent != 0 {
		t.Fatalf("pair requests = %d, want 0", sent)
	}
	after := icaclsListing(configDir)
	if after != before {
		t.Fatalf("config folder ACL changed after roots refusal:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	got, readErr := os.ReadFile(configPath)
	if readErr != nil || string(got) != string(original) {
		t.Fatalf("config changed after roots refusal: %q %v", got, readErr)
	}
}
