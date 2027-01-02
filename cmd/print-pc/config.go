package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Config is the print-pc configuration file, print-pc.json.
type Config struct {
	ServiceURL     string `json:"service_url"`
	PrintPCID      string `json:"print_pc_id"`
	Token          string `json:"token"`
	Queue          string `json:"queue"`
	PrinterID      string `json:"printer_id"`
	CAFile         string `json:"ca_file,omitempty"`
	TempDir        string `json:"temp_dir"`
	JournalPath    string `json:"journal_path,omitempty"`
	TimeoutMinutes int    `json:"timeout_minutes"`
	PollSeconds    int    `json:"poll_seconds"`
}

// resolveConfigPaths anchors paths for the Windows service layout. Other
// platforms retain paths relative to the process working directory.
func resolveConfigPaths(configPath string, cfg Config) (Config, error) {
	return resolveConfigPathsForService(configPath, cfg, runtime.GOOS == "windows")
}

func resolveConfigPathsForService(configPath string, cfg Config, windowsService bool) (Config, error) {
	if !windowsService {
		return cfg, nil
	}
	base, err := filepath.Abs(filepath.Dir(configPath))
	if err != nil {
		return Config{}, err
	}
	resolve := func(path string) string {
		if path == "" || filepath.IsAbs(path) {
			return path
		}
		return filepath.Join(base, path)
	}
	cfg.TempDir = resolve(cfg.TempDir)
	cfg.JournalPath = resolve(cfg.JournalPath)
	cfg.CAFile = resolve(cfg.CAFile)
	return cfg, nil
}

// LoadConfig reads and validates the config file at path.
func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("config is not valid: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return Config{}, errors.New("config has trailing data")
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks that every required field is present and usable.
func (c Config) Validate() error {
	if strings.TrimSpace(c.ServiceURL) == "" {
		return errors.New("service_url is required")
	}
	if err := validateServiceURL(c.ServiceURL); err != nil {
		return err
	}
	if strings.TrimSpace(c.PrintPCID) == "" {
		return errors.New("print_pc_id is required")
	}
	if c.Token == "" {
		return errors.New("token is required")
	}
	if strings.ContainsAny(c.Token, " \t\r\n") {
		return errors.New("token must not contain whitespace")
	}
	if strings.TrimSpace(c.Queue) == "" {
		return errors.New("queue is required")
	}
	if strings.TrimSpace(c.PrinterID) == "" {
		return errors.New("printer_id is required")
	}
	if strings.TrimSpace(c.TempDir) == "" {
		return errors.New("temp_dir is required")
	}
	if c.TimeoutMinutes == 0 {
		return errors.New("timeout_minutes is required")
	}
	if c.TimeoutMinutes < 0 {
		return errors.New("timeout_minutes must be greater than zero")
	}
	if c.PollSeconds == 0 {
		return errors.New("poll_seconds is required")
	}
	if c.PollSeconds < 1 || c.PollSeconds > 30 {
		return errors.New("poll_seconds must be between 1 and 30")
	}
	return nil
}

func validateServiceURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("service_url is not a valid URL")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return errors.New("service_url must use https")
	}
	if u.Host == "" || u.Hostname() == "" {
		return errors.New("service_url must include a host")
	}
	if u.User != nil {
		return errors.New("service_url must not include a username or password")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("service_url must not include a query or fragment")
	}
	return nil
}
