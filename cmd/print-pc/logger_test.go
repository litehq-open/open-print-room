package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoggerWritesAndRotates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "logs", "print-pc.log")
	logger, err := NewLogger(path, 200, 2)
	if err != nil {
		t.Fatalf("NewLogger() error = %v", err)
	}
	for i := 0; i < 20; i++ {
		logger.Info(fmt.Sprintf("message number %02d with some padding text", i))
	}
	logger.Close()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat current log: %v", err)
	}
	if info.Size() == 0 {
		t.Error("current log is empty")
	}
	if info.Size() > 400 {
		t.Errorf("current log size = %d, want bounded by rotation", info.Size())
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Errorf("rotated log missing: %v", err)
	}
	if _, err := os.Stat(path + ".2"); !os.IsNotExist(err) {
		t.Errorf("log .2 exists (err = %v), want only current and .1 with maxFiles 2", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read current log: %v", err)
	}
	if !strings.Contains(string(data), "message number") {
		t.Errorf("current log does not contain messages: %s", data)
	}
}

func TestLoggerRedactsSecrets(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "logs", "print-pc.log")
	const secret = "secret-token-9f2a"
	logger, err := NewLogger(path, logMaxBytes, logMaxFiles, secret)
	if err != nil {
		t.Fatalf("NewLogger() error = %v", err)
	}
	logger.Info("request failed with token " + secret)
	logger.Warn("multi\nline\rtoken " + secret)
	logger.Close()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	text := string(data)
	if strings.Contains(text, secret) {
		t.Errorf("log contains the secret:\n%s", text)
	}
	if !strings.Contains(text, "[redacted]") {
		t.Errorf("log does not show redaction:\n%s", text)
	}
	if strings.Contains(text, "multi\nline") {
		t.Errorf("log contains an embedded newline:\n%s", text)
	}
}
