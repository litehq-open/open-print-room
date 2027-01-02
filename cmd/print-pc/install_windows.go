//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const installDir = `C:\Program Files\Open Print Room`

type commandRunner func(context.Context, string, ...string) ([]byte, error)

var runWindowsCommand commandRunner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func installPlatform(configPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dataDir := filepath.Dir(configPath)
	cfg, err := LoadConfig(configPath)
	if err != nil { return errors.New("configuration is not ready for installation") }
	if err := secureFolder(dataDir); err != nil { return err }
	if err := secureFolder(installDir); err != nil { return err }
	source, err := os.Executable()
	if err != nil { return errors.New("cannot locate print-pc executable") }
	target := filepath.Join(installDir, "print-pc.exe")
	if filepath.Clean(source) != filepath.Clean(target) {
		in, err := os.Open(source); if err != nil { return errors.New("cannot read print-pc executable") }; defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o700); if err != nil { return errors.New("cannot write print-pc executable") }
		_, copyErr := out.ReadFrom(in); closeErr := out.Close(); if copyErr != nil || closeErr != nil { return errors.New("cannot copy print-pc executable") }
	}
	if err := secureFolder(filepath.Join(dataDir, "tmp")); err != nil { return err }
	if err := secureFolder(filepath.Join(dataDir, "logs")); err != nil { return err }
	if err := secureFolder(cfg.TempDir); err != nil { return err }
	journalPath := strings.TrimSpace(cfg.JournalPath)
	if journalPath == "" { journalPath = filepath.Join(dataDir, "journal.json") }
	if err := secureFolder(filepath.Dir(journalPath)); err != nil { return err }
	if err := applyACL(ctx, target, false); err != nil { return err }
	if err := applyACL(ctx, configPath, false); err != nil { return err }
	bin := `"` + target + `" -config "` + configPath + `"`
	if _, err := runWindowsCommand(ctx, "sc.exe", "create", serviceName, "binPath=", bin, "start=", "auto"); err != nil {
		// Existing service is the repeat case. Replace its command line safely.
		if _, changeErr := runWindowsCommand(ctx, "sc.exe", "config", serviceName, "binPath=", bin, "start=", "auto"); changeErr != nil { return errors.New("cannot register print-pc service") }
	}
	wasEnabled, err := printLogEnabled(ctx)
	if err != nil { return err }
	if _, err := runWindowsCommand(ctx, wevtutilPath(), "sl", printServiceLog, "/e:true"); err != nil { return errors.New("cannot enable print service operational log") }
	statePath := installStatePath()
	if err := secureFolder(filepath.Dir(statePath)); err != nil { return err }
	if _, statErr := os.Stat(statePath); os.IsNotExist(statErr) {
		state := "enabled-by-install\n"; if wasEnabled { state = "already-enabled\n" }
		if err := os.WriteFile(statePath, []byte(state), 0o600); err != nil { return errors.New("cannot save event log state") }
	}
	if err := applyACL(ctx, statePath, false); err != nil { return err }
	if _, err := runWindowsCommand(ctx, "sc.exe", "start", serviceName); err != nil {
		out, queryErr := runWindowsCommand(ctx, "sc.exe", "query", serviceName)
		if queryErr != nil || !strings.Contains(strings.ToLower(string(out)), "running") { return errors.New("cannot start print-pc service") }
	}
	return nil
}

func uninstallPlatform() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second); defer cancel()
	_, _ = runWindowsCommand(ctx, "sc.exe", "stop", serviceName)
	if _, err := runWindowsCommand(ctx, "sc.exe", "delete", serviceName); err != nil {
		out, queryErr := runWindowsCommand(ctx, "sc.exe", "query", serviceName)
		if queryErr == nil && !strings.Contains(strings.ToLower(string(out)), "1060") { return errors.New("cannot remove print-pc service") }
	}
	statePath := installStatePath()
	state, err := os.ReadFile(statePath)
	if os.IsNotExist(err) { return nil }
	if err != nil { return errors.New("cannot read saved print service log state") }
	if strings.TrimSpace(string(state)) == "enabled-by-install" {
		if _, err := runWindowsCommand(ctx, wevtutilPath(), "sl", printServiceLog, "/e:false"); err != nil { return errors.New("cannot restore print service operational log state") }
	}
	_ = os.Remove(statePath)
	return nil
}

func installStatePath() string {
	root := os.Getenv("ProgramData")
	if root == "" { root = `C:\ProgramData` }
	return filepath.Join(root, "Open Print Room", "print-pc-install-state")
}

func secureFolder(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil { return errors.New("cannot create protected data folder") }
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second); defer cancel()
	return applyACL(ctx, path, true)
}

func applyACL(ctx context.Context, path string, directory bool) error {
	_ = directory
	args := []string{path, "/inheritance:r", "/grant:r", "*S-1-5-18:(F)", "*S-1-5-32-544:(F)"}
	args = append(args, "/setowner", "*S-1-5-18")
	if _, err := runWindowsCommand(ctx, "icacls.exe", args...); err != nil { return fmt.Errorf("cannot secure print-pc permissions") }
	return nil
}

func printLogEnabled(ctx context.Context) (bool, error) {
	out, err := runWindowsCommand(ctx, wevtutilPath(), "gl", printServiceLog)
	if err != nil { return false, errors.New("cannot read print service operational log state") }
	return strings.Contains(strings.ToLower(string(out)), "enabled: true"), nil
}
