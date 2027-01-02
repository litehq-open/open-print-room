package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func validConfigMap() map[string]any {
	return map[string]any{
		"service_url":     "https://prints.harbour-house.example",
		"print_pc_id":     "harbour-front-pc",
		"token":           "test-token-abc123",
		"queue":           "Harbour Front",
		"printer_id":      "harbour-front",
		"temp_dir":        os.TempDir(),
		"timeout_minutes": 5,
		"poll_seconds":    5,
	}
}

func writeConfigMap(t *testing.T, m map[string]any) string {
	t.Helper()
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	path := filepath.Join(t.TempDir(), "print-pc.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestResolveConfigPathsWindowsServiceLayout(t *testing.T) {
	config := filepath.Join(t.TempDir(), "settings", "print-pc.json")
	input := Config{
		TempDir:     "tmp",
		JournalPath: filepath.Join("state", "journal.json"),
		CAFile:      "ca.pem",
	}
	cfg, err := resolveConfigPathsForService(config, input, true)
	if err != nil {
		t.Fatal(err)
	}
	base, err := filepath.Abs(filepath.Dir(config))
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]string{
		"temp": cfg.TempDir, "journal": cfg.JournalPath, "ca": cfg.CAFile,
	} {
		if !filepath.IsAbs(got) || !strings.HasPrefix(got, base+string(os.PathSeparator)) {
			t.Errorf("%s path = %q, want absolute path under %q", name, got, base)
		}
	}
}

func TestResolveConfigPathsKeepsNonWindowsRelativePaths(t *testing.T) {
	config := filepath.Join(t.TempDir(), "settings", "print-pc.json")
	input := Config{TempDir: "tmp", JournalPath: filepath.Join("state", "journal.json"), CAFile: "ca.pem"}
	got, err := resolveConfigPathsForService(config, input, false)
	if err != nil {
		t.Fatal(err)
	}
	if got != input {
		t.Errorf("resolveConfigPathsForService(non-Windows) = %#v, want %#v", got, input)
	}
}

func TestResolveConfigPathsUsesPlatformBehaviour(t *testing.T) {
	config := filepath.Join(t.TempDir(), "settings", "print-pc.json")
	input := Config{TempDir: "tmp", JournalPath: filepath.Join("state", "journal.json"), CAFile: "ca.pem"}
	got, err := resolveConfigPaths(config, input)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if got != input {
			t.Errorf("resolveConfigPaths() = %#v, want unchanged relative paths %#v", got, input)
		}
		return
	}
	base, err := filepath.Abs(filepath.Dir(config))
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"temp": got.TempDir, "journal": got.JournalPath, "ca": got.CAFile} {
		if !filepath.IsAbs(value) || !strings.HasPrefix(value, base+string(os.PathSeparator)) {
			t.Errorf("%s path = %q, want absolute path under %q", name, value, base)
		}
	}
}

func TestLoadConfigValid(t *testing.T) {
	path := writeConfigMap(t, validConfigMap())
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.ServiceURL != "https://prints.harbour-house.example" {
		t.Errorf("ServiceURL = %q", cfg.ServiceURL)
	}
	if cfg.PrintPCID != "harbour-front-pc" || cfg.Token != "test-token-abc123" {
		t.Errorf("PrintPCID/Token = %q/%q", cfg.PrintPCID, cfg.Token)
	}
	if cfg.Queue != "Harbour Front" || cfg.PrinterID != "harbour-front" {
		t.Errorf("Queue/PrinterID = %q/%q", cfg.Queue, cfg.PrinterID)
	}
	if cfg.TimeoutMinutes != 5 || cfg.PollSeconds != 5 {
		t.Errorf("TimeoutMinutes/PollSeconds = %d/%d", cfg.TimeoutMinutes, cfg.PollSeconds)
	}

	// ca_file is optional.
	m := validConfigMap()
	m["ca_file"] = "/tmp/test-ca.pem"
	path = writeConfigMap(t, m)
	cfg, err = LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig(with ca_file) error = %v", err)
	}
	if cfg.CAFile != "/tmp/test-ca.pem" {
		t.Errorf("CAFile = %q, want /tmp/test-ca.pem", cfg.CAFile)
	}
}

func TestLoadConfigMissingFields(t *testing.T) {
	required := []string{
		"service_url",
		"print_pc_id",
		"token",
		"queue",
		"printer_id",
		"temp_dir",
		"timeout_minutes",
		"poll_seconds",
	}
	for _, field := range required {
		m := validConfigMap()
		delete(m, field)
		path := writeConfigMap(t, m)
		_, err := LoadConfig(path)
		if err == nil {
			t.Errorf("LoadConfig(without %s) = nil error, want error", field)
			continue
		}
		if !strings.Contains(err.Error(), field) {
			t.Errorf("LoadConfig(without %s) error = %q, want it to name %s", field, err, field)
		}
	}

	stringFields := []string{"service_url", "print_pc_id", "token", "queue", "printer_id", "temp_dir"}
	for _, field := range stringFields {
		m := validConfigMap()
		m[field] = "   "
		path := writeConfigMap(t, m)
		_, err := LoadConfig(path)
		if err == nil {
			t.Errorf("LoadConfig(%s blank) = nil error, want error", field)
			continue
		}
		if !strings.Contains(err.Error(), field) {
			t.Errorf("LoadConfig(%s blank) error = %q, want it to name %s", field, err, field)
		}
	}
}

func TestLoadConfigBadURL(t *testing.T) {
	bad := []string{
		"http://prints.harbour-house.example",
		"ftp://prints.harbour-house.example",
		"prints.harbour-house.example",
		"https://",
		"https://:8443",
		"https://user:pass@prints.harbour-house.example",
		"https://prints.harbour-house.example/?a=1",
		"https://prints.harbour-house.example/#frag",
	}
	for _, raw := range bad {
		m := validConfigMap()
		m["service_url"] = raw
		path := writeConfigMap(t, m)
		_, err := LoadConfig(path)
		if err == nil {
			t.Errorf("LoadConfig(service_url=%q) = nil error, want error", raw)
			continue
		}
		if !strings.Contains(err.Error(), "service_url") {
			t.Errorf("LoadConfig(service_url=%q) error = %q, want it to name service_url", raw, err)
		}
	}
}

func TestLoadConfigValidURLs(t *testing.T) {
	good := []string{
		"https://prints.harbour-house.example",
		"https://prints.harbour-house.example:8443",
		"https://prints.harbour-house.example/prefix",
		"https://127.0.0.1:8443",
	}
	for _, raw := range good {
		m := validConfigMap()
		m["service_url"] = raw
		path := writeConfigMap(t, m)
		if _, err := LoadConfig(path); err != nil {
			t.Errorf("LoadConfig(service_url=%q) error = %v, want nil", raw, err)
		}
	}
}

func TestLoadConfigInvalidValues(t *testing.T) {
	cases := []struct {
		field string
		value any
	}{
		{"timeout_minutes", -1},
		{"poll_seconds", -1},
		{"poll_seconds", 31},
		{"token", "token with spaces"},
		{"token", "token\nline"},
	}
	for _, tc := range cases {
		m := validConfigMap()
		m[tc.field] = tc.value
		path := writeConfigMap(t, m)
		_, err := LoadConfig(path)
		if err == nil {
			t.Errorf("LoadConfig(%s=%v) = nil error, want error", tc.field, tc.value)
			continue
		}
		if !strings.Contains(err.Error(), tc.field) {
			t.Errorf("LoadConfig(%s=%v) error = %q, want it to name %s", tc.field, tc.value, err, tc.field)
		}
	}

	m := validConfigMap()
	m["unknown_field"] = true
	path := writeConfigMap(t, m)
	if _, err := LoadConfig(path); err == nil {
		t.Error("LoadConfig(unknown field) = nil error, want error")
	}
}

func TestLoadConfigBadJSONAndMissingFile(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte(`{"service_url":`), 0o600); err != nil {
		t.Fatalf("write bad config: %v", err)
	}
	if _, err := LoadConfig(bad); err == nil {
		t.Error("LoadConfig(bad JSON) = nil error, want error")
	}

	trailing := filepath.Join(dir, "trailing.json")
	if err := os.WriteFile(trailing, []byte(`{} {}`), 0o600); err != nil {
		t.Fatalf("write trailing config: %v", err)
	}
	if _, err := LoadConfig(trailing); err == nil {
		t.Error("LoadConfig(trailing data) = nil error, want error")
	}

	if _, err := LoadConfig(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("LoadConfig(missing file) = nil error, want error")
	}
}

func TestDefaultConfigPath(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ProgramData", dir)
	got := defaultConfigPath()
	want := filepath.Join(dir, "Open Print Room", "print-pc.json")
	if got != want {
		t.Errorf("defaultConfigPath() = %q, want %q", got, want)
	}
}

func TestNewClientValidation(t *testing.T) {
	base := Config{
		ServiceURL: "https://prints.harbour-house.example",
		PrintPCID:  "harbour-front-pc",
		Token:      "test-token-abc123",
	}
	cfg := base
	cfg.ServiceURL = "http://prints.harbour-house.example"
	if _, err := NewClient(cfg); err == nil {
		t.Error("NewClient(http URL) = nil error, want error")
	}

	cfg = base
	cfg.CAFile = filepath.Join(t.TempDir(), "missing-ca.pem")
	if _, err := NewClient(cfg); err == nil {
		t.Error("NewClient(missing ca_file) = nil error, want error")
	}

	caPath := filepath.Join(t.TempDir(), "bad-ca.pem")
	if err := os.WriteFile(caPath, []byte("not a certificate"), 0o600); err != nil {
		t.Fatalf("write bad ca: %v", err)
	}
	cfg = base
	cfg.CAFile = caPath
	if _, err := NewClient(cfg); err == nil {
		t.Error("NewClient(invalid ca_file) = nil error, want error")
	}

	cfg = base
	if _, err := NewClient(cfg); err != nil {
		t.Errorf("NewClient(valid config) error = %v, want nil", err)
	}
}
