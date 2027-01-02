//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	uninstallRegistryKey  = `HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\OpenPrintRoom`
	appDisplayName        = "Open Print Room"
	appPublisherName      = "Open Print Room"
	mbYesNo               = 0x00000004
	mbIconError           = 0x00000010
	mbIconQuestion        = 0x00000020
	mbDefaultButton2      = 0x00000100
	idYes                 = 6
	selfDeleteAttempts    = 30
	finishHelperPrefix    = "OpenPrintRoom-finish-"
	finishUninstallWait   = 60 * time.Second
	processSynchronize    = 0x00100000
	waitObject0           = 0x00000000
	waitTimeout           = 0x00000102
	errorInvalidParameter = 87
	detachedProcess       = 0x00000008
	createNewProcessGroup = 0x00000200
)

var (
	uninstallUser32DLL       = syscall.NewLazyDLL("user32.dll")
	procUninstallMessageBoxW = uninstallUser32DLL.NewProc("MessageBoxW")

	startFinishUninstall = launchFinishUninstall

	removeInstalledExe    = os.Remove
	removeInstalledFolder = os.RemoveAll

	waitForParentExit      = waitForParentExitWindows
	confirmUninstallFunc   = confirmUninstallDialog
	showUninstallErrorFunc = showUninstallErrorDialog
)

// launchFinishUninstall copies the running program into a fresh random folder
// secured for SYSTEM and Administrators before the copy is placed, then starts
// the copy detached in helper mode with this process id. It never waits for
// the helper, so the running program can exit and release its own image.
func launchFinishUninstall() error {
	source, err := executablePath()
	if err != nil {
		return errors.New("cannot locate print-pc executable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	helperDir, err := os.MkdirTemp("", finishHelperPrefix)
	if err != nil {
		return errors.New("cannot prepare the Open Print Room cleanup helper")
	}
	if err := applyACL(ctx, helperDir, true); err != nil {
		_ = os.RemoveAll(helperDir)
		return errors.New("cannot secure the Open Print Room cleanup helper")
	}
	helperExe := filepath.Join(helperDir, "print-pc.exe")
	if err := copyExecutable(source, helperExe); err != nil {
		_ = os.RemoveAll(helperDir)
		return errors.New("cannot prepare the Open Print Room cleanup helper")
	}
	cmd := exec.Command(helperExe, "-finish-uninstall", strconv.Itoa(os.Getpid()))
	cmd.Dir = helperDir
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: detachedProcess | createNewProcessGroup,
	}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(helperDir)
		return errors.New("cannot start the Open Print Room cleanup helper")
	}
	_ = cmd.Process.Release()
	return nil
}

// finishUninstallPlatform is the detached helper mode. It takes only the
// parent process id and re-derives every path itself.
func finishUninstallPlatform(parentPIDText string) error {
	parentPID, err := parseFinishUninstallPID(parentPIDText)
	if err != nil {
		return err
	}
	err = finishUninstallWith(context.Background(), parentPID, waitForParentExit, showUninstallErrorFunc, runWindowsCommand)
	if err != nil {
		_ = scheduleHelperSelfDelete()
		return err
	}
	if err := scheduleHelperSelfDelete(); err != nil {
		showUninstallErrorFunc(err.Error())
		return err
	}
	return nil
}

// finishUninstallWith waits for the parent to exit, removes the installed
// executable and folder, verifies both are gone and only then removes the
// Installed apps entry. Any failure keeps the entry and shows a window.
func finishUninstallWith(ctx context.Context, parentPID int, wait func(context.Context, int) error, showError func(string), runner commandRunner) error {
	if parentPID <= 0 {
		return errors.New("finish-uninstall requires a positive parent process id")
	}
	if err := wait(ctx, parentPID); err != nil {
		showError(err.Error())
		return err
	}
	installRoot, dataRoot, err := installRoots()
	if err != nil {
		showError(err.Error())
		return err
	}
	if err := checkProtectedPaths(dataRoot, installRoot); err != nil {
		showError(err.Error())
		return err
	}
	exe := filepath.Join(installRoot, "print-pc.exe")
	if err := removeInstalledExe(exe); err != nil && !os.IsNotExist(err) {
		err = errors.New("cannot finish removing the Open Print Room program files")
		showError(err.Error())
		return err
	}
	if err := removeInstalledFolder(installRoot); err != nil && !os.IsNotExist(err) {
		err = errors.New("cannot finish removing the Open Print Room program files")
		showError(err.Error())
		return err
	}
	if _, err := os.Stat(exe); err == nil || !os.IsNotExist(err) {
		err = errors.New("cannot finish removing the Open Print Room program files")
		showError(err.Error())
		return err
	}
	if _, err := os.Stat(installRoot); err == nil || !os.IsNotExist(err) {
		err = errors.New("cannot finish removing the Open Print Room program files")
		showError(err.Error())
		return err
	}
	if err := removeAppRegistration(ctx, runner); err != nil {
		showError(err.Error())
		return err
	}
	return nil
}

// waitForParentExitWindows waits up to finishUninstallWait for pid to exit.
func waitForParentExitWindows(ctx context.Context, pid int) error {
	if pid <= 0 {
		return errors.New("parent process id is not valid")
	}
	handle, err := syscall.OpenProcess(processSynchronize, false, uint32(pid))
	if err != nil {
		if err == syscall.Errno(errorInvalidParameter) {
			return nil
		}
		return errors.New("cannot wait for the previous print-pc process")
	}
	defer syscall.CloseHandle(handle)
	deadline := time.Now().Add(finishUninstallWait)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return errors.New("the previous print-pc process did not exit")
		}
		waitMillis := uint32(remaining / time.Millisecond)
		if waitMillis > 1000 {
			waitMillis = 1000
		}
		if waitMillis == 0 {
			waitMillis = 1
		}
		event, err := syscall.WaitForSingleObject(handle, waitMillis)
		if err != nil {
			return errors.New("cannot wait for the previous print-pc process")
		}
		switch event {
		case waitObject0:
			return nil
		case waitTimeout:
			if ctx.Err() != nil {
				return errors.New("the previous print-pc process did not exit")
			}
		default:
			return errors.New("cannot wait for the previous print-pc process")
		}
	}
}

// scheduleHelperSelfDelete starts a bounded System32 cmd.exe detached to wait
// briefly for this helper to exit, then delete its own copy and folder.
func scheduleHelperSelfDelete() error {
	exe, err := executablePath()
	if err != nil {
		return errors.New("cannot locate the Open Print Room cleanup helper")
	}
	dir := filepath.Dir(exe)
	if !strings.HasPrefix(filepath.Base(dir), finishHelperPrefix) {
		return nil
	}
	system32, err := system32Path()
	if err != nil {
		return errors.New("cannot locate the Windows system folder")
	}
	cmdPath := filepath.Join(system32, "cmd.exe")
	cmd := exec.Command(cmdPath)
	cmd.Dir = system32
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine:       `"` + cmdPath + `" /s /c "` + selfDeleteScript(exe, dir) + `"`,
		CreationFlags: detachedProcess | createNewProcessGroup,
	}
	if err := cmd.Start(); err != nil {
		return errors.New("cannot remove the Open Print Room cleanup helper")
	}
	_ = cmd.Process.Release()
	return nil
}

// selfDeleteScript builds a bounded command that waits briefly and deletes the
// given file and folder, retrying while the process still holds the file.
func selfDeleteScript(exe, dir string) string {
	script := `ping -n 2 127.0.0.1 >nul & for /l %%i in (1,1,%d) do @(if exist "%s" (del /f /q "%s" >nul 2>&1 & ping -n 2 127.0.0.1 >nul)) & rmdir /q "%s"`
	return fmt.Sprintf(script, selfDeleteAttempts, exe, exe, dir)
}

func messageBox(text, title string, flags uintptr) bool {
	textPtr, _ := syscall.UTF16PtrFromString(text)
	titlePtr, _ := syscall.UTF16PtrFromString(title)
	if textPtr == nil || titlePtr == nil {
		return false
	}
	result, _, _ := procUninstallMessageBoxW.Call(
		0,
		uintptr(unsafe.Pointer(textPtr)),
		uintptr(unsafe.Pointer(titlePtr)),
		flags,
	)
	runtime.KeepAlive(textPtr)
	runtime.KeepAlive(titlePtr)
	return result == idYes
}

func confirmUninstallDialog() bool {
	return messageBox(
		"Remove Open Print Room?\n\nThis removes the print-pc service, the program and all settings and logs in the data folder.",
		appDisplayName,
		mbYesNo|mbIconQuestion|mbDefaultButton2,
	)
}

// showUninstallErrorDialog shows fixed text and paths, never settings or file contents.
func showUninstallErrorDialog(message string) {
	messageBox("Open Print Room could not finish removing itself:\n\n"+message, appDisplayName, mbIconError)
}

// registerAppWith writes the Installed apps entry with name, version and publisher.
func registerAppWith(ctx context.Context, runner commandRunner, version, directory string) error {
	exe := filepath.Join(directory, "print-pc.exe")
	values := [][3]string{
		{"DisplayName", "REG_SZ", appDisplayName},
		{"DisplayVersion", "REG_SZ", version},
		{"Publisher", "REG_SZ", appPublisherName},
		{"InstallLocation", "REG_SZ", directory},
		{"DisplayIcon", "REG_SZ", exe},
		{"UninstallString", "REG_SZ", `"` + exe + `" -uninstall-all`},
		{"NoModify", "REG_DWORD", "1"},
		{"NoRepair", "REG_DWORD", "1"},
	}
	for _, value := range values {
		if _, err := runner(ctx, "reg.exe", "add", uninstallRegistryKey, "/v", value[0], "/t", value[1], "/d", value[2], "/f"); err != nil {
			return errors.New("cannot add Open Print Room to Installed apps")
		}
	}
	return nil
}

// exitCodeError lets a missing registry key be told apart from a real failure.
type exitCodeError interface {
	ExitCode() int
}

// registryKeyMissing reports whether a reg.exe query failed only because the
// key is absent: reg.exe exits 1 for that, and any other code is a real error.
func registryKeyMissing(err error) bool {
	var exitErr exitCodeError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == 1
}

func removeAppRegistration(ctx context.Context, runner commandRunner) error {
	if _, err := runner(ctx, "reg.exe", "query", uninstallRegistryKey); err != nil {
		if registryKeyMissing(err) {
			return nil
		}
		return errors.New("cannot check Open Print Room in Installed apps")
	}
	if _, err := runner(ctx, "reg.exe", "delete", uninstallRegistryKey, "/f"); err != nil {
		return errors.New("cannot remove Open Print Room from Installed apps")
	}
	return nil
}

// uninstallAllPlatform asks for confirmation and reports whether it removed anything.
func uninstallAllPlatform() (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), installTimeout)
	defer cancel()
	return uninstallAllWith(ctx, false)
}

// uninstallAllWith removes the service and its event log change, the data
// folder and every program file except the running executable, then starts the
// detached cleanup helper. The helper removes the running executable, the
// program folder and last the Installed apps entry. Every error is shown in a
// window as well as returned.
func uninstallAllWith(ctx context.Context, confirmed bool) (bool, error) {
	if !confirmed && !confirmUninstallFunc() {
		return false, nil
	}
	if err := uninstallAllSteps(ctx); err != nil {
		showUninstallErrorFunc(err.Error())
		return false, err
	}
	return true, nil
}

func uninstallAllSteps(ctx context.Context) error {
	installRoot, dataRoot, err := installRoots()
	if err != nil {
		return err
	}
	if err := checkProtectedPaths(dataRoot, installRoot); err != nil {
		return err
	}
	if err := uninstallServiceWithContext(ctx); err != nil {
		return err
	}
	if err := removeFolder(dataRoot, "cannot remove the Open Print Room data folder"); err != nil {
		return err
	}
	if err := removeProgramFiles(installRoot); err != nil {
		return err
	}
	if err := startFinishUninstall(); err != nil {
		return errors.New("cannot finish removing the Open Print Room program files")
	}
	return nil
}

func removeFolder(path, message string) error {
	if err := os.RemoveAll(path); err != nil {
		return errors.New(message)
	}
	if _, err := os.Stat(path); err == nil || !os.IsNotExist(err) {
		return errors.New(message)
	}
	return nil
}

func removeProgramFiles(installRoot string) error {
	const message = "cannot remove the Open Print Room program files"
	exe, exeErr := executablePath()
	if exeErr != nil || !pathInside(installRoot, exe) {
		return removeFolder(installRoot, message)
	}
	entries, err := os.ReadDir(installRoot)
	if err != nil && !os.IsNotExist(err) {
		return errors.New(message)
	}
	for _, entry := range entries {
		path := filepath.Join(installRoot, entry.Name())
		if samePath(path, exe) {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			return errors.New(message)
		}
	}
	if entries, err := os.ReadDir(installRoot); err == nil {
		if len(entries) != 1 || !samePath(filepath.Join(installRoot, entries[0].Name()), exe) {
			return errors.New(message)
		}
	} else if !os.IsNotExist(err) {
		return errors.New(message)
	}
	return nil
}
