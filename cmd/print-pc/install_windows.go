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

// installDir, executablePath and removeOldExecutable are variables so tests
// can point the installer at temporary paths and drive cleanup failures.
var (
	installDir          = `C:\Program Files\Open Print Room`
	executablePath      = os.Executable
	removeOldExecutable = os.Remove
)

const (
	installTimeout      = 30 * time.Second
	rollbackTimeout     = 30 * time.Second
	startWaitTimeout    = 20 * time.Second
	stopWaitTimeout     = 20 * time.Second
	servicePollInterval = 250 * time.Millisecond
)

type commandRunner func(context.Context, string, ...string) ([]byte, error)

var runWindowsCommand commandRunner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func installPlatform(configPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), installTimeout)
	defer cancel()
	return installWithContext(ctx, configPath)
}

func installWithContext(ctx context.Context, configPath string) error {
	configPath, err := filepath.Abs(configPath)
	if err != nil {
		return errors.New("cannot resolve print-pc config path")
	}
	dataDir := filepath.Dir(configPath)
	installRoot, dataRoot, err := installRoots()
	if err != nil {
		return err
	}
	if err := checkProtectedPaths(installRoot, dataRoot, dataDir, configPath); err != nil {
		return err
	}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		return errors.New("configuration is not ready for installation")
	}
	cfg, err = resolveConfigPaths(configPath, cfg)
	if err != nil {
		return errors.New("cannot resolve config filesystem paths")
	}
	journalPath := strings.TrimSpace(cfg.JournalPath)
	if journalPath == "" {
		journalPath = filepath.Join(dataDir, "journal.json")
	}
	if err := checkInstallPaths(dataDir, cfg.TempDir, filepath.Dir(journalPath), installRoot, dataRoot); err != nil {
		return err
	}
	if err := secureFolder(dataDir); err != nil {
		return err
	}
	if err := secureFolder(installDir); err != nil {
		return err
	}
	if err := secureFolder(filepath.Join(dataDir, "tmp")); err != nil {
		return err
	}
	if err := secureFolder(filepath.Join(dataDir, "logs")); err != nil {
		return err
	}
	if err := secureFolder(cfg.TempDir); err != nil {
		return err
	}
	if err := secureFolder(filepath.Dir(journalPath)); err != nil {
		return err
	}
	if err := applyACL(ctx, configPath, false); err != nil {
		return err
	}
	// Re-check after locking so a swap during the lock is caught before
	// anything else is changed or copied.
	if err := checkProtectedPaths(installRoot, dataRoot, dataDir, configPath); err != nil {
		return err
	}
	source, err := executablePath()
	if err != nil {
		return errors.New("cannot locate print-pc executable")
	}
	target := filepath.Join(installDir, "print-pc.exe")
	newExecutable := filepath.Join(installDir, "print-pc.new.exe")
	oldExecutable := filepath.Join(installDir, "print-pc.old.exe")
	needExecutable := !samePath(source, target)
	replaced := false
	defer func() {
		if !replaced {
			_ = os.Remove(newExecutable)
		}
	}()
	if needExecutable {
		if err := copyExecutable(source, newExecutable); err != nil {
			return err
		}
	}
	executableToSecure := target
	if needExecutable {
		executableToSecure = newExecutable
	}
	if err := applyACL(ctx, executableToSecure, false); err != nil {
		return err
	}
	wasEnabled, err := printLogEnabled(ctx)
	if err != nil {
		return err
	}
	statePath := installStatePath()
	if err := secureFolder(filepath.Dir(statePath)); err != nil {
		return err
	}
	stateExisted := false
	if _, statErr := os.Stat(statePath); statErr == nil {
		stateExisted = true
	} else if !os.IsNotExist(statErr) {
		return errors.New("cannot read saved print service log state")
	}
	if !stateExisted {
		state := "enabled-by-install\n"
		if wasEnabled {
			state = "already-enabled\n"
		}
		if err := writeInstallState(statePath, []byte(state)); err != nil {
			return errors.New("cannot save event log state")
		}
	}
	if err := applyACL(ctx, statePath, false); err != nil {
		if !stateExisted {
			_ = os.Remove(statePath)
		}
		return installFailure("cannot secure saved print service log state", statePath)
	}

	serviceCreated := false
	serviceStarted := false
	serviceWasRunning := false
	logChanged := false
	backupReady := false
	var priorService *serviceConfig
	rollback := func(cause error) error {
		rolledBack := rollbackInstall(runWindowsCommand, installRollback{
			serviceCreated:    serviceCreated,
			priorService:      priorService,
			serviceWasRunning: serviceWasRunning,
			serviceStarted:    serviceStarted,
			logChanged:        logChanged,
			wasEnabled:        wasEnabled,
			stateExisted:      stateExisted,
			statePath:         statePath,
			targetPath:        target,
			oldPath:           oldExecutable,
			backupReady:       backupReady,
		})
		if rolledBack {
			return installRolledBack(cause.Error())
		}
		return installFailure(cause.Error(), statePath)
	}
	bin := serviceBinaryPath(target, configPath)
	if _, err := runWindowsCommand(ctx, "sc.exe", "create", serviceName, "binPath=", bin, "start=", "auto"); err != nil {
		priorService, err = queryServiceConfig(ctx, runWindowsCommand)
		if err != nil {
			if !stateExisted {
				_ = os.Remove(statePath)
			}
			return installFailure("cannot read existing print-pc service configuration", statePath)
		}
		running, stateErr := serviceIsRunning(ctx, runWindowsCommand)
		if stateErr != nil {
			return rollback(errors.New("cannot read print-pc service state"))
		}
		serviceWasRunning = running
		if running {
			if err := stopService(ctx, runWindowsCommand); err != nil {
				return rollback(errors.New("cannot stop the running print-pc service"))
			}
		}
		if _, changeErr := runWindowsCommand(ctx, "sc.exe", "config", serviceName, "binPath=", bin, "start=", "auto"); changeErr != nil {
			return rollback(errors.New("cannot register print-pc service"))
		}
	} else {
		serviceCreated = true
	}
	if needExecutable {
		_ = os.Remove(oldExecutable)
		if _, statErr := os.Stat(target); statErr == nil {
			if err := os.Rename(target, oldExecutable); err != nil {
				return rollback(errors.New("cannot move the previous print-pc executable"))
			}
			backupReady = true
		} else if !os.IsNotExist(statErr) {
			return rollback(errors.New("cannot inspect the previous print-pc executable"))
		}
		if err := os.Rename(newExecutable, target); err != nil {
			return rollback(errors.New("cannot replace the print-pc executable"))
		}
		replaced = true
	}
	if _, err := runWindowsCommand(ctx, wevtutilPath(), "sl", printServiceLog, "/e:true"); err != nil {
		return rollback(errors.New("cannot enable print service operational log"))
	}
	logChanged = !wasEnabled
	if _, err := runWindowsCommand(ctx, "sc.exe", "start", serviceName); err != nil {
		if running, queryErr := serviceIsRunning(ctx, runWindowsCommand); queryErr == nil && running {
			serviceStarted = true
		}
		return rollback(errors.New("cannot start print-pc service"))
	}
	serviceStarted = true
	if err := verifyServiceRunning(ctx, runWindowsCommand, bin); err != nil {
		return rollback(err)
	}
	if backupReady {
		// The previous executable is only a leftover now. The next install
		// removes it; failing to remove it does not undo a working install.
		_ = os.Remove(oldExecutable)
	}
	// Leftover renamed executables from an uninstall are best effort too.
	removeOldExecutables(installDir)
	return nil
}

// isOldExecutableName reports whether name is old-<16 hex digits>.exe. New
// names are always generated in lowercase; matching ignores case because
// Windows file names are case-insensitive.
func isOldExecutableName(name string) bool {
	lower := strings.ToLower(name)
	if !strings.HasPrefix(lower, "old-") || !strings.HasSuffix(lower, ".exe") {
		return false
	}
	hexPart := strings.TrimSuffix(strings.TrimPrefix(lower, "old-"), ".exe")
	if len(hexPart) != 16 {
		return false
	}
	for _, c := range hexPart {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// removeOldExecutables removes leftover old-<16 hex>.exe files directly in the
// install folder. It skips directories, links and anything that is not a plain
// regular file, and it never follows a link. A file that cannot be removed is
// left for the next install.
func removeOldExecutables(installRoot string) {
	entries, err := os.ReadDir(installRoot)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !isOldExecutableName(entry.Name()) {
			continue
		}
		path := filepath.Join(installRoot, entry.Name())
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		isLink, err := pathIsReparsePoint(path)
		if err != nil || isLink {
			continue
		}
		_ = removeOldExecutable(path)
	}
}

func copyExecutable(source, target string) error {
	in, err := os.Open(source)
	if err != nil {
		return errors.New("cannot read print-pc executable")
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o700)
	if err != nil {
		return errors.New("cannot write print-pc executable")
	}
	_, copyErr := out.ReadFrom(in)
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(target)
		return errors.New("cannot copy print-pc executable")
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

func parseServiceState(out []byte) string {
	for _, line := range strings.Split(string(out), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		if strings.TrimSpace(key) != "STATE" {
			continue
		}
		fields := strings.Fields(strings.TrimSpace(value))
		if len(fields) >= 2 {
			return strings.ToLower(fields[1])
		}
	}
	return ""
}

func queryServiceState(ctx context.Context, runner commandRunner) (string, error) {
	out, err := runner(ctx, "sc.exe", "query", serviceName)
	if err != nil {
		return "", err
	}
	state := parseServiceState(out)
	if state == "" {
		return "", errors.New("service state is not readable")
	}
	return state, nil
}

func serviceIsRunning(ctx context.Context, runner commandRunner) (bool, error) {
	state, err := queryServiceState(ctx, runner)
	if err != nil {
		return false, err
	}
	return state == "running", nil
}

func stopService(ctx context.Context, runner commandRunner) error {
	if _, err := runner(ctx, "sc.exe", "stop", serviceName); err != nil {
		return err
	}
	for {
		state, err := queryServiceState(ctx, runner)
		if err != nil {
			return err
		}
		switch state {
		case "stopped":
			return nil
		case "running", "stop_pending", "start_pending", "continue_pending", "pause_pending":
			// The service is still shutting down.
		default:
			return errors.New("service state is not readable")
		}
		if !sleepContext(ctx, servicePollInterval) {
			return ctx.Err()
		}
	}
}

// waitServiceStopped polls until the service is STOPPED or absent.
func waitServiceStopped(ctx context.Context, runner commandRunner) error {
	waitCtx, cancel := context.WithTimeout(ctx, stopWaitTimeout)
	defer cancel()
	for {
		out, err := runner(waitCtx, "sc.exe", "query", serviceName)
		if err != nil {
			if strings.Contains(strings.ToLower(string(out)), "1060") {
				return nil
			}
			return errors.New("cannot stop print-pc service")
		}
		state := parseServiceState(out)
		if state == "stopped" {
			return nil
		}
		if state == "" || !sleepContext(waitCtx, servicePollInterval) {
			return errors.New("cannot stop print-pc service")
		}
	}
}

func verifyServiceRunning(ctx context.Context, runner commandRunner, wantBin string) error {
	waitCtx, cancel := context.WithTimeout(ctx, startWaitTimeout)
	defer cancel()
	for {
		state, err := queryServiceState(waitCtx, runner)
		if err != nil {
			return errors.New("cannot read print-pc service state")
		}
		switch state {
		case "running":
			config, err := queryServiceConfig(waitCtx, runner)
			if err != nil {
				return errors.New("cannot read print-pc service configuration")
			}
			if config.binPath != wantBin {
				return errors.New("print-pc service is not running the new configuration")
			}
			return nil
		case "start_pending":
			// The service is still starting.
		case "stopped":
			return errors.New("print-pc service stopped after start")
		default:
			return errors.New("print-pc service is not running")
		}
		if !sleepContext(waitCtx, servicePollInterval) {
			return errors.New("print-pc service did not reach running")
		}
	}
}

type installRollback struct {
	serviceCreated    bool
	priorService      *serviceConfig
	serviceWasRunning bool
	serviceStarted    bool
	logChanged        bool
	wasEnabled        bool
	stateExisted      bool
	statePath         string
	targetPath        string
	oldPath           string
	backupReady       bool
}

func rollbackInstall(runner commandRunner, state installRollback) bool {
	ctx, cancel := context.WithTimeout(context.Background(), rollbackTimeout)
	defer cancel()
	ok := true
	if state.serviceCreated {
		if err := stopService(ctx, runner); err != nil {
			ok = false
		}
		if _, err := runner(ctx, "sc.exe", "delete", serviceName); err != nil {
			ok = false
		}
	} else if state.serviceStarted {
		if err := stopService(ctx, runner); err != nil {
			ok = false
		}
	}
	if state.backupReady {
		if err := os.Remove(state.targetPath); err != nil && !os.IsNotExist(err) {
			ok = false
		}
		if err := os.Rename(state.oldPath, state.targetPath); err != nil {
			ok = false
		}
	}
	if !state.serviceCreated && state.priorService != nil {
		if _, err := runner(ctx, "sc.exe", "config", serviceName, "binPath=", state.priorService.binPath, "start=", state.priorService.start); err != nil {
			ok = false
		}
		if state.serviceWasRunning {
			if _, err := runner(ctx, "sc.exe", "start", serviceName); err != nil {
				ok = false
			}
		}
	}
	if state.logChanged && !state.wasEnabled {
		if _, err := runner(ctx, wevtutilPath(), "sl", printServiceLog, "/e:false"); err != nil {
			ok = false
		}
	}
	if !state.stateExisted {
		if err := os.Remove(state.statePath); err != nil && !os.IsNotExist(err) {
			ok = false
		}
	}
	return ok
}

func serviceBinaryPath(target, configPath string) string {
	return `"` + target + `" -config "` + configPath + `"`
}

func writeInstallState(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".print-pc-state-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func installFailure(message, statePath string) error {
	return fmt.Errorf("%s; repair state: %s; if needed remove the print-pc service with `sc.exe delete %s` and restore the event log with `wevtutil.exe sl %s /e:false`", message, statePath, serviceName, printServiceLog)
}

func installRolledBack(message string) error {
	return fmt.Errorf("%s; the earlier version runs again", message)
}

func uninstallPlatform() error {
	ctx, cancel := context.WithTimeout(context.Background(), installTimeout)
	defer cancel()
	installRoot, dataRoot, err := installRoots()
	if err != nil {
		return err
	}
	if err := checkProtectedPaths(dataRoot, installRoot); err != nil {
		return err
	}
	return uninstallServiceWithContext(ctx)
}

func uninstallServiceWithContext(ctx context.Context) error {
	_, _ = runWindowsCommand(ctx, "sc.exe", "stop", serviceName)
	if err := waitServiceStopped(ctx, runWindowsCommand); err != nil {
		return err
	}
	if _, err := runWindowsCommand(ctx, "sc.exe", "delete", serviceName); err != nil {
		out, _ := runWindowsCommand(ctx, "sc.exe", "query", serviceName)
		if !strings.Contains(strings.ToLower(string(out)), "1060") {
			return errors.New("cannot remove print-pc service")
		}
	}
	statePath := installStatePath()
	state, err := os.ReadFile(statePath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return errors.New("cannot read saved print service log state")
	}
	if strings.TrimSpace(string(state)) == "enabled-by-install" {
		if _, err := runWindowsCommand(ctx, wevtutilPath(), "sl", printServiceLog, "/e:false"); err != nil {
			return errors.New("cannot restore print service operational log state")
		}
	}
	if err := os.Remove(statePath); err != nil && !os.IsNotExist(err) {
		return errors.New("cannot remove saved print service log state")
	}
	return nil
}

func installStatePath() string {
	root := os.Getenv("ProgramData")
	if root == "" {
		root = `C:\ProgramData`
	}
	return filepath.Join(root, "Open Print Room", "print-pc-install-state")
}

func installRoots() (string, string, error) {
	installRoot, err := filepath.Abs(installDir)
	if err != nil {
		return "", "", errors.New("cannot resolve print-pc install folder")
	}
	programData := os.Getenv("ProgramData")
	if programData == "" {
		programData = `C:\ProgramData`
	}
	programData, err = filepath.Abs(programData)
	if err != nil {
		return "", "", errors.New("cannot resolve print-pc data folder")
	}
	dataRoot := filepath.Join(programData, "Open Print Room")
	return filepath.Clean(installRoot), filepath.Clean(dataRoot), nil
}

// checkProtectedPaths refuses links and foreign owners before any change.
func checkProtectedPaths(paths ...string) error {
	for _, path := range paths {
		if err := checkProtectedTree(path); err != nil {
			return err
		}
	}
	return nil
}

// checkProtectedTree refuses path, or anything under it, when it is a link or
// is not owned by SYSTEM or Administrators. A missing path is fine.
func checkProtectedTree(path string) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot inspect protected path %s", path)
	}
	isLink, err := pathIsReparsePoint(path)
	if err != nil {
		return fmt.Errorf("cannot inspect protected path %s", path)
	}
	if isLink {
		return fmt.Errorf("the protected path %s is a link (junction, symlink or mount point); Open Print Room refuses links and stops", path)
	}
	allowed, err := pathOwnerAllowed(path)
	if err != nil {
		return fmt.Errorf("cannot read the owner of protected path %s", path)
	}
	if !allowed {
		return aclOwnerRefusal(path)
	}
	if !info.IsDir() {
		return nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return fmt.Errorf("cannot inspect protected path %s", path)
	}
	for _, entry := range entries {
		if err := checkProtectedTree(filepath.Join(path, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func checkInstallPaths(configDir, tempDir, journalDir, installRoot, dataRoot string) error {
	roots := []string{installRoot, dataRoot}
	if !pathInsideAny(configDir, roots...) {
		return installPathError("the config file", installRoot, dataRoot)
	}
	if !pathInsideAny(tempDir, roots...) {
		return installPathError("temp_dir", installRoot, dataRoot)
	}
	if !pathInsideAny(journalDir, roots...) {
		return installPathError("journal_path", installRoot, dataRoot)
	}
	return nil
}

func installPathError(what, installRoot, dataRoot string) error {
	return fmt.Errorf("print-pc install only changes files inside %s and %s, so %s must be inside one of those folders", installRoot, dataRoot, what)
}

func pathInsideAny(path string, roots ...string) bool {
	for _, root := range roots {
		if pathInside(root, path) {
			return true
		}
	}
	return false
}

func pathInside(root, path string) bool {
	root = cleanAbsolutePath(root)
	path = cleanAbsolutePath(path)
	if path == root {
		return true
	}
	if !strings.HasSuffix(root, string(filepath.Separator)) {
		root += string(filepath.Separator)
	}
	return strings.HasPrefix(path, root)
}

func cleanAbsolutePath(path string) string {
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	return strings.ToLower(filepath.Clean(path))
}

func samePath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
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
	if err := os.MkdirAll(clean, 0o700); err != nil {
		return errors.New("cannot create protected data folder")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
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
	if out, err := runWindowsCommand(ctx, "icacls.exe", path, "/setowner", "*S-1-5-32-544", "/L"); err != nil {
		return fmt.Errorf("cannot set print-pc owner: %s", strings.ReplaceAll(strings.TrimSpace(string(out)), path, "<protected path>"))
	}
	if out, err := runWindowsCommand(ctx, "icacls.exe", path, "/reset", "/L"); err != nil {
		return fmt.Errorf("cannot reset print-pc permissions: %s", strings.ReplaceAll(strings.TrimSpace(string(out)), path, "<protected path>"))
	}
	args := []string{path, "/inheritance:r", "/grant:r", "*S-1-5-18:" + permissions, "*S-1-5-32-544:" + permissions, "/L"}
	if out, err := runWindowsCommand(ctx, "icacls.exe", args...); err != nil {
		return fmt.Errorf("cannot set print-pc permissions: %s", strings.ReplaceAll(strings.TrimSpace(string(out)), path, "<protected path>"))
	}
	return nil
}

func printLogEnabled(ctx context.Context) (bool, error) {
	out, err := runWindowsCommand(ctx, wevtutilPath(), "gl", printServiceLog)
	if err != nil {
		return false, errors.New("cannot read print service operational log state")
	}
	return strings.Contains(strings.ToLower(string(out)), "enabled: true"), nil
}
