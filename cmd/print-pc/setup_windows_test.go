//go:build windows

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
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

func TestRegisterAppWritesInstalledAppsEntry(t *testing.T) {
	var calls [][]string
	runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
		record := append([]string{name}, args...)
		calls = append(calls, record)
		return nil, nil
	}
	directory := `C:\Program Files\Open Print Room`
	if err := registerAppWith(context.Background(), runner, "1.0.0", directory); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 8 {
		t.Fatalf("registry calls = %d, want 8", len(calls))
	}
	values := map[string]string{}
	for _, call := range calls {
		if call[0] != "reg.exe" || call[1] != "add" || call[2] != uninstallRegistryKey {
			t.Fatalf("unexpected registry call %v", call)
		}
		var valueName, valueData string
		for i := 3; i < len(call)-1; i++ {
			if call[i] == "/v" {
				valueName = call[i+1]
			}
			if call[i] == "/d" {
				valueData = call[i+1]
			}
		}
		values[valueName] = valueData
	}
	if values["DisplayName"] != "Open Print Room" {
		t.Errorf("DisplayName = %q", values["DisplayName"])
	}
	if values["DisplayVersion"] != "1.0.0" {
		t.Errorf("DisplayVersion = %q", values["DisplayVersion"])
	}
	if values["Publisher"] != "Open Print Room" {
		t.Errorf("Publisher = %q", values["Publisher"])
	}
	if values["InstallLocation"] != directory {
		t.Errorf("InstallLocation = %q", values["InstallLocation"])
	}
	wantUninstall := `"C:\Program Files\Open Print Room\print-pc.exe" -uninstall-all`
	if values["UninstallString"] != wantUninstall {
		t.Errorf("UninstallString = %q, want %q", values["UninstallString"], wantUninstall)
	}
	if values["NoModify"] != "1" || values["NoRepair"] != "1" {
		t.Errorf("NoModify/NoRepair = %q/%q", values["NoModify"], values["NoRepair"])
	}
}

func TestRemoveAppRegistration(t *testing.T) {
	var calls []string
	runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		switch {
		case name == "reg.exe" && len(args) == 2 && args[0] == "query" && args[1] == uninstallRegistryKey:
			return []byte("DisplayName    REG_SZ    Open Print Room"), nil
		case name == "reg.exe" && len(args) == 3 && args[0] == "delete" && args[1] == uninstallRegistryKey && args[2] == "/f":
			return nil, nil
		default:
			t.Fatalf("unexpected registry call %s %v", name, args)
			return nil, nil
		}
	}
	if err := removeAppRegistration(context.Background(), runner); err != nil {
		t.Fatal(err)
	}
	wantCalls := []string{
		"reg.exe query " + uninstallRegistryKey,
		"reg.exe delete " + uninstallRegistryKey + " /f",
	}
	if len(calls) != len(wantCalls) || calls[0] != wantCalls[0] || calls[1] != wantCalls[1] {
		t.Errorf("registry calls = %v, want %v", calls, wantCalls)
	}

	missingCalls := 0
	missing := func(_ context.Context, name string, args ...string) ([]byte, error) {
		missingCalls++
		if name != "reg.exe" || len(args) != 2 || args[0] != "query" || args[1] != uninstallRegistryKey {
			t.Fatalf("unexpected registry call for a missing key: %s %v", name, args)
		}
		// Localised text, as on a non-English Windows.
		return []byte("ERROR: Der angegebene Registrierungsschlüssel wurde nicht gefunden."), fakeExitError{code: 1}
	}
	if err := removeAppRegistration(context.Background(), missing); err != nil {
		t.Fatalf("missing registry key should be treated as removed: %v", err)
	}
	if missingCalls != 1 {
		t.Errorf("missing key calls = %d, want 1 query and no delete", missingCalls)
	}

	for _, code := range []int{2, 5} {
		queryCalls := 0
		queryFailed := func(_ context.Context, name string, args ...string) ([]byte, error) {
			queryCalls++
			if name != "reg.exe" || len(args) != 2 || args[0] != "query" || args[1] != uninstallRegistryKey {
				t.Fatalf("unexpected registry call when query exits %d: %s %v", code, name, args)
			}
			return []byte("ERROR: Access is denied."), fakeExitError{code: code}
		}
		if err := removeAppRegistration(context.Background(), queryFailed); err == nil {
			t.Fatalf("registry query exiting %d was treated as a missing key", code)
		}
		if queryCalls != 1 {
			t.Errorf("query exit %d calls = %d, want 1 query and no delete", code, queryCalls)
		}
	}

	denied := func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "reg.exe" && len(args) > 0 && args[0] == "query" {
			return []byte("DisplayName    REG_SZ    Open Print Room"), nil
		}
		return []byte("ERROR: Access is denied."), errors.New("exit status 5")
	}
	if err := removeAppRegistration(context.Background(), denied); err == nil {
		t.Fatal("access denied registry delete returned no error")
	}
}

func TestEnumPrintersFirstCallErrorIsReported(t *testing.T) {
	if err := enumPrintersFirstCallError(0, syscall.Errno(1722)); err == nil {
		t.Fatal("spooler failure was not reported")
	}
	if err := enumPrintersFirstCallError(0, errorInsufficientBuffer); err != nil {
		t.Fatalf("insufficient buffer should continue listing: %v", err)
	}
	if err := enumPrintersFirstCallError(1, nil); err != nil {
		t.Fatalf("successful first call returned an error: %v", err)
	}
}

func TestUninstallAllRemovesServiceRegistryDataAndFiles(t *testing.T) {
	programData := t.TempDir()
	t.Setenv("ProgramData", programData)
	oldInstallDir := installDir
	t.Cleanup(func() { installDir = oldInstallDir })
	installRoot := filepath.Join(t.TempDir(), "Program Files", "Open Print Room")
	installDir = installRoot
	if err := os.MkdirAll(installRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(installRoot, "print-pc.exe")
	for _, path := range []string{
		exe,
		filepath.Join(installRoot, "print-pc.old.exe"),
	} {
		if err := os.WriteFile(path, []byte("program"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dataRoot := filepath.Join(programData, "Open Print Room")
	for _, path := range []string{
		filepath.Join(dataRoot, "print-pc.json"),
		filepath.Join(dataRoot, "print-pc-install-state"),
		filepath.Join(dataRoot, "logs", "print-pc.log"),
		filepath.Join(dataRoot, "tmp", "job.pdf"),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		content := "data"
		if strings.HasSuffix(path, "print-pc-install-state") {
			content = "enabled-by-install\n"
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	oldRunner := runWindowsCommand
	t.Cleanup(func() { runWindowsCommand = oldRunner })
	var calls []string
	runWindowsCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		switch {
		case name == "sc.exe" && len(args) > 0 && args[0] == "query":
			return []byte("FAILED 1060: The specified service does not exist as an installed service."), errors.New("exit status 1060")
		case name == "sc.exe":
			return nil, nil
		case strings.HasSuffix(strings.ToLower(name), "wevtutil.exe"):
			return nil, nil
		case name == "reg.exe":
			return nil, nil
		}
		return nil, errors.New("unexpected command")
	}
	oldExecutable := executablePath
	t.Cleanup(func() { executablePath = oldExecutable })
	executablePath = func() (string, error) { return exe, nil }
	oldSelfDelete := startSelfDelete
	t.Cleanup(func() { startSelfDelete = oldSelfDelete })
	var deletedExe, deletedDir string
	startSelfDelete = func(exePath, dir string) error {
		deletedExe = exePath
		deletedDir = dir
		return nil
	}

	if err := uninstallAllWith(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dataRoot); !os.IsNotExist(err) {
		t.Fatalf("data folder remains after uninstall: %v", err)
	}
	if _, err := os.Stat(filepath.Join(installRoot, "print-pc.old.exe")); !os.IsNotExist(err) {
		t.Fatalf("old program file remains after uninstall: %v", err)
	}
	if _, err := os.Stat(exe); err != nil {
		t.Fatalf("running program was removed before it could schedule self-delete: %v", err)
	}
	if deletedExe != exe || deletedDir != installRoot {
		t.Errorf("self delete = %q %q, want %q %q", deletedExe, deletedDir, exe, installRoot)
	}
	joined := strings.Join(calls, "\n")
	for _, want := range []string{
		"sc.exe stop " + serviceName,
		"sc.exe delete " + serviceName,
		"reg.exe delete " + uninstallRegistryKey + " /f",
		"wevtutil.exe sl Microsoft-Windows-PrintService/Operational /e:false",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("uninstall calls do not contain %q:\n%s", want, joined)
		}
	}
}

func TestUninstallAllFromOutsideInstallFolderRemovesWholeFolder(t *testing.T) {
	programData := t.TempDir()
	t.Setenv("ProgramData", programData)
	oldInstallDir := installDir
	t.Cleanup(func() { installDir = oldInstallDir })
	installRoot := filepath.Join(t.TempDir(), "Program Files", "Open Print Room")
	installDir = installRoot
	if err := os.MkdirAll(installRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(installRoot, "print-pc.exe"), []byte("program"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldRunner := runWindowsCommand
	t.Cleanup(func() { runWindowsCommand = oldRunner })
	runWindowsCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "sc.exe" && len(args) > 0 && args[0] == "query" {
			return []byte("FAILED 1060: The specified service does not exist as an installed service."), errors.New("exit status 1060")
		}
		return nil, nil
	}
	oldExecutable := executablePath
	t.Cleanup(func() { executablePath = oldExecutable })
	executablePath = func() (string, error) { return filepath.Join(t.TempDir(), "OpenPrintRoom-Setup.exe"), nil }
	oldSelfDelete := startSelfDelete
	t.Cleanup(func() { startSelfDelete = oldSelfDelete })
	selfDeleteCalled := false
	startSelfDelete = func(exePath, dir string) error {
		selfDeleteCalled = true
		return nil
	}

	if err := uninstallAllWith(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(installRoot); !os.IsNotExist(err) {
		t.Fatalf("install folder remains after uninstall from outside: %v", err)
	}
	if selfDeleteCalled {
		t.Error("self delete was scheduled when the program is not inside the install folder")
	}
}

func TestUninstallAllAsksBeforeRemoving(t *testing.T) {
	programData := t.TempDir()
	t.Setenv("ProgramData", programData)
	oldInstallDir := installDir
	t.Cleanup(func() { installDir = oldInstallDir })
	installRoot := filepath.Join(t.TempDir(), "Program Files", "Open Print Room")
	installDir = installRoot
	if err := os.MkdirAll(installRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(installRoot, "print-pc.exe"), []byte("program"), 0o600); err != nil {
		t.Fatal(err)
	}
	dataRoot := filepath.Join(programData, "Open Print Room")
	if err := os.MkdirAll(dataRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataRoot, "print-pc.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldRunner := runWindowsCommand
	t.Cleanup(func() { runWindowsCommand = oldRunner })
	runWindowsCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
		t.Fatalf("uninstall ran a command after the person said no: %s %v", name, args)
		return nil, nil
	}
	oldConfirm := confirmUninstallFunc
	t.Cleanup(func() { confirmUninstallFunc = oldConfirm })
	confirmUninstallFunc = func() bool { return false }
	oldExecutable := executablePath
	t.Cleanup(func() { executablePath = oldExecutable })
	executablePath = func() (string, error) { return filepath.Join(installRoot, "print-pc.exe"), nil }

	if err := uninstallAllWith(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dataRoot, "print-pc.json")); err != nil {
		t.Fatalf("uninstall removed data after the person said no: %v", err)
	}
	if _, err := os.Stat(filepath.Join(installRoot, "print-pc.exe")); err != nil {
		t.Fatalf("uninstall removed program files after the person said no: %v", err)
	}
}

func TestUninstallAllStopsWhenServiceRemovalFails(t *testing.T) {
	programData := t.TempDir()
	t.Setenv("ProgramData", programData)
	oldInstallDir := installDir
	t.Cleanup(func() { installDir = oldInstallDir })
	installRoot := filepath.Join(t.TempDir(), "Program Files", "Open Print Room")
	installDir = installRoot
	if err := os.MkdirAll(installRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	dataRoot := filepath.Join(programData, "Open Print Room")
	if err := os.MkdirAll(dataRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataRoot, "print-pc.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldRunner := runWindowsCommand
	t.Cleanup(func() { runWindowsCommand = oldRunner })
	registryCalled := false
	runWindowsCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "reg.exe" {
			registryCalled = true
			return nil, nil
		}
		if name == "sc.exe" && len(args) > 0 && args[0] == "delete" {
			return []byte("ERROR: Access is denied."), errors.New("exit status 5")
		}
		if name == "sc.exe" && len(args) > 0 && args[0] == "query" {
			return []byte("STATE : 1 STOPPED"), nil
		}
		return nil, nil
	}
	if err := uninstallAllWith(context.Background(), true); err == nil {
		t.Fatal("uninstall succeeded although the service could not be removed")
	}
	if registryCalled {
		t.Error("registry entry was removed although the service removal failed")
	}
	if _, err := os.Stat(filepath.Join(dataRoot, "print-pc.json")); err != nil {
		t.Fatalf("data was removed although the service removal failed: %v", err)
	}
}

func TestUninstallAllContinuesWhenRegistryKeyIsMissing(t *testing.T) {
	programData := t.TempDir()
	t.Setenv("ProgramData", programData)
	oldInstallDir := installDir
	t.Cleanup(func() { installDir = oldInstallDir })
	installRoot := filepath.Join(t.TempDir(), "Program Files", "Open Print Room")
	installDir = installRoot
	if err := os.MkdirAll(installRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(installRoot, "print-pc.exe")
	if err := os.WriteFile(exe, []byte("program"), 0o600); err != nil {
		t.Fatal(err)
	}
	dataRoot := filepath.Join(programData, "Open Print Room")
	if err := os.MkdirAll(dataRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataRoot, "print-pc.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldRunner := runWindowsCommand
	t.Cleanup(func() { runWindowsCommand = oldRunner })
	registryDeletes := 0
	runWindowsCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "sc.exe" && len(args) > 0 && args[0] == "query":
			return []byte("FAILED 1060: The specified service does not exist as an installed service."), errors.New("exit status 1060")
		case name == "reg.exe" && len(args) > 0 && args[0] == "query":
			return []byte("ERROR: The system was unable to find the specified registry key or value."), fakeExitError{code: 1}
		case name == "reg.exe" && len(args) > 0 && args[0] == "delete":
			registryDeletes++
			return nil, nil
		}
		return nil, nil
	}
	oldExecutable := executablePath
	t.Cleanup(func() { executablePath = oldExecutable })
	executablePath = func() (string, error) { return exe, nil }
	oldSelfDelete := startSelfDelete
	t.Cleanup(func() { startSelfDelete = oldSelfDelete })
	selfDeleteCalled := false
	startSelfDelete = func(exePath, dir string) error {
		selfDeleteCalled = true
		return nil
	}

	if err := uninstallAllWith(context.Background(), true); err != nil {
		t.Fatalf("missing registry key stopped uninstall: %v", err)
	}
	if registryDeletes != 0 {
		t.Errorf("registry delete calls = %d, want 0", registryDeletes)
	}
	if _, err := os.Stat(dataRoot); !os.IsNotExist(err) {
		t.Fatalf("data folder remains after uninstall: %v", err)
	}
	if _, err := os.Stat(exe); err != nil {
		t.Fatalf("running program was removed before self-delete: %v", err)
	}
	if !selfDeleteCalled {
		t.Error("self delete was not scheduled")
	}
}

func TestUninstallAllStopsWhenRegistryQueryFails(t *testing.T) {
	programData := t.TempDir()
	t.Setenv("ProgramData", programData)
	oldInstallDir := installDir
	t.Cleanup(func() { installDir = oldInstallDir })
	installRoot := filepath.Join(t.TempDir(), "Program Files", "Open Print Room")
	installDir = installRoot
	if err := os.MkdirAll(installRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(installRoot, "print-pc.exe")
	oldExe := filepath.Join(installRoot, "print-pc.old.exe")
	for _, path := range []string{exe, oldExe} {
		if err := os.WriteFile(path, []byte("program"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dataRoot := filepath.Join(programData, "Open Print Room")
	if err := os.MkdirAll(dataRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	dataFile := filepath.Join(dataRoot, "print-pc.json")
	if err := os.WriteFile(dataFile, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldRunner := runWindowsCommand
	t.Cleanup(func() { runWindowsCommand = oldRunner })
	registryDeleted := false
	runWindowsCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "sc.exe" && len(args) > 0 && args[0] == "query":
			return []byte("FAILED 1060: The specified service does not exist as an installed service."), errors.New("exit status 1060")
		case name == "reg.exe" && len(args) > 0 && args[0] == "query":
			return []byte("ERROR: Access is denied."), fakeExitError{code: 5}
		case name == "reg.exe" && len(args) > 0 && args[0] == "delete":
			registryDeleted = true
			return nil, nil
		}
		return nil, nil
	}
	oldExecutable := executablePath
	t.Cleanup(func() { executablePath = oldExecutable })
	executablePath = func() (string, error) { return exe, nil }
	oldSelfDelete := startSelfDelete
	t.Cleanup(func() { startSelfDelete = oldSelfDelete })
	selfDeleteCalled := false
	startSelfDelete = func(exePath, dir string) error {
		selfDeleteCalled = true
		return nil
	}

	err := uninstallAllWith(context.Background(), true)
	if err == nil {
		t.Fatal("uninstall succeeded although the registry query was denied")
	}
	if registryDeleted {
		t.Error("registry entry was deleted although its query failed")
	}
	if selfDeleteCalled {
		t.Error("self delete was scheduled although the registry query failed")
	}
	for _, path := range []string{dataFile, exe, oldExe} {
		if _, statErr := os.Stat(path); statErr != nil {
			t.Errorf("uninstall removed %s although the registry query failed: %v", path, statErr)
		}
	}
}

func TestUninstallAllWaitsForServiceStoppedBeforeRemovingFiles(t *testing.T) {
	programData := t.TempDir()
	t.Setenv("ProgramData", programData)
	oldInstallDir := installDir
	t.Cleanup(func() { installDir = oldInstallDir })
	installRoot := filepath.Join(t.TempDir(), "Program Files", "Open Print Room")
	installDir = installRoot
	if err := os.MkdirAll(installRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(installRoot, "print-pc.exe")
	oldExe := filepath.Join(installRoot, "print-pc.old.exe")
	for _, path := range []string{exe, oldExe} {
		if err := os.WriteFile(path, []byte("program"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dataRoot := filepath.Join(programData, "Open Print Room")
	if err := os.MkdirAll(dataRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	dataFile := filepath.Join(dataRoot, "print-pc.json")
	if err := os.WriteFile(dataFile, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	oldRunner := runWindowsCommand
	t.Cleanup(func() { runWindowsCommand = oldRunner })
	queries := 0
	stopped := false
	filesPresent := true
	deleteBeforeStopped := false
	runWindowsCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "sc.exe" && len(args) > 0 {
			switch args[0] {
			case "stop":
				return nil, nil
			case "query":
				queries++
				for _, path := range []string{exe, oldExe, dataFile} {
					if _, err := os.Stat(path); err != nil {
						filesPresent = false
					}
				}
				if queries == 1 {
					return []byte("STATE              : 3  STOP_PENDING"), nil
				}
				stopped = true
				return []byte("STATE              : 1  STOPPED"), nil
			case "delete":
				if !stopped {
					deleteBeforeStopped = true
				}
				return nil, nil
			}
		}
		return nil, nil
	}
	oldExecutable := executablePath
	t.Cleanup(func() { executablePath = oldExecutable })
	executablePath = func() (string, error) { return exe, nil }
	oldSelfDelete := startSelfDelete
	t.Cleanup(func() { startSelfDelete = oldSelfDelete })
	selfDeleteCalled := false
	startSelfDelete = func(exePath, dir string) error {
		selfDeleteCalled = true
		return nil
	}

	if err := uninstallAllWith(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if queries != 2 {
		t.Errorf("service state queries = %d, want 2", queries)
	}
	if !filesPresent {
		t.Error("program or data files were removed before the service reached STOPPED")
	}
	if deleteBeforeStopped {
		t.Error("sc delete ran before the service reached STOPPED")
	}
	if _, err := os.Stat(dataRoot); !os.IsNotExist(err) {
		t.Fatalf("data folder remains after uninstall: %v", err)
	}
	if _, err := os.Stat(oldExe); !os.IsNotExist(err) {
		t.Fatalf("old program file remains after uninstall: %v", err)
	}
	if _, err := os.Stat(exe); err != nil {
		t.Fatalf("running program was removed before self-delete: %v", err)
	}
	if !selfDeleteCalled {
		t.Error("self delete was not scheduled")
	}
}

func TestSelfDeleteScriptRetriesAndIsBounded(t *testing.T) {
	exe := `C:\Program Files\Open Print Room\print-pc.exe`
	dir := `C:\Program Files\Open Print Room`
	script := selfDeleteScript(exe, dir)
	if selfDeleteAttempts < 2 {
		t.Fatalf("self-delete attempts = %d, want retries", selfDeleteAttempts)
	}
	for _, want := range []string{
		fmt.Sprintf("for /l %%i in (1,1,%d)", selfDeleteAttempts),
		`del /f /q "` + exe + `"`,
		`if exist "` + exe + `"`,
		`ping -n 2 127.0.0.1`,
		`rmdir /q "` + dir + `"`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("self-delete script does not contain %q:\n%s", want, script)
		}
	}
}

func TestSelfDeleteRemovesUnlockedFile(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(root, "print-pc.exe")
	if err := os.WriteFile(exe, []byte("program"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := startSelfDelete(exe, root); err != nil {
		t.Fatalf("startSelfDelete() = %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := os.Stat(exe)
		if os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("self-delete did not remove %s", exe)
		}
		time.Sleep(50 * time.Millisecond)
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		_, err := os.Stat(root)
		if os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("self-delete did not remove %s", root)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestUninstallAllReportsSelfDeleteFailure(t *testing.T) {
	programData := t.TempDir()
	t.Setenv("ProgramData", programData)
	oldInstallDir := installDir
	t.Cleanup(func() { installDir = oldInstallDir })
	installRoot := filepath.Join(t.TempDir(), "Program Files", "Open Print Room")
	installDir = installRoot
	if err := os.MkdirAll(installRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(installRoot, "print-pc.exe")
	if err := os.WriteFile(exe, []byte("program"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldRunner := runWindowsCommand
	t.Cleanup(func() { runWindowsCommand = oldRunner })
	runWindowsCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "sc.exe" && len(args) > 0 && args[0] == "query" {
			return []byte("STATE              : 1  STOPPED"), nil
		}
		return nil, nil
	}
	oldExecutable := executablePath
	t.Cleanup(func() { executablePath = oldExecutable })
	executablePath = func() (string, error) { return exe, nil }
	oldSelfDelete := startSelfDelete
	t.Cleanup(func() { startSelfDelete = oldSelfDelete })
	startSelfDelete = func(exePath, dir string) error {
		return errors.New("cannot start cmd")
	}

	err := uninstallAllWith(context.Background(), true)
	if err == nil {
		t.Fatal("uninstall succeeded although self-delete could not start")
	}
	if !strings.Contains(err.Error(), "cannot finish removing the Open Print Room program files") {
		t.Errorf("uninstall error = %v", err)
	}
	if _, statErr := os.Stat(exe); statErr != nil {
		t.Fatalf("running program was removed before self-delete: %v", statErr)
	}
}

func TestUninstallAllReportsProgramFilesThatRemain(t *testing.T) {
	programData := t.TempDir()
	t.Setenv("ProgramData", programData)
	oldInstallDir := installDir
	t.Cleanup(func() { installDir = oldInstallDir })
	installRoot := filepath.Join(t.TempDir(), "Program Files", "Open Print Room")
	installDir = installRoot
	if err := os.MkdirAll(installRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(installRoot, "print-pc.exe")
	locked := filepath.Join(installRoot, "print-pc.old.exe")
	for _, path := range []string{exe, locked} {
		if err := os.WriteFile(path, []byte("program"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldRunner := runWindowsCommand
	t.Cleanup(func() { runWindowsCommand = oldRunner })
	runWindowsCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "sc.exe" && len(args) > 0 && args[0] == "query" {
			return []byte("STATE              : 1  STOPPED"), nil
		}
		return nil, nil
	}
	oldExecutable := executablePath
	t.Cleanup(func() { executablePath = oldExecutable })
	executablePath = func() (string, error) { return exe, nil }
	oldSelfDelete := startSelfDelete
	t.Cleanup(func() { startSelfDelete = oldSelfDelete })
	startSelfDelete = func(exePath, dir string) error {
		return nil
	}
	lockedName, err := syscall.UTF16PtrFromString(locked)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := syscall.CreateFile(lockedName, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("cannot lock program file: %v", err)
	}
	defer syscall.CloseHandle(handle)

	err = uninstallAllWith(context.Background(), true)
	if err == nil {
		t.Fatal("uninstall succeeded although a program file was locked")
	}
	if !strings.Contains(err.Error(), "cannot remove the Open Print Room program files") {
		t.Errorf("uninstall error = %v", err)
	}
}

func TestOnlyRunningProgramRemains(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(root, "print-pc.exe")
	if err := os.WriteFile(exe, []byte("program"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := onlyRunningProgramRemains(root, exe); err != nil {
		t.Fatalf("only the running program should be accepted: %v", err)
	}
	extra := filepath.Join(root, "print-pc.old.exe")
	if err := os.WriteFile(extra, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := onlyRunningProgramRemains(root, exe); err == nil {
		t.Fatal("a remaining program file was not reported")
	}
	if err := onlyRunningProgramRemains(filepath.Join(root, "missing"), exe); err != nil {
		t.Fatalf("missing install folder should not report remaining files: %v", err)
	}
}

type fakeSetupDriver struct {
	version uint32
	err     error
}

func (f fakeSetupDriver) DriverVersion(queue string) (uint32, error) {
	return f.version, f.err
}

type fakeSetupSpoolCall struct {
	queue    string
	docName  string
	dataType string
	data     []byte
}

type fakeSetupSpooler struct {
	calls []fakeSetupSpoolCall
	err   error
}

func (f *fakeSetupSpooler) Spool(queue, docName, dataType string, data []byte) error {
	f.calls = append(f.calls, fakeSetupSpoolCall{
		queue:    queue,
		docName:  docName,
		dataType: dataType,
		data:     append([]byte(nil), data...),
	})
	return f.err
}

func TestPrintTestPageUsesDriverDataTypeAndPDF(t *testing.T) {
	oldDriver := setupDriver
	oldSpooler := setupSpooler
	t.Cleanup(func() {
		setupDriver = oldDriver
		setupSpooler = oldSpooler
	})
	cases := []struct {
		version  uint32
		dataType string
	}{
		{version: 3, dataType: dataTypeRAW},
		{version: 4, dataType: dataTypeXPSPass},
	}
	for _, tc := range cases {
		driver := fakeSetupDriver{version: tc.version}
		spool := &fakeSetupSpooler{}
		setupDriver = driver
		setupSpooler = spool
		if err := (windowsSetupSystem{}).PrintTestPage("Harbour Front", "Front office"); err != nil {
			t.Fatalf("PrintTestPage version %d: %v", tc.version, err)
		}
		if len(spool.calls) != 1 {
			t.Fatalf("spool calls = %d, want 1", len(spool.calls))
		}
		call := spool.calls[0]
		if call.queue != "Harbour Front" || call.dataType != tc.dataType {
			t.Errorf("spool call = %q %q, want Harbour Front %q", call.queue, call.dataType, tc.dataType)
		}
		if !bytes.HasPrefix(call.data, []byte("%PDF-1.4\n")) || !bytes.Contains(call.data, []byte("Open Print Room test page")) {
			t.Errorf("test page data is not the setup PDF")
		}
	}

	setupDriver = fakeSetupDriver{err: errors.New("driver read failed")}
	setupSpooler = &fakeSetupSpooler{}
	if err := (windowsSetupSystem{}).PrintTestPage("Harbour Front", "Front office"); err == nil {
		t.Fatal("PrintTestPage succeeded although the driver could not be read")
	}
	setupDriver = fakeSetupDriver{version: 99}
	if err := (windowsSetupSystem{}).PrintTestPage("Harbour Front", "Front office"); err == nil {
		t.Fatal("PrintTestPage succeeded with an unsupported driver version")
	}
	setupDriver = fakeSetupDriver{version: 3}
	setupSpooler = &fakeSetupSpooler{err: errors.New("spool failed")}
	if err := (windowsSetupSystem{}).PrintTestPage("Harbour Front", "Front office"); err == nil {
		t.Fatal("PrintTestPage succeeded although the spooler failed")
	}
}

func TestParsePrinterInfo4(t *testing.T) {
	first, err := syscall.UTF16FromString("Harbour Copy")
	if err != nil {
		t.Fatal(err)
	}
	second, err := syscall.UTF16FromString("Harbour Front")
	if err != nil {
		t.Fatal(err)
	}
	infos := []printerInfo4{
		{PrinterName: &first[0]},
		{PrinterName: &second[0]},
		{PrinterName: nil},
	}
	entrySize := int(unsafe.Sizeof(printerInfo4{}))
	raw := unsafe.Slice((*byte)(unsafe.Pointer(&infos[0])), entrySize*len(infos))
	got := parsePrinterInfo4(raw, uint32(len(infos)))
	want := []string{"Harbour Copy", "Harbour Front"}
	if len(got) != len(want) {
		t.Fatalf("parsePrinterInfo4 = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("parsePrinterInfo4[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	// Sorting is part of the listing contract.
	infos[0], infos[1] = infos[1], infos[0]
	got = parsePrinterInfo4(raw, 2)
	if len(got) != 2 || got[0] != "Harbour Copy" || got[1] != "Harbour Front" {
		t.Errorf("parsePrinterInfo4 is not sorted: %v", got)
	}
}

func TestExistingInstallChecksConfigProgramServiceAndRegistry(t *testing.T) {
	programData := t.TempDir()
	t.Setenv("ProgramData", programData)
	oldInstallDir := installDir
	t.Cleanup(func() { installDir = oldInstallDir })
	installRoot := filepath.Join(t.TempDir(), "Program Files", "Open Print Room")
	installDir = installRoot
	if err := os.MkdirAll(installRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(programData, "Open Print Room", "print-pc.json")
	oldRunner := runWindowsCommand
	t.Cleanup(func() { runWindowsCommand = oldRunner })
	registryPresent := false
	runWindowsCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "sc.exe" && len(args) > 0 && args[0] == "query" {
			return []byte("FAILED 1060: The specified service does not exist as an installed service."), errors.New("exit status 1060")
		}
		if name == "reg.exe" && len(args) > 0 && args[0] == "query" {
			if registryPresent {
				return []byte("DisplayName    REG_SZ    Open Print Room"), nil
			}
			return []byte("ERROR: The system was unable to find the specified registry key or value."), errors.New("exit status 1")
		}
		return nil, errors.New("unexpected command")
	}
	ctx := context.Background()
	system := windowsSetupSystem{}
	existing, err := system.ExistingInstall(ctx, configPath)
	if err != nil {
		t.Fatal(err)
	}
	if existing {
		t.Fatal("fresh computer reported as existing install")
	}

	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	existing, err = system.ExistingInstall(ctx, configPath)
	if err != nil || !existing {
		t.Fatalf("config file not detected: existing=%v err=%v", existing, err)
	}
	if err := os.Remove(configPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(installRoot, "print-pc.exe"), []byte("program"), 0o600); err != nil {
		t.Fatal(err)
	}
	existing, err = system.ExistingInstall(ctx, configPath)
	if err != nil || !existing {
		t.Fatalf("installed program not detected: existing=%v err=%v", existing, err)
	}
	if err := os.Remove(filepath.Join(installRoot, "print-pc.exe")); err != nil {
		t.Fatal(err)
	}
	registryPresent = true
	existing, err = system.ExistingInstall(ctx, configPath)
	if err != nil || !existing {
		t.Fatalf("Installed apps entry not detected: existing=%v err=%v", existing, err)
	}

	runWindowsCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
		return []byte("access denied"), errors.New("exit status 5")
	}
	if _, err := system.ExistingInstall(ctx, configPath); err == nil {
		t.Fatal("service check failure was not reported")
	}
}
