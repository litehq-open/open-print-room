//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

type uninstallAllEnv struct {
	installRoot string
	dataRoot    string
	exe         string
	calls       []string
	steps       []string
	dialogs     []string
	helperCalls int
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
	oldStartHelper, oldConfirm, oldShowError := startFinishUninstall, confirmUninstallFunc, showUninstallErrorFunc
	oldRunner := runWindowsCommand
	t.Cleanup(func() {
		installDir, executablePath = oldInstallDir, oldExecutable
		startFinishUninstall, confirmUninstallFunc, showUninstallErrorFunc = oldStartHelper, oldConfirm, oldShowError
		runWindowsCommand = oldRunner
	})
	installDir = installRoot
	executablePath = func() (string, error) { return env.exe, nil }
	startFinishUninstall = func() error {
		env.steps = append(env.steps, "helper")
		env.helperCalls++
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

func TestUninstallAllStartsHelperAndLeavesRegistry(t *testing.T) {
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
			env.steps = append(env.steps, "service")
			return nil, nil, true
		}
		if name == "reg.exe" && len(args) > 0 && args[0] == "delete" {
			t.Errorf("parent removed the Installed apps entry itself: %s %v", name, args)
			return nil, nil, true
		}
		return nil, nil, false
	})
	startFinishUninstall = func() error {
		env.steps = append(env.steps, "helper")
		env.helperCalls++
		if _, err := os.Stat(filepath.Join(env.installRoot, "old.exe")); !os.IsNotExist(err) {
			t.Errorf("helper started before old program files were removed: %v", err)
		}
		if _, err := os.Stat(env.dataRoot); !os.IsNotExist(err) {
			t.Errorf("helper started before the data folder was removed: %v", err)
		}
		if _, err := os.Stat(env.exe); err != nil {
			t.Errorf("running program was removed before the helper started: %v", err)
		}
		return nil
	}
	removed, err := uninstallAllWith(context.Background(), false)
	if err != nil || !removed {
		t.Fatalf("uninstallAllWith() = %v, %v, want true, nil", removed, err)
	}
	if got := strings.Join(env.steps, ","); got != "confirm,service,helper" {
		t.Fatalf("uninstall steps = %s, want confirm,service,helper", got)
	}
	if env.helperCalls != 1 {
		t.Fatalf("helper starts = %d, want 1", env.helperCalls)
	}
	if _, err := os.Stat(env.dataRoot); !os.IsNotExist(err) {
		t.Fatalf("data folder remains after uninstall: %v", err)
	}
	if _, err := os.Stat(filepath.Join(env.installRoot, "old.exe")); !os.IsNotExist(err) {
		t.Fatalf("old program file remains after uninstall: %v", err)
	}
	if _, err := os.Stat(env.exe); err != nil {
		t.Fatalf("running program was removed by the parent: %v", err)
	}
	if info, err := os.Stat(env.installRoot); err != nil || !info.IsDir() {
		t.Fatalf("install folder was removed by the parent: info=%v err=%v", info, err)
	}
	if len(env.dialogs) != 0 {
		t.Errorf("error windows = %v, want none", env.dialogs)
	}
	for _, call := range env.calls {
		if strings.HasPrefix(call, "reg.exe") {
			t.Errorf("parent touched the registry: %q", call)
		}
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
	if env.helperCalls != 0 {
		t.Errorf("helper started although an earlier step failed")
	}
	for _, call := range env.calls {
		if strings.HasPrefix(call, "reg.exe") {
			t.Errorf("registry was touched although an earlier step failed: %q", call)
		}
	}
}

func TestUninstallAllKeepsRegistryWhenHelperStartFails(t *testing.T) {
	env := newUninstallAllEnv(t)
	startFinishUninstall = func() error {
		env.steps = append(env.steps, "helper")
		env.helperCalls++
		return errors.New("cannot start helper")
	}
	runWindowsCommand = recordingRunner(env, nil)
	removed, err := uninstallAllWith(context.Background(), true)
	if err == nil || removed || !strings.Contains(err.Error(), "cannot finish removing") {
		t.Fatalf("uninstallAllWith() = %v, %v, want false and a program files error", removed, err)
	}
	if len(env.dialogs) != 1 || !strings.Contains(env.dialogs[0], "cannot finish removing") {
		t.Fatalf("error windows = %v, want one window with the error", env.dialogs)
	}
	for _, call := range env.calls {
		if strings.HasPrefix(call, "reg.exe") {
			t.Errorf("registry was touched although the helper could not start: %q", call)
		}
	}
	if _, statErr := os.Stat(env.exe); statErr != nil {
		t.Errorf("program file was removed although the helper could not start: %v", statErr)
	}
	if info, statErr := os.Stat(env.installRoot); statErr != nil || !info.IsDir() {
		t.Errorf("install folder was removed although the helper could not start: info=%v err=%v", info, statErr)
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
			if env.helperCalls != 0 {
				t.Errorf("helper started before refusing the protected path")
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

type finishUninstallEnv struct {
	installRoot string
	exe         string
	steps       []string
	calls       []string
	dialogs     []string
}

func newFinishUninstallEnv(t *testing.T) *finishUninstallEnv {
	t.Helper()
	allowTestProtectedPaths(t)
	programData := t.TempDir()
	t.Setenv("ProgramData", programData)
	installRoot := filepath.Join(t.TempDir(), "Program Files", "Open Print Room")
	env := &finishUninstallEnv{
		installRoot: installRoot,
		exe:         filepath.Join(installRoot, "print-pc.exe"),
	}
	if err := os.MkdirAll(installRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env.exe, []byte("program"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldInstallDir := installDir
	oldRemoveExe, oldRemoveFolder := removeInstalledExe, removeInstalledFolder
	oldRunner := runWindowsCommand
	oldShowError := showUninstallErrorFunc
	t.Cleanup(func() {
		installDir = oldInstallDir
		removeInstalledExe, removeInstalledFolder = oldRemoveExe, oldRemoveFolder
		runWindowsCommand = oldRunner
		showUninstallErrorFunc = oldShowError
	})
	installDir = installRoot
	removeInstalledExe = func(path string) error {
		env.steps = append(env.steps, "exe")
		return os.Remove(path)
	}
	removeInstalledFolder = func(path string) error {
		env.steps = append(env.steps, "folder")
		return os.RemoveAll(path)
	}
	return env
}

func TestFinishUninstallRemovesProgramFilesThenRegistry(t *testing.T) {
	env := newFinishUninstallEnv(t)
	runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
		env.calls = append(env.calls, name+" "+strings.Join(args, " "))
		if name == "reg.exe" && len(args) > 0 && args[0] == "query" {
			env.steps = append(env.steps, "registry-query")
			return []byte("DisplayName    REG_SZ    Open Print Room"), nil
		}
		if name == "reg.exe" && len(args) > 0 && args[0] == "delete" {
			env.steps = append(env.steps, "registry")
			if _, err := os.Stat(env.exe); !os.IsNotExist(err) {
				t.Errorf("running program remains when the registry entry is removed: %v", err)
			}
			if _, err := os.Stat(env.installRoot); !os.IsNotExist(err) {
				t.Errorf("install folder remains when the registry entry is removed: %v", err)
			}
			return nil, nil
		}
		return nil, errors.New("unexpected command: " + name + " " + strings.Join(args, " "))
	}
	wait := func(_ context.Context, pid int) error {
		env.steps = append(env.steps, "wait")
		if pid != 4242 {
			t.Errorf("wait pid = %d, want 4242", pid)
		}
		if _, err := os.Stat(env.exe); err != nil {
			t.Errorf("program file was removed before the parent exit wait: %v", err)
		}
		return nil
	}
	showError := func(message string) {
		env.dialogs = append(env.dialogs, message)
	}
	err := finishUninstallWith(context.Background(), 4242, wait, showError, runner)
	if err != nil {
		t.Fatalf("finishUninstallWith() = %v, want nil", err)
	}
	if len(env.dialogs) != 0 {
		t.Errorf("error windows = %v, want none", env.dialogs)
	}
	if got := strings.Join(env.steps, ","); got != "wait,exe,folder,registry-query,registry" {
		t.Fatalf("helper steps = %s, want wait,exe,folder,registry-query,registry", got)
	}
	if _, err := os.Stat(env.exe); !os.IsNotExist(err) {
		t.Fatalf("program file remains after helper: %v", err)
	}
	if _, err := os.Stat(env.installRoot); !os.IsNotExist(err) {
		t.Fatalf("install folder remains after helper: %v", err)
	}
	if last := env.calls[len(env.calls)-1]; last != "reg.exe delete "+uninstallRegistryKey+" /f" {
		t.Fatalf("last helper command = %q, want the registry removal", last)
	}
}

func TestFinishUninstallKeepsRegistryWhenProgramFilesRemain(t *testing.T) {
	for _, tc := range []struct {
		name         string
		removeExe    func(string) error
		removeFolder func(string) error
	}{
		{"exe locked", func(string) error {
			return errors.New("file is in use")
		}, os.RemoveAll},
		{"exe remains", func(string) error {
			return nil
		}, func(string) error {
			return nil
		}},
		{"folder remains", os.Remove, func(string) error {
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newFinishUninstallEnv(t)
			removeInstalledExe = func(path string) error {
				env.steps = append(env.steps, "exe")
				return tc.removeExe(path)
			}
			removeInstalledFolder = func(path string) error {
				env.steps = append(env.steps, "folder")
				return tc.removeFolder(path)
			}
			runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
				env.calls = append(env.calls, name+" "+strings.Join(args, " "))
				return nil, nil
			}
			showError := func(message string) {
				env.dialogs = append(env.dialogs, message)
			}
			wait := func(context.Context, int) error {
				env.steps = append(env.steps, "wait")
				return nil
			}
			err := finishUninstallWith(context.Background(), 42, wait, showError, runner)
			if err == nil || !strings.Contains(err.Error(), "cannot finish removing") {
				t.Fatalf("finishUninstallWith() = %v, want a program files error", err)
			}
			if len(env.dialogs) != 1 || !strings.Contains(env.dialogs[0], "cannot finish removing") {
				t.Fatalf("error windows = %v, want one window with the error", env.dialogs)
			}
			for _, call := range env.calls {
				if strings.HasPrefix(call, "reg.exe") {
					t.Errorf("registry was touched although program files remain: %q", call)
				}
			}
		})
	}
}

func TestFinishUninstallRegistryQueryExitCodes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    int
		wantErr bool
	}{
		{"key already absent", 1, false},
		{"query failure", 5, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newFinishUninstallEnv(t)
			runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
				env.calls = append(env.calls, name+" "+strings.Join(args, " "))
				if name == "reg.exe" && len(args) > 0 && args[0] == "query" {
					return []byte("ERROR"), fakeExitError{code: tc.code}
				}
				return nil, errors.New("unexpected command: " + name + " " + strings.Join(args, " "))
			}
			showError := func(message string) {
				env.dialogs = append(env.dialogs, message)
			}
			wait := func(context.Context, int) error {
				env.steps = append(env.steps, "wait")
				return nil
			}
			err := finishUninstallWith(context.Background(), 42, wait, showError, runner)
			if (err != nil) != tc.wantErr {
				t.Fatalf("finishUninstallWith() = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				if len(env.dialogs) != 1 || !strings.Contains(env.dialogs[0], "cannot check Open Print Room in Installed apps") {
					t.Fatalf("error windows = %v, want the registry query error", env.dialogs)
				}
			} else if len(env.dialogs) != 0 {
				t.Errorf("error windows = %v, want none", env.dialogs)
			}
			for _, call := range env.calls {
				if strings.Contains(call, "reg.exe delete") {
					t.Errorf("registry was deleted after query exit %d: %q", tc.code, call)
				}
			}
		})
	}
}

func TestFinishUninstallRejectsInvalidParentPID(t *testing.T) {
	env := newFinishUninstallEnv(t)
	runnerCalls := 0
	runWindowsCommand = func(context.Context, string, ...string) ([]byte, error) {
		runnerCalls++
		return nil, errors.New("unexpected command")
	}
	showUninstallErrorFunc = func(message string) {
		env.dialogs = append(env.dialogs, message)
	}
	for _, value := range []string{"", "abc", "0", "-5", "12x"} {
		if err := finishUninstallPlatform(value); err == nil {
			t.Errorf("finishUninstallPlatform(%q) = nil, want error", value)
		}
	}
	if pid, err := parseFinishUninstallPID("123"); err != nil || pid != 123 {
		t.Errorf("parseFinishUninstallPID(123) = %d, %v, want 123, nil", pid, err)
	}
	if runnerCalls != 0 {
		t.Errorf("commands ran before the parent process id was validated: %d", runnerCalls)
	}
	if len(env.dialogs) != 0 {
		t.Errorf("error windows = %v, want none", env.dialogs)
	}
	if _, err := os.Stat(env.exe); err != nil {
		t.Errorf("program file was removed before the parent process id was validated: %v", err)
	}
	if info, err := os.Stat(env.installRoot); err != nil || !info.IsDir() {
		t.Errorf("install folder was removed before the parent process id was validated: info=%v err=%v", info, err)
	}
}

func TestSelfDeleteScriptRetriesAndIsBounded(t *testing.T) {
	script := selfDeleteScript(`C:\app\print-pc.exe`, `C:\app`)
	for _, want := range []string{
		fmt.Sprintf("for /l %%i in (1,1,%d)", selfDeleteAttempts),
		`del /f /q "C:\app\print-pc.exe"`,
		`ping -n 2 127.0.0.1`,
		`rmdir /q "C:\app"`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("self-delete script does not contain %q:\n%s", want, script)
		}
	}
}
