//go:build windows

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeExitError struct {
	code int
}

func (e fakeExitError) Error() string {
	return fmt.Sprintf("exit status %d", e.code)
}

func (e fakeExitError) ExitCode() int {
	return e.code
}

func TestRegisterAndRemoveAppRegistration(t *testing.T) {
	var calls [][]string
	runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string{name}, args...))
		if name == "reg.exe" && len(args) > 0 && args[0] == "query" {
			return []byte("DisplayName    REG_SZ    Open Print Room"), nil
		}
		return nil, nil
	}
	if err := registerAppWith(context.Background(), runner, "1.0.0", `C:\Program Files\Open Print Room`); err != nil {
		t.Fatal(err)
	}
	values := map[string]string{}
	for _, call := range calls {
		if len(call) != 10 || call[1] != "add" || call[2] != uninstallRegistryKey || call[3] != "/v" || call[7] != "/d" {
			t.Fatalf("unexpected registry call %v", call)
		}
		values[call[4]] = call[8]
	}
	if len(values) != 8 || values["DisplayName"] != "Open Print Room" ||
		values["Publisher"] != "Open Print Room" || values["DisplayVersion"] != "1.0.0" ||
		values["UninstallString"] != `"C:\Program Files\Open Print Room\print-pc.exe" -uninstall-all` {
		t.Errorf("registry values = %v", values)
	}
	for _, tc := range []struct {
		code   int
		wantOK bool
	}{{1, true}, {2, false}, {5, false}} {
		exited := func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return []byte("ERROR"), fakeExitError{code: tc.code}
		}
		if err := removeAppRegistration(context.Background(), exited); (err == nil) != tc.wantOK {
			t.Errorf("registry query exit %d: err = %v, wantOK %v", tc.code, err, tc.wantOK)
		}
	}
}

type moveFileExCall struct {
	existing string
	newName  string
	flags    uint32
}

type uninstallAllEnv struct {
	installRoot string
	dataRoot    string
	exe         string
	calls       []string
	steps       []string
	dialogs     []string
	renames     []string
	plans       []moveFileExCall
}

func newUninstallAllEnv(t *testing.T) *uninstallAllEnv {
	t.Helper()
	allowTestProtectedPaths(t)
	programData := t.TempDir()
	t.Setenv("ProgramData", programData)
	installRoot := filepath.Join(t.TempDir(), "Program Files", "Open Print Room")
	env := &uninstallAllEnv{
		installRoot: installRoot,
		dataRoot:    filepath.Join(programData, "Open Print Room"),
		exe:         filepath.Join(installRoot, "print-pc.exe"),
	}
	for path, content := range map[string]string{
		env.exe:                                               "program",
		filepath.Join(installRoot, "old.exe"):                 "program",
		filepath.Join(env.dataRoot, "config"):                 "{}",
		filepath.Join(env.dataRoot, "print-pc-install-state"): "enabled-by-install\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldInstallDir, oldExecutable := installDir, executablePath
	oldConfirm, oldShowError := confirmUninstallFunc, showUninstallErrorFunc
	oldRunner := runWindowsCommand
	oldRename, oldMoveFileEx := renameRunningExe, moveFileEx
	t.Cleanup(func() {
		installDir, executablePath = oldInstallDir, oldExecutable
		confirmUninstallFunc, showUninstallErrorFunc = oldConfirm, oldShowError
		runWindowsCommand = oldRunner
		renameRunningExe, moveFileEx = oldRename, oldMoveFileEx
	})
	installDir = installRoot
	executablePath = func() (string, error) { return env.exe, nil }
	renameRunningExe = func(oldPath, newPath string) error {
		env.steps = append(env.steps, "rename")
		env.renames = append(env.renames, newPath)
		return os.Rename(oldPath, newPath)
	}
	moveFileEx = func(existing, newName string, flags uint32) error {
		env.steps = append(env.steps, "plan")
		env.plans = append(env.plans, moveFileExCall{existing: existing, newName: newName, flags: flags})
		return nil
	}
	confirmUninstallFunc = func() bool {
		env.steps = append(env.steps, "confirm")
		return true
	}
	showUninstallErrorFunc = func(message string) { env.dialogs = append(env.dialogs, message) }
	return env
}

func normalUninstallCommand(name string, args ...string) ([]byte, error) {
	switch {
	case name == "sc.exe" && len(args) > 0 && args[0] == "query":
		return []byte("STATE              : 1  STOPPED"), nil
	case name == "reg.exe" && len(args) > 0 && args[0] == "query":
		return []byte("DisplayName    REG_SZ    Open Print Room"), nil
	case name == "sc.exe" || name == "reg.exe" || strings.HasSuffix(strings.ToLower(name), "wevtutil.exe"):
		return nil, nil
	}
	return nil, errors.New("unexpected command: " + name + " " + strings.Join(args, " "))
}

func recordingRunner(env *uninstallAllEnv, hook func(name string, args []string) ([]byte, error, bool)) commandRunner {
	return func(_ context.Context, name string, args ...string) ([]byte, error) {
		env.calls = append(env.calls, name+" "+strings.Join(args, " "))
		if hook != nil {
			if out, err, handled := hook(name, args); handled {
				return out, err
			}
		}
		return normalUninstallCommand(name, args...)
	}
}

func isLowerOldExeName(name string) bool {
	if !strings.HasPrefix(name, "old-") || !strings.HasSuffix(name, ".exe") {
		return false
	}
	hex := strings.TrimSuffix(strings.TrimPrefix(name, "old-"), ".exe")
	if len(hex) != 16 {
		return false
	}
	for _, c := range hex {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func TestUninstallAllRenamesRunningExeAndRemovesRegistryLast(t *testing.T) {
	env := newUninstallAllEnv(t)
	queries := 0
	stopped := false
	runWindowsCommand = recordingRunner(env, func(name string, args []string) ([]byte, error, bool) {
		if name == "sc.exe" && len(args) > 0 && args[0] == "query" {
			queries++
			if queries == 1 {
				if _, err := os.Stat(filepath.Join(env.dataRoot, "config")); err != nil {
					t.Errorf("data file was removed before the service stopped: %v", err)
				}
				return []byte("STATE              : 3  STOP_PENDING"), nil, true
			}
			stopped = true
			return []byte("STATE              : 1  STOPPED"), nil, true
		}
		if name == "sc.exe" && len(args) > 0 && args[0] == "delete" {
			if !stopped {
				t.Error("sc delete ran before the service reached STOPPED")
			}
			if _, err := os.Stat(filepath.Join(env.dataRoot, "config")); err != nil {
				t.Errorf("data folder was removed before the service was deleted: %v", err)
			}
			env.steps = append(env.steps, "service")
			return nil, nil, true
		}
		if name == "reg.exe" && len(args) > 0 && args[0] == "query" {
			if len(env.plans) != 1 {
				t.Errorf("registry query ran before the running exe was planned for deletion: %d plans", len(env.plans))
			}
			env.steps = append(env.steps, "registry-query")
			return []byte("DisplayName    REG_SZ    Open Print Room"), nil, true
		}
		if name == "reg.exe" && len(args) > 0 && args[0] == "delete" {
			env.steps = append(env.steps, "registry")
			return nil, nil, true
		}
		return nil, nil, false
	})
	renameRunningExe = func(oldPath, newPath string) error {
		env.steps = append(env.steps, "rename")
		env.renames = append(env.renames, newPath)
		if !samePath(oldPath, env.exe) {
			t.Errorf("renamed path = %q, want running executable %q", oldPath, env.exe)
		}
		if _, err := os.Stat(filepath.Join(env.installRoot, "old.exe")); !os.IsNotExist(err) {
			t.Errorf("other program file remains before the rename: %v", err)
		}
		if _, err := os.Stat(env.dataRoot); !os.IsNotExist(err) {
			t.Errorf("data folder remains before the rename: %v", err)
		}
		if _, err := os.Stat(env.exe); err != nil {
			t.Errorf("running executable is missing before the rename: %v", err)
		}
		return os.Rename(oldPath, newPath)
	}
	removed, err := uninstallAllWith(context.Background(), false)
	if err != nil || !removed {
		t.Fatalf("uninstallAllWith() = %v, %v, want true, nil", removed, err)
	}
	if got := strings.Join(env.steps, ","); got != "confirm,service,rename,plan,registry-query,registry" {
		t.Fatalf("uninstall steps = %s, want confirm,service,rename,plan,registry-query,registry", got)
	}
	if len(env.plans) != 1 {
		t.Fatalf("MoveFileExW calls = %d, want 1", len(env.plans))
	}
	plan := env.plans[0]
	if plan.newName != "" {
		t.Errorf("MoveFileExW new name = %q, want empty", plan.newName)
	}
	if plan.flags != 0x4 || moveFileDelayUntilReboot != 0x4 {
		t.Errorf("MoveFileExW flags = %#x (constant %#x), want 0x4", plan.flags, moveFileDelayUntilReboot)
	}
	if filepath.Dir(plan.existing) != env.installRoot {
		t.Errorf("planned path %q is not directly in %q", plan.existing, env.installRoot)
	}
	if !isLowerOldExeName(filepath.Base(plan.existing)) {
		t.Errorf("planned file name = %q, want old-<16 lowercase hex>.exe", filepath.Base(plan.existing))
	}
	if len(env.renames) != 1 || env.renames[0] != plan.existing {
		t.Errorf("renamed paths = %v, planned path = %q, want the same single path", env.renames, plan.existing)
	}
	if _, err := os.Stat(env.exe); !os.IsNotExist(err) {
		t.Errorf("old executable name remains after uninstall: %v", err)
	}
	data, readErr := os.ReadFile(plan.existing)
	if readErr != nil || string(data) != "program" {
		t.Errorf("renamed executable = %q, %v, want program content", data, readErr)
	}
	if _, err := os.Stat(filepath.Join(env.installRoot, "old.exe")); !os.IsNotExist(err) {
		t.Errorf("other program file remains after uninstall: %v", err)
	}
	if _, err := os.Stat(env.dataRoot); !os.IsNotExist(err) {
		t.Errorf("data folder remains after uninstall: %v", err)
	}
	entries, readDirErr := os.ReadDir(env.installRoot)
	if readDirErr != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(plan.existing) {
		t.Errorf("install folder entries = %v, %v, want only %q", entries, readDirErr, filepath.Base(plan.existing))
	}
	if len(env.dialogs) != 0 {
		t.Errorf("error windows = %v, want none", env.dialogs)
	}
	if last := env.calls[len(env.calls)-1]; last != "reg.exe delete "+uninstallRegistryKey+" /f" {
		t.Fatalf("last command = %q, want the registry removal", last)
	}
	if joined := strings.Join(env.calls, "\n"); !strings.Contains(joined, "sl "+printServiceLog+" /e:false") {
		t.Errorf("uninstall did not restore the event log: %q", joined)
	}
}

func TestUninstallAllFailureKeepsRegistryAndShowsErrorWindow(t *testing.T) {
	env := newUninstallAllEnv(t)
	runWindowsCommand = recordingRunner(env, func(name string, args []string) ([]byte, error, bool) {
		if name == "sc.exe" && len(args) > 0 && args[0] == "delete" {
			return []byte("ERROR: Access is denied."), errors.New("exit status 5"), true
		}
		return nil, nil, false
	})
	removed, err := uninstallAllWith(context.Background(), true)
	if err == nil || removed || !strings.Contains(err.Error(), "cannot remove print-pc service") {
		t.Fatalf("uninstallAllWith() = %v, %v, want false and a service error", removed, err)
	}
	if len(env.dialogs) != 1 || !strings.Contains(env.dialogs[0], "cannot remove print-pc service") {
		t.Fatalf("error windows = %v, want one window with the error", env.dialogs)
	}
	if len(env.renames) != 0 || len(env.plans) != 0 {
		t.Errorf("running exe was renamed or planned although an earlier step failed")
	}
	for _, call := range env.calls {
		if strings.HasPrefix(call, "reg.exe") {
			t.Errorf("registry was touched although an earlier step failed: %q", call)
		}
	}
}

func TestUninstallAllRestoresExeWhenPlanningDeleteFails(t *testing.T) {
	env := newUninstallAllEnv(t)
	moveFileEx = func(existing, newName string, flags uint32) error {
		env.steps = append(env.steps, "plan")
		env.plans = append(env.plans, moveFileExCall{existing: existing, newName: newName, flags: flags})
		return errors.New("plan failed")
	}
	runWindowsCommand = recordingRunner(env, nil)
	removed, err := uninstallAllWith(context.Background(), true)
	if err == nil || removed || !strings.Contains(err.Error(), "cannot schedule") {
		t.Fatalf("uninstallAllWith() = %v, %v, want false and a planning error", removed, err)
	}
	if len(env.dialogs) != 1 || !strings.Contains(env.dialogs[0], "cannot schedule") {
		t.Fatalf("error windows = %v, want one window with the planning error", env.dialogs)
	}
	for _, call := range env.calls {
		if strings.HasPrefix(call, "reg.exe") {
			t.Errorf("registry was touched although planning the delete failed: %q", call)
		}
	}
	if len(env.plans) != 1 || !isLowerOldExeName(filepath.Base(env.plans[0].existing)) {
		t.Errorf("planned path = %v, want one old-<16 lowercase hex>.exe path", env.plans)
	}
	if len(env.renames) != 2 || !samePath(env.renames[1], env.exe) {
		t.Errorf("renamed paths = %v, want the running exe renamed and restored to %q", env.renames, env.exe)
	}
	if _, statErr := os.Stat(env.exe); statErr != nil {
		t.Errorf("registered executable is missing after restoring it: %v", statErr)
	}
	data, readErr := os.ReadFile(env.exe)
	if readErr != nil || string(data) != "program" {
		t.Errorf("restored executable = %q, %v, want program content", data, readErr)
	}
	entries, readErr := os.ReadDir(env.installRoot)
	if readErr != nil || len(entries) != 1 || entries[0].Name() != "print-pc.exe" {
		t.Fatalf("install folder entries = %v, %v, want only print-pc.exe", entries, readErr)
	}
}

func TestUninstallAllKeepsRegistryWhenRenameFails(t *testing.T) {
	env := newUninstallAllEnv(t)
	renameRunningExe = func(oldPath, newPath string) error {
		env.steps = append(env.steps, "rename")
		env.renames = append(env.renames, newPath)
		return errors.New("rename failed")
	}
	runWindowsCommand = recordingRunner(env, nil)
	removed, err := uninstallAllWith(context.Background(), true)
	if err == nil || removed || !strings.Contains(err.Error(), "cannot rename") {
		t.Fatalf("uninstallAllWith() = %v, %v, want false and a rename error", removed, err)
	}
	if len(env.dialogs) != 1 || !strings.Contains(env.dialogs[0], "cannot rename") {
		t.Fatalf("error windows = %v, want one window with the rename error", env.dialogs)
	}
	if len(env.plans) != 0 {
		t.Errorf("MoveFileExW was called after the rename failed: %v", env.plans)
	}
	for _, call := range env.calls {
		if strings.HasPrefix(call, "reg.exe") {
			t.Errorf("registry was touched although the rename failed: %q", call)
		}
	}
	if _, statErr := os.Stat(env.exe); statErr != nil {
		t.Errorf("running executable was moved although the rename failed: %v", statErr)
	}
	entries, readErr := os.ReadDir(env.installRoot)
	if readErr != nil || len(entries) != 1 || entries[0].Name() != "print-pc.exe" {
		t.Errorf("install folder entries = %v, %v, want only print-pc.exe", entries, readErr)
	}
}

func TestUninstallAllKeepsEntryOnRegistryRemovalFailure(t *testing.T) {
	env := newUninstallAllEnv(t)
	runWindowsCommand = recordingRunner(env, func(name string, args []string) ([]byte, error, bool) {
		if name == "reg.exe" && len(args) > 0 && args[0] == "delete" {
			return []byte("ERROR: Access is denied."), errors.New("exit status 5"), true
		}
		return nil, nil, false
	})
	removed, err := uninstallAllWith(context.Background(), true)
	if err == nil || removed || !strings.Contains(err.Error(), "cannot remove Open Print Room from Installed apps") {
		t.Fatalf("uninstallAllWith() = %v, %v, want false and a registry error", removed, err)
	}
	if len(env.dialogs) != 1 || !strings.Contains(env.dialogs[0], "cannot remove Open Print Room from Installed apps") {
		t.Fatalf("error windows = %v, want one window with the registry error", env.dialogs)
	}
	if len(env.plans) != 1 {
		t.Errorf("MoveFileExW calls = %d, want 1 before the registry removal", len(env.plans))
	}
	joined := strings.Join(env.calls, "\n")
	if !strings.Contains(joined, "reg.exe delete "+uninstallRegistryKey+" /f") {
		t.Errorf("registry removal was not attempted: %q", joined)
	}
	if len(env.renames) != 2 || !samePath(env.renames[1], env.exe) {
		t.Errorf("renamed paths = %v, want the running exe renamed and restored to %q", env.renames, env.exe)
	}
	if _, statErr := os.Stat(env.exe); statErr != nil {
		t.Errorf("registered executable is missing after restoring it: %v", statErr)
	}
	entries, readErr := os.ReadDir(env.installRoot)
	if readErr != nil || len(entries) != 1 || entries[0].Name() != "print-pc.exe" {
		t.Fatalf("install folder entries = %v, %v, want only print-pc.exe", entries, readErr)
	}
}

func TestUninstallAllReportsRestoreFailureAfterRename(t *testing.T) {
	env := newUninstallAllEnv(t)
	renameCalls := 0
	renameRunningExe = func(oldPath, newPath string) error {
		env.steps = append(env.steps, "rename")
		env.renames = append(env.renames, newPath)
		renameCalls++
		if renameCalls == 1 {
			return os.Rename(oldPath, newPath)
		}
		return errors.New("restore failed")
	}
	moveFileEx = func(existing, newName string, flags uint32) error {
		env.steps = append(env.steps, "plan")
		env.plans = append(env.plans, moveFileExCall{existing: existing, newName: newName, flags: flags})
		return errors.New("plan failed")
	}
	runWindowsCommand = recordingRunner(env, nil)
	removed, err := uninstallAllWith(context.Background(), true)
	if err == nil || removed {
		t.Fatalf("uninstallAllWith() = %v, %v, want false and an error", removed, err)
	}
	if !strings.Contains(err.Error(), "could not be restored") {
		t.Fatalf("uninstallAllWith() error = %q, want a restore failure", err)
	}
	if !strings.Contains(err.Error(), "cannot schedule") {
		t.Errorf("uninstallAllWith() error = %q, want the original failure too", err)
	}
	if len(env.dialogs) != 1 || !strings.Contains(env.dialogs[0], "could not be restored") {
		t.Fatalf("error windows = %v, want one window naming the restore failure", env.dialogs)
	}
	for _, call := range env.calls {
		if strings.HasPrefix(call, "reg.exe") {
			t.Errorf("registry was touched although planning the delete failed: %q", call)
		}
	}
	if len(env.renames) != 2 || !samePath(env.renames[1], env.exe) {
		t.Errorf("renamed paths = %v, want a restore attempt to %q", env.renames, env.exe)
	}
	entries, readErr := os.ReadDir(env.installRoot)
	if readErr != nil || len(entries) != 1 || !isLowerOldExeName(entries[0].Name()) {
		t.Fatalf("install folder entries = %v, %v, want the renamed executable left in place", entries, readErr)
	}
}

func TestUninstallAllRefusesLinkedOrForeignProtectedPath(t *testing.T) {
	for _, tc := range []struct {
		name    string
		target  string
		link    bool
		wantErr string
	}{
		{"link data folder", "data", true, "is a link"},
		{"foreign owner data folder", "data", false, "owned by an account other than SYSTEM"},
		{"link install folder", "install", true, "is a link"},
		{"foreign owner install folder", "install", false, "owned by an account other than SYSTEM"},
		{"link config file", "config", true, "is a link"},
		{"foreign owner config file", "config", false, "owned by an account other than SYSTEM"},
		{"link logs folder", "logs", true, "is a link"},
		{"foreign owner logs folder", "logs", false, "owned by an account other than SYSTEM"},
		{"link tmp folder", "tmp", true, "is a link"},
		{"foreign owner tmp folder", "tmp", false, "owned by an account other than SYSTEM"},
		{"link journal file", "journal", true, "is a link"},
		{"foreign owner journal file", "journal", false, "owned by an account other than SYSTEM"},
		{"link install-state file", "install-state", true, "is a link"},
		{"foreign owner install-state file", "install-state", false, "owned by an account other than SYSTEM"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newUninstallAllEnv(t)
			paths := map[string]string{
				"data":          env.dataRoot,
				"install":       env.installRoot,
				"config":        filepath.Join(env.dataRoot, "config"),
				"logs":          filepath.Join(env.dataRoot, "logs"),
				"tmp":           filepath.Join(env.dataRoot, "tmp"),
				"journal":       filepath.Join(env.dataRoot, "journal.json"),
				"install-state": filepath.Join(env.dataRoot, "print-pc-install-state"),
			}
			target := paths[tc.target]
			switch tc.target {
			case "logs", "tmp":
				if err := os.MkdirAll(target, 0o700); err != nil {
					t.Fatal(err)
				}
			case "journal":
				if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			runWindowsCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
				t.Fatalf("uninstall-all ran a command before refusing: %s %v", name, args)
				return nil, nil
			}
			if tc.link {
				pathIsReparsePoint = func(path string) (bool, error) { return samePath(path, target), nil }
			} else {
				pathOwnerAllowed = func(path string) (bool, error) { return !samePath(path, target), nil }
			}
			removed, err := uninstallAllWith(context.Background(), true)
			if err == nil || removed || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("uninstallAllWith() = %v, %v, want false and %q", removed, err, tc.wantErr)
			}
			if len(env.dialogs) != 1 || !strings.Contains(env.dialogs[0], tc.wantErr) {
				t.Fatalf("error windows = %v, want one window with %q", env.dialogs, tc.wantErr)
			}
			if len(env.renames) != 0 || len(env.plans) != 0 {
				t.Errorf("running exe was renamed or planned before refusing the protected path")
			}
			if _, statErr := os.Stat(env.exe); statErr != nil {
				t.Errorf("program file was removed before refusing: %v", statErr)
			}
			if _, statErr := os.Stat(filepath.Join(env.dataRoot, "config")); statErr != nil {
				t.Errorf("config file was removed before refusing: %v", statErr)
			}
		})
	}
}

const (
	holdRunningEnvVar    = "OPR_TEST_HOLD_RUNNING"
	holdRunningReadyLine = "OPR_TEST_HOLD_RUNNING_READY"
	holdRunningMaxLife   = 30 * time.Second
)

// TestHelperHoldRunningExe is not a real test. When started with
// OPR_TEST_HOLD_RUNNING=1 it holds its own executable image open like the
// installed print-pc program, until stdin closes or a bounded time passes.
func TestHelperHoldRunningExe(t *testing.T) {
	if os.Getenv(holdRunningEnvVar) != "1" {
		return
	}
	fmt.Println(holdRunningReadyLine)
	closed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(holdRunningMaxLife):
	}
}

func TestUninstallAllRenamesLockedRunningExe(t *testing.T) {
	env := newUninstallAllEnv(t)
	runWindowsCommand = recordingRunner(env, nil)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := copyExecutable(self, env.exe); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(env.exe)
	if err != nil {
		t.Fatal(err)
	}
	exeSize := info.Size()

	cmd := exec.Command(env.exe, "-test.run=^TestHelperHoldRunningExe$")
	cmd.Env = append(os.Environ(), holdRunningEnvVar+"=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitCh := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(waitCh)
	}()
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		select {
		case <-waitCh:
		case <-time.After(10 * time.Second):
		}
	})

	readyCh := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		readyCh <- strings.TrimSpace(line)
	}()
	select {
	case line := <-readyCh:
		if line != holdRunningReadyLine {
			t.Fatalf("helper ready line = %q, want %q", line, holdRunningReadyLine)
		}
	case <-time.After(holdRunningMaxLife):
		t.Fatal("helper process did not report ready")
	}

	if err := os.Remove(env.exe); err == nil {
		t.Fatal("running executable could be removed while the helper process was running")
	}

	removed, err := uninstallAllWith(context.Background(), true)
	if err != nil || !removed {
		t.Fatalf("uninstallAllWith() = %v, %v, want true, nil", removed, err)
	}
	if len(env.dialogs) != 0 {
		t.Errorf("error windows = %v, want none", env.dialogs)
	}
	if len(env.plans) != 1 {
		t.Fatalf("MoveFileExW calls = %d, want 1", len(env.plans))
	}
	plan := env.plans[0]
	if plan.newName != "" || plan.flags != moveFileDelayUntilReboot {
		t.Errorf("MoveFileExW call = %+v, want empty new name and MOVEFILE_DELAY_UNTIL_REBOOT", plan)
	}
	if filepath.Dir(plan.existing) != env.installRoot {
		t.Errorf("planned path %q is not directly in %q", plan.existing, env.installRoot)
	}
	if !isLowerOldExeName(filepath.Base(plan.existing)) {
		t.Errorf("planned file name = %q, want old-<16 lowercase hex>.exe", filepath.Base(plan.existing))
	}
	if len(env.renames) != 1 || !samePath(env.renames[0], plan.existing) {
		t.Errorf("renamed paths = %v, planned path = %q, want the same single path", env.renames, plan.existing)
	}
	if _, statErr := os.Stat(env.exe); !os.IsNotExist(statErr) {
		t.Errorf("old executable name remains after uninstall: %v", statErr)
	}
	renamedInfo, statErr := os.Stat(plan.existing)
	if statErr != nil {
		t.Fatalf("renamed executable is missing: %v", statErr)
	}
	if renamedInfo.Size() != exeSize {
		t.Errorf("renamed executable size = %d, want %d", renamedInfo.Size(), exeSize)
	}

	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-waitCh:
		if waitErr != nil {
			t.Fatalf("helper process exited with error: %v", waitErr)
		}
	case <-time.After(holdRunningMaxLife):
		t.Fatal("helper process did not exit after stdin closed")
	}
	if err := os.Remove(plan.existing); err != nil {
		t.Errorf("renamed executable could not be removed after the process exited: %v", err)
	}
}

func TestUninstallAllPlatformStartsClockAfterConfirmation(t *testing.T) {
	env := newUninstallAllEnv(t)
	oldTimeout := uninstallTimeout
	t.Cleanup(func() { uninstallTimeout = oldTimeout })
	oldNewContext := newUninstallContext
	t.Cleanup(func() { newUninstallContext = oldNewContext })
	oldSteps := uninstallStepsFunc
	t.Cleanup(func() { uninstallStepsFunc = oldSteps })
	uninstallTimeout = 500 * time.Millisecond

	var afterConfirm time.Time
	confirmUninstallFunc = func() bool {
		env.steps = append(env.steps, "confirm")
		time.Sleep(750 * time.Millisecond)
		afterConfirm = time.Now()
		return true
	}
	var stepsCtx context.Context
	var stepsErr error
	uninstallStepsFunc = func(ctx context.Context) error {
		stepsCtx = ctx
		stepsErr = ctx.Err()
		return oldSteps(ctx)
	}
	runWindowsCommand = recordingRunner(env, nil)

	removed, err := uninstallAllPlatform()
	if err != nil || !removed {
		t.Fatalf("uninstallAllPlatform() = %v, %v, want true, nil", removed, err)
	}
	if stepsCtx == nil {
		t.Fatal("uninstall steps did not receive a context")
	}
	if stepsErr != nil {
		t.Fatalf("steps context was already expired after a slow confirmation: %v", stepsErr)
	}
	deadline, ok := stepsCtx.Deadline()
	if !ok {
		t.Fatal("steps context has no deadline")
	}
	if deadline.Before(afterConfirm.Add(uninstallTimeout)) {
		t.Fatalf("steps deadline %v is before confirmation + %v (%v)", deadline, uninstallTimeout, afterConfirm.Add(uninstallTimeout))
	}
	if deadline.After(afterConfirm.Add(uninstallTimeout + time.Second)) {
		t.Fatalf("steps deadline %v is too far after confirmation (%v)", deadline, afterConfirm)
	}
	if len(env.dialogs) != 0 {
		t.Errorf("error windows = %v, want none", env.dialogs)
	}
	if len(env.plans) != 1 {
		t.Fatalf("MoveFileExW calls = %d, want 1", len(env.plans))
	}
}

func TestUninstallAllPlatformNoCreatesNoContextOrStep(t *testing.T) {
	env := newUninstallAllEnv(t)
	oldNewContext := newUninstallContext
	t.Cleanup(func() { newUninstallContext = oldNewContext })
	oldSteps := uninstallStepsFunc
	t.Cleanup(func() { uninstallStepsFunc = oldSteps })
	confirmUninstallFunc = func() bool {
		env.steps = append(env.steps, "confirm")
		return false
	}
	contexts := 0
	newUninstallContext = func() (context.Context, context.CancelFunc) {
		contexts++
		return context.WithTimeout(context.Background(), uninstallTimeout)
	}
	steps := 0
	uninstallStepsFunc = func(context.Context) error {
		steps++
		return nil
	}
	removed, err := uninstallAllPlatform()
	if err != nil || removed {
		t.Fatalf("uninstallAllPlatform() = %v, %v, want false, nil", removed, err)
	}
	if contexts != 0 {
		t.Errorf("contexts created after No = %d, want 0", contexts)
	}
	if steps != 0 {
		t.Errorf("uninstall steps run after No = %d, want 0", steps)
	}
	if got := strings.Join(env.steps, ","); got != "confirm" {
		t.Errorf("steps = %q, want only confirm", got)
	}
}

func TestUninstallAllPlatformDefaultLimitIs120Seconds(t *testing.T) {
	if uninstallTimeout != 120*time.Second {
		t.Fatalf("uninstallTimeout = %v, want 120s", uninstallTimeout)
	}
	env := newUninstallAllEnv(t)
	oldSteps := uninstallStepsFunc
	t.Cleanup(func() { uninstallStepsFunc = oldSteps })
	runWindowsCommand = recordingRunner(env, nil)
	var afterConfirm time.Time
	confirmUninstallFunc = func() bool {
		env.steps = append(env.steps, "confirm")
		afterConfirm = time.Now()
		return true
	}
	var stepsCtx context.Context
	uninstallStepsFunc = func(ctx context.Context) error {
		stepsCtx = ctx
		return oldSteps(ctx)
	}
	removed, err := uninstallAllPlatform()
	if err != nil || !removed {
		t.Fatalf("uninstallAllPlatform() = %v, %v, want true, nil", removed, err)
	}
	if stepsCtx == nil {
		t.Fatal("uninstall steps did not receive a context")
	}
	deadline, ok := stepsCtx.Deadline()
	if !ok {
		t.Fatal("steps context has no deadline")
	}
	remaining := deadline.Sub(afterConfirm)
	if remaining < 119*time.Second || remaining > 121*time.Second {
		t.Fatalf("steps deadline is %v after confirmation, want about 120s", remaining)
	}
}

func TestNoUninstallHelperRemains(t *testing.T) {
	forbidden := []string{
		"finish-uninstall",
		"finishUninstall",
		"launchFinishUninstall",
		"finishHelperPrefix",
		"scheduleHelperSelfDelete",
		"selfDeleteScript",
		"detachedProcess",
		"cmd.exe",
		"MkdirTemp",
	}
	for _, file := range []string{"main.go", "uninstall_windows.go", "service_other.go", "install_windows.go"} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		for _, token := range forbidden {
			if strings.Contains(text, token) {
				t.Errorf("%s still contains %q", file, token)
			}
		}
	}
	uninstallCode, err := os.ReadFile("uninstall_windows.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"copyExecutable", "exec.Command"} {
		if strings.Contains(string(uninstallCode), token) {
			t.Errorf("uninstall_windows.go still contains %q", token)
		}
	}
	mainCode, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mainCode), `fmt.Println("Removed.")`) {
		t.Errorf("main.go does not print Removed. after a successful uninstall")
	}
	if strings.Contains(string(mainCode), "Finishing removal.") {
		t.Errorf("main.go still prints Finishing removal.")
	}
}
