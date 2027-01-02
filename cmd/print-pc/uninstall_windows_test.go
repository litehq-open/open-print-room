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
	oldSelfDelete, oldConfirm, oldShowError := startSelfDelete, confirmUninstallFunc, showUninstallErrorFunc
	oldRunner := runWindowsCommand
	t.Cleanup(func() {
		installDir, executablePath = oldInstallDir, oldExecutable
		startSelfDelete, confirmUninstallFunc, showUninstallErrorFunc = oldSelfDelete, oldConfirm, oldShowError
		runWindowsCommand = oldRunner
	})
	installDir = installRoot
	executablePath = func() (string, error) { return env.exe, nil }
	startSelfDelete = func(string, string) error {
		env.steps = append(env.steps, "self-delete")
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

func TestUninstallAllRemovesEverythingAndRegistryLast(t *testing.T) {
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
			env.steps = append(env.steps, "registry")
			if _, err := os.Stat(env.dataRoot); !os.IsNotExist(err) {
				t.Errorf("data folder remains when the registry entry is removed: %v", err)
			}
			if _, err := os.Stat(filepath.Join(env.installRoot, "old.exe")); !os.IsNotExist(err) {
				t.Errorf("old program file remains when the registry entry is removed: %v", err)
			}
			if _, err := os.Stat(env.exe); err != nil {
				t.Errorf("running program was removed before the registry entry: %v", err)
			}
			return nil, nil, true
		}
		return nil, nil, false
	})
	removed, err := uninstallAllWith(context.Background(), false)
	if err != nil || !removed {
		t.Fatalf("uninstallAllWith() = %v, %v, want true, nil", removed, err)
	}
	if got := strings.Join(env.steps, ","); got != "confirm,service,self-delete,registry" {
		t.Fatalf("uninstall steps = %s, want confirm,service,self-delete,registry", got)
	}
	if _, err := os.Stat(env.dataRoot); !os.IsNotExist(err) {
		t.Fatalf("data folder remains after uninstall: %v", err)
	}
	if len(env.dialogs) != 0 {
		t.Errorf("error windows = %v, want none", env.dialogs)
	}
	if last := env.calls[len(env.calls)-1]; last != "reg.exe delete "+uninstallRegistryKey+" /f" {
		t.Fatalf("last uninstall command = %q, want the registry removal", last)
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
	for _, call := range env.calls {
		if strings.HasPrefix(call, "reg.exe") {
			t.Errorf("registry was touched although an earlier step failed: %q", call)
		}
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
