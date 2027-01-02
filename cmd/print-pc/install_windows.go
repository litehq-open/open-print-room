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

// installDir and executablePath are variables so tests can point the
// installer at temporary paths.
var (
	installDir     = `C:\Program Files\Open Print Room`
	executablePath = os.Executable
)

type commandRunner func(context.Context, string, ...string) ([]byte, error)

var runWindowsCommand commandRunner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func installPlatform(configPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	configPath, err := filepath.Abs(configPath)
	if err != nil {
		return errors.New("cannot resolve print-pc config path")
	}
	dataDir := filepath.Dir(configPath)
	cfg, err := LoadConfig(configPath)
	if err != nil { return errors.New("configuration is not ready for installation") }
	cfg, err = resolveConfigPaths(configPath, cfg)
	if err != nil { return errors.New("cannot resolve config filesystem paths") }
	if err := secureFolder(dataDir); err != nil { return err }
	if err := secureFolder(installDir); err != nil { return err }
	source, err := executablePath()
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
	wasEnabled, err := printLogEnabled(ctx)
	if err != nil { return err }
	statePath := installStatePath()
	if err := secureFolder(filepath.Dir(statePath)); err != nil { return err }
	stateExisted := false
	if _, statErr := os.Stat(statePath); statErr == nil {
		stateExisted = true
	} else if !os.IsNotExist(statErr) {
		return errors.New("cannot read saved print service log state")
	}
	if !stateExisted {
		state := "enabled-by-install\n"; if wasEnabled { state = "already-enabled\n" }
		if err := writeInstallState(statePath, []byte(state)); err != nil { return errors.New("cannot save event log state") }
	}
	if err := applyACL(ctx, statePath, false); err != nil {
		if !stateExisted { _ = os.Remove(statePath) }
		return installFailure("cannot secure saved print service log state", statePath)
	}

	serviceCreated := false
	logChanged := false
	var priorService *serviceConfig
	rollback := func(cause error) error {
		rollbackInstall(ctx, runWindowsCommand, serviceCreated, priorService, logChanged, wasEnabled, stateExisted, statePath)
		return installFailure(cause.Error(), statePath)
	}
	bin := serviceBinaryPath(target, configPath)
	if _, err := runWindowsCommand(ctx, "sc.exe", "create", serviceName, "binPath=", bin, "start=", "auto"); err != nil {
		priorService, err = queryServiceConfig(ctx, runWindowsCommand)
		if err != nil {
			if !stateExisted { _ = os.Remove(statePath) }
			return installFailure("cannot read existing print-pc service configuration", statePath)
		}
		if _, changeErr := runWindowsCommand(ctx, "sc.exe", "config", serviceName, "binPath=", bin, "start=", "auto"); changeErr != nil {
			return rollback(errors.New("cannot register print-pc service"))
		}
	} else {
		serviceCreated = true
	}
	if _, err := runWindowsCommand(ctx, wevtutilPath(), "sl", printServiceLog, "/e:true"); err != nil {
		return rollback(errors.New("cannot enable print service operational log"))
	}
	logChanged = !wasEnabled
	if _, err := runWindowsCommand(ctx, "sc.exe", "start", serviceName); err != nil {
		out, queryErr := runWindowsCommand(ctx, "sc.exe", "query", serviceName)
		if queryErr != nil || !strings.Contains(strings.ToLower(string(out)), "running") { return rollback(errors.New("cannot start print-pc service")) }
	}
	return nil
}

type serviceConfig struct {
	binPath string
	start   string
}

func queryServiceConfig(ctx context.Context, runner commandRunner) (*serviceConfig, error) {
	out, err := runner(ctx, "sc.exe", "qc", serviceName)
	if err != nil {
		return nil, err
	}
	config := &serviceConfig{}
	for _, line := range strings.Split(string(out), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "BINARY_PATH_NAME":
			config.binPath = strings.TrimSpace(value)
		case "START_TYPE":
			fields := strings.Fields(strings.TrimSpace(value))
			if len(fields) > 0 {
				switch fields[0] {
				case "2":
					if strings.Contains(strings.ToUpper(value), "DELAYED") {
						config.start = "delayed-auto"
					} else {
						config.start = "auto"
					}
				case "3":
					config.start = "demand"
				case "4":
					config.start = "disabled"
				case "0":
					config.start = "boot"
				case "1":
					config.start = "system"
				}
			}
		}
	}
	if config.binPath == "" || config.start == "" {
		return nil, errors.New("service configuration is incomplete")
	}
	return config, nil
}

func rollbackInstall(ctx context.Context, runner commandRunner, serviceCreated bool, priorService *serviceConfig, logChanged, wasEnabled, stateExisted bool, statePath string) {
	if serviceCreated {
		_, _ = runner(ctx, "sc.exe", "stop", serviceName)
		_, _ = runner(ctx, "sc.exe", "delete", serviceName)
	} else if priorService != nil {
		_, _ = runner(ctx, "sc.exe", "config", serviceName, "binPath=", priorService.binPath, "start=", priorService.start)
	}
	if logChanged && !wasEnabled {
		_, _ = runner(ctx, wevtutilPath(), "sl", printServiceLog, "/e:false")
	}
	if !stateExisted {
		_ = os.Remove(statePath)
	}
}

func serviceBinaryPath(target, configPath string) string {
	return `"` + target + `" -config "` + configPath + `"`
}

func writeInstallState(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".print-pc-state-*")
	if err != nil { return err }
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil { _ = tmp.Close(); return err }
	if err := tmp.Close(); err != nil { return err }
	return os.Rename(tmpName, path)
}

func installFailure(message, statePath string) error {
	return fmt.Errorf("%s; repair state: %s; if needed remove the print-pc service with `sc.exe delete %s` and restore the event log with `wevtutil.exe sl %s /e:false`", message, statePath, serviceName, printServiceLog)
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
	clean := filepath.Clean(path)
	var created []string
	for dir := clean; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(dir); err == nil {
			break
		} else if !os.IsNotExist(err) {
			return errors.New("cannot create protected data folder")
		}
		created = append(created, dir)
		if parent := filepath.Dir(dir); parent == dir {
			break
		}
	}
	if err := os.MkdirAll(clean, 0o700); err != nil { return errors.New("cannot create protected data folder") }
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second); defer cancel()
	if len(created) == 0 {
		return applyACL(ctx, clean, true)
	}
	for i := len(created) - 1; i >= 0; i-- {
		if err := applyACL(ctx, created[i], true); err != nil {
			return err
		}
	}
	return nil
}

func secureProtectedDirectory(path string) error {
	info, err := os.Stat(path)
	if err == nil {
		if !info.IsDir() {
			return fmt.Errorf("protected path is not a directory")
		}
		return CheckTokenFileACL(path)
	}
	if !os.IsNotExist(err) {
		return fmt.Errorf("cannot inspect protected directory")
	}
	return secureFolder(path)
}

func applyACL(ctx context.Context, path string, directory bool) error {
	permissions := "(F)"
	if directory {
		permissions = "(OI)(CI)(F)"
	}
	if out, err := runWindowsCommand(ctx, "icacls.exe", path, "/setowner", "*S-1-5-32-544"); err != nil {
		return fmt.Errorf("cannot set print-pc owner: %s", strings.ReplaceAll(strings.TrimSpace(string(out)), path, "<protected path>"))
	}
	if out, err := runWindowsCommand(ctx, "icacls.exe", path, "/reset"); err != nil {
		return fmt.Errorf("cannot reset print-pc permissions: %s", strings.ReplaceAll(strings.TrimSpace(string(out)), path, "<protected path>"))
	}
	args := []string{path, "/inheritance:r", "/grant:r", "*S-1-5-18:" + permissions, "*S-1-5-32-544:" + permissions}
	if out, err := runWindowsCommand(ctx, "icacls.exe", args...); err != nil { return fmt.Errorf("cannot set print-pc permissions: %s", strings.ReplaceAll(strings.TrimSpace(string(out)), path, "<protected path>")) }
	return nil
}

func printLogEnabled(ctx context.Context) (bool, error) {
	out, err := runWindowsCommand(ctx, wevtutilPath(), "gl", printServiceLog)
	if err != nil { return false, errors.New("cannot read print service operational log state") }
	return strings.Contains(strings.ToLower(string(out)), "enabled: true"), nil
}
