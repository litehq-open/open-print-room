//go:build windows

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

const (
	uninstallRegistryKey     = `HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\OpenPrintRoom`
	appDisplayName           = "Open Print Room"
	appPublisherName         = "Open Print Room"
	mbYesNo                  = 0x00000004
	mbIconError              = 0x00000010
	mbIconQuestion           = 0x00000020
	mbDefaultButton2         = 0x00000100
	idYes                    = 6
	moveFileDelayUntilReboot = 0x00000004
)

var (
	uninstallUser32DLL       = syscall.NewLazyDLL("user32.dll")
	procUninstallMessageBoxW = uninstallUser32DLL.NewProc("MessageBoxW")
	uninstallKernel32DLL     = syscall.NewLazyDLL("kernel32.dll")
	procMoveFileExW          = uninstallKernel32DLL.NewProc("MoveFileExW")

	// Variables so tests can drive the rename and the reboot delete.
	renameRunningExe = os.Rename
	moveFileEx       = moveFileExWindows

	confirmUninstallFunc   = confirmUninstallDialog
	showUninstallErrorFunc = showUninstallErrorDialog

	// uninstallTimeout is the limit for the uninstall steps after the
	// confirmation. Tests shorten it.
	uninstallTimeout = 120 * time.Second

	newUninstallContext = func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), uninstallTimeout)
	}

	uninstallStepsFunc = uninstallAllSteps
)

// newOldExeName returns old-<16 lowercase hex characters>.exe from crypto/rand.
func newOldExeName() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", errors.New("cannot generate a name for the running Open Print Room program file")
	}
	return "old-" + hex.EncodeToString(raw[:]) + ".exe", nil
}

// renameRunningExecutable renames the running executable in place inside the
// program folder. Windows allows a running executable to be renamed.
func renameRunningExecutable(exe string) (string, error) {
	name, err := newOldExeName()
	if err != nil {
		return "", err
	}
	oldExe := filepath.Join(filepath.Dir(exe), name)
	if err := renameRunningExe(exe, oldExe); err != nil {
		return "", errors.New("cannot rename the running Open Print Room program file")
	}
	return oldExe, nil
}

// moveFileExWindows asks Windows to delete existing at the next restart. With
// MOVEFILE_DELAY_UNTIL_REBOOT the new name must be empty.
func moveFileExWindows(existing, newName string, flags uint32) error {
	existingPtr, err := syscall.UTF16PtrFromString(existing)
	if err != nil {
		return errors.New("cannot schedule the Open Print Room program file for removal at restart")
	}
	var newPtr *uint16
	if newName != "" {
		newPtr, err = syscall.UTF16PtrFromString(newName)
		if err != nil {
			return errors.New("cannot schedule the Open Print Room program file for removal at restart")
		}
	}
	r1, _, _ := procMoveFileExW.Call(
		uintptr(unsafe.Pointer(existingPtr)),
		uintptr(unsafe.Pointer(newPtr)),
		uintptr(flags),
	)
	runtime.KeepAlive(existingPtr)
	runtime.KeepAlive(newPtr)
	if r1 == 0 {
		return errors.New("cannot schedule the Open Print Room program file for removal at restart")
	}
	return nil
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

// uninstallAllPlatform asks for confirmation and reports whether it removed
// anything. The clock starts after the person answers Yes, so a slow answer
// never expires the steps.
func uninstallAllPlatform() (bool, error) {
	if !confirmUninstallFunc() {
		return false, nil
	}
	ctx, cancel := newUninstallContext()
	defer cancel()
	return uninstallAllStepsWith(ctx)
}

// uninstallAllWith removes the service and its event log change, the data
// folder and every program file except the running executable, renames the
// running executable and plans its deletion at the next restart, then removes
// the Installed apps entry last. Every error is shown in a window as well as
// returned.
func uninstallAllWith(ctx context.Context, confirmed bool) (bool, error) {
	if !confirmed && !confirmUninstallFunc() {
		return false, nil
	}
	return uninstallAllStepsWith(ctx)
}

func uninstallAllStepsWith(ctx context.Context) (bool, error) {
	if err := uninstallStepsFunc(ctx); err != nil {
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
	exe, err := removeProgramFiles(installRoot)
	if err != nil {
		return err
	}
	if exe != "" {
		oldExe, err := renameRunningExecutable(exe)
		if err != nil {
			return err
		}
		registeredExe := filepath.Join(installRoot, "print-pc.exe")
		planErr := errors.New("cannot schedule the Open Print Room program file for removal at restart")
		if err := moveFileEx(oldExe, "", moveFileDelayUntilReboot); err != nil {
			return restoreRunningExecutable(oldExe, registeredExe, planErr)
		}
		if err := removeAppRegistration(ctx, runWindowsCommand); err != nil {
			return restoreRunningExecutable(oldExe, registeredExe, err)
		}
		return nil
	}
	if err := removeAppRegistration(ctx, runWindowsCommand); err != nil {
		return err
	}
	return nil
}

// restoreRunningExecutable renames the running executable back to its
// registered path after a later uninstall step failed, so the Installed apps
// entry still works. Windows allows a running executable to be renamed again.
func restoreRunningExecutable(oldExe, registeredExe string, cause error) error {
	if err := renameRunningExe(oldExe, registeredExe); err != nil {
		return fmt.Errorf("%s; the Open Print Room program file could not be restored", cause)
	}
	return cause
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

// removeProgramFiles removes every entry in installRoot except the running
// executable and verifies that only the running executable remains. It returns
// the running executable path when it is inside installRoot, or "" when there
// is no installed executable to rename.
func removeProgramFiles(installRoot string) (string, error) {
	const message = "cannot remove the Open Print Room program files"
	exe, exeErr := executablePath()
	if exeErr != nil || !pathInside(installRoot, exe) {
		if err := removeFolder(installRoot, message); err != nil {
			return "", err
		}
		return "", nil
	}
	entries, err := os.ReadDir(installRoot)
	if err != nil && !os.IsNotExist(err) {
		return "", errors.New(message)
	}
	for _, entry := range entries {
		path := filepath.Join(installRoot, entry.Name())
		if samePath(path, exe) {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			return "", errors.New(message)
		}
	}
	if entries, err := os.ReadDir(installRoot); err == nil {
		if len(entries) != 1 || !samePath(filepath.Join(installRoot, entries[0].Name()), exe) {
			return "", errors.New(message)
		}
	} else if !os.IsNotExist(err) {
		return "", errors.New(message)
	}
	return exe, nil
}
