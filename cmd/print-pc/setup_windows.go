//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	uninstallRegistryKey   = `HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\OpenPrintRoom`
	setupDisplayName       = "Open Print Room"
	setupPublisherName     = "Open Print Room"
	printerEnumLocal       = 0x00000002
	printerEnumConnections = 0x00000004
	mbYesNo                = 0x00000004
	mbIconQuestion         = 0x00000020
	mbDefaultButton2       = 0x00000100
	idYes                  = 6
	selfDeleteAttempts     = 30
)

const errorInsufficientBuffer syscall.Errno = 122

var (
	setupUser32DLL           = syscall.NewLazyDLL("user32.dll")
	procSetupMessageBoxW     = setupUser32DLL.NewProc("MessageBoxW")
	procWinspoolEnumPrinters = winspoolDLL.NewProc("EnumPrintersW")

	logSetupWriter io.Writer = os.Stderr

	startSelfDelete = func(exe, dir string) error {
		script := selfDeleteScript(exe, dir)
		cmd := exec.Command("cmd.exe")
		cmd.SysProcAttr = &syscall.SysProcAttr{
			CmdLine: `cmd.exe /s /c "` + script + `"`,
		}
		return cmd.Start()
	}

	confirmUninstallFunc = confirmUninstallDialog

	setupDriver  driverVersion = winDriverVersion{}
	setupSpooler spooler       = winSpooler{}
)

// selfDeleteScript builds a bounded command that deletes the installed
// program after this process exits and removes the program folder. It retries
// because the service or the process itself can still hold the file briefly.
func selfDeleteScript(exe, dir string) string {
	return fmt.Sprintf(
		`for /l %%i in (1,1,%d) do @(del /f /q "%s" >nul 2>&1 & if exist "%s" ping -n 2 127.0.0.1 >nul) & rmdir /q "%s"`,
		selfDeleteAttempts,
		exe,
		exe,
		dir,
	)
}

// windowsSetupSystem connects the setup flow to the real Windows service,
// spooler, filesystem and registry.
type windowsSetupSystem struct{}

func (windowsSetupSystem) ExistingInstall(ctx context.Context, configPath string) (bool, error) {
	if _, err := os.Stat(configPath); err == nil {
		return true, nil
	} else if !os.IsNotExist(err) {
		return false, err
	}
	installRoot, _, err := installRoots()
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(filepath.Join(installRoot, "print-pc.exe")); err == nil {
		return true, nil
	} else if !os.IsNotExist(err) {
		return false, err
	}
	out, err := runWindowsCommand(ctx, "sc.exe", "query", serviceName)
	if err == nil {
		return true, nil
	}
	if !strings.Contains(strings.ToLower(string(out)), "1060") {
		return false, errors.New("cannot check the print-pc service")
	}
	if _, err := runWindowsCommand(ctx, "reg.exe", "query", uninstallRegistryKey); err == nil {
		return true, nil
	}
	return false, nil
}

func (windowsSetupSystem) ListPrinters(ctx context.Context) ([]string, error) {
	return enumerateInstalledPrinters()
}

func (windowsSetupSystem) Pair(ctx context.Context, service, code, queue, name string, color bool) (pairExchangeResponse, error) {
	return exchangePair(ctx, service, code, queue, name, color, "")
}

func (windowsSetupSystem) PrepareConfigFolder(configPath string) error {
	if err := secureFolder(filepath.Dir(configPath)); err != nil {
		return errors.New("cannot secure the data folder")
	}
	return checkConfigFolder(configPath)
}

func (windowsSetupSystem) WriteConfig(configPath string, cfg Config) error {
	if err := secureFolder(filepath.Dir(configPath)); err != nil {
		return errors.New("cannot secure the data folder")
	}
	return writeConfigFile(configPath, cfg)
}

func (windowsSetupSystem) Install(ctx context.Context, configPath string) error {
	installCtx, cancel := context.WithTimeout(ctx, installTimeout)
	defer cancel()
	return installWithContext(installCtx, configPath)
}

func (windowsSetupSystem) PrintTestPage(queue, name string) error {
	version, err := setupDriver.DriverVersion(queue)
	if err != nil {
		return errors.New("the printer driver could not be read")
	}
	dataType, err := dataTypeForDriverVersion(version)
	if err != nil {
		return errors.New("the printer driver is not supported")
	}
	if err := setupSpooler.Spool(queue, "Open Print Room test page", dataType, testPagePDF()); err != nil {
		return errors.New("the test page could not be sent to the printer")
	}
	return nil
}

func (windowsSetupSystem) RegisterApp(ctx context.Context, version string) error {
	installRoot, _, err := installRoots()
	if err != nil {
		return err
	}
	return registerAppWith(ctx, runWindowsCommand, version, installRoot)
}

func (windowsSetupSystem) UninstallAll(ctx context.Context, confirmed bool) error {
	return uninstallAllWith(ctx, confirmed)
}

func (windowsSetupSystem) Log(line string) {
	_, _ = fmt.Fprintln(logSetupWriter, line)
}

func (windowsSetupSystem) OpenBrowser(url string) error {
	return exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", url).Start()
}

type printerInfo4 struct {
	PrinterName *uint16
	ServerName  *uint16
	Attributes  uint32
}

// enumPrintersFirstCallError reports whether the first EnumPrintersW call
// failed. Only ERROR_INSUFFICIENT_BUFFER means the caller should retry with
// the reported buffer size; any other failure is a real error.
func enumPrintersFirstCallError(r1 uintptr, e1 error) error {
	if r1 == 0 && e1 != errorInsufficientBuffer {
		return winspoolError("list printers", e1)
	}
	return nil
}

// enumerateInstalledPrinters lists local and connected print queues with
// EnumPrintersW level 4, the same spooler API the rest of print-pc uses.
func enumerateInstalledPrinters() ([]string, error) {
	flags := uint32(printerEnumLocal | printerEnumConnections)
	var needed uint32
	var count uint32
	r1, _, e1 := procWinspoolEnumPrinters.Call(
		uintptr(flags),
		0,
		4,
		0,
		0,
		uintptr(unsafe.Pointer(&needed)),
		uintptr(unsafe.Pointer(&count)),
	)
	if err := enumPrintersFirstCallError(r1, e1); err != nil {
		return nil, err
	}
	if needed == 0 {
		return []string{}, nil
	}
	buf := make([]byte, needed)
	r1, _, e1 = procWinspoolEnumPrinters.Call(
		uintptr(flags),
		0,
		4,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(needed),
		uintptr(unsafe.Pointer(&needed)),
		uintptr(unsafe.Pointer(&count)),
	)
	if r1 == 0 {
		return nil, winspoolError("list printers", e1)
	}
	names := parsePrinterInfo4(buf, count)
	return names, nil
}

func parsePrinterInfo4(buf []byte, count uint32) []string {
	names := make([]string, 0, count)
	entrySize := int(unsafe.Sizeof(printerInfo4{}))
	for i := 0; i < int(count); i++ {
		offset := i * entrySize
		if offset+entrySize > len(buf) {
			break
		}
		info := (*printerInfo4)(unsafe.Pointer(&buf[offset]))
		if info.PrinterName == nil {
			continue
		}
		name := utf16PtrToString(info.PrinterName)
		if name != "" {
			names = append(names, name)
		}
	}
	runtime.KeepAlive(buf)
	sort.Strings(names)
	return names
}

func utf16PtrToString(p *uint16) string {
	if p == nil {
		return ""
	}
	var units []uint16
	for offset := 0; ; offset++ {
		value := *(*uint16)(unsafe.Add(unsafe.Pointer(p), offset*2))
		if value == 0 {
			break
		}
		units = append(units, value)
	}
	return syscall.UTF16ToString(units)
}

type registryValue struct {
	name string
	kind string
	data string
}

func registerAppWith(ctx context.Context, runner commandRunner, version, directory string) error {
	exe := filepath.Join(directory, "print-pc.exe")
	values := []registryValue{
		{name: "DisplayName", kind: "REG_SZ", data: setupDisplayName},
		{name: "DisplayVersion", kind: "REG_SZ", data: version},
		{name: "Publisher", kind: "REG_SZ", data: setupPublisherName},
		{name: "InstallLocation", kind: "REG_SZ", data: directory},
		{name: "DisplayIcon", kind: "REG_SZ", data: exe},
		{name: "UninstallString", kind: "REG_SZ", data: `"` + exe + `" -uninstall-all`},
		{name: "NoModify", kind: "REG_DWORD", data: "1"},
		{name: "NoRepair", kind: "REG_DWORD", data: "1"},
	}
	for _, value := range values {
		if _, err := runner(ctx, "reg.exe", "add", uninstallRegistryKey, "/v", value.name, "/t", value.kind, "/d", value.data, "/f"); err != nil {
			return errors.New("cannot add Open Print Room to Installed apps")
		}
	}
	return nil
}

// exitCodeError is implemented by failed command errors, including
// *exec.ExitError, so a missing registry key can be told apart from a real
// failure.
type exitCodeError interface {
	ExitCode() int
}

// registryKeyMissing reports whether a reg.exe query failed only because the
// key is absent. reg.exe exits 1 when the key is not found; any other failure,
// such as access denied (exit 5), is a real error.
func registryKeyMissing(err error) bool {
	var exitErr exitCodeError
	if !errors.As(err, &exitErr) {
		return false
	}
	return exitErr.ExitCode() == 1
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

func confirmUninstallDialog() bool {
	text, err := syscall.UTF16PtrFromString("Remove Open Print Room?\n\nThis removes the print-pc service, the program and all settings and logs in the data folder.")
	if err != nil {
		return false
	}
	title, err := syscall.UTF16PtrFromString("Open Print Room")
	if err != nil {
		return false
	}
	result, _, _ := procSetupMessageBoxW.Call(
		0,
		uintptr(unsafe.Pointer(text)),
		uintptr(unsafe.Pointer(title)),
		uintptr(mbYesNo|mbIconQuestion|mbDefaultButton2),
	)
	runtime.KeepAlive(text)
	runtime.KeepAlive(title)
	return result == idYes
}

// uninstallAllPlatform runs from Installed apps or from the setup page. It
// confirms first, then removes the service, the Installed apps entry, the
// data folder and every program file the installer put in place.
func uninstallAllPlatform() error {
	ctx, cancel := context.WithTimeout(context.Background(), installTimeout)
	defer cancel()
	return uninstallAllWith(ctx, false)
}

func uninstallAllWith(ctx context.Context, confirmed bool) error {
	if !confirmed && !confirmUninstallFunc() {
		return nil
	}
	if err := uninstallServiceWithContext(ctx); err != nil {
		return err
	}
	if err := removeAppRegistration(ctx, runWindowsCommand); err != nil {
		return err
	}
	installRoot, dataRoot, err := installRoots()
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dataRoot); err != nil {
		return errors.New("cannot remove the Open Print Room data folder")
	}
	exe, exeErr := executablePath()
	currentInInstall := exeErr == nil && pathInside(installRoot, exe)
	entries, readErr := os.ReadDir(installRoot)
	if readErr == nil {
		for _, entry := range entries {
			path := filepath.Join(installRoot, entry.Name())
			if currentInInstall && samePath(path, exe) {
				continue
			}
			if err := os.RemoveAll(path); err != nil {
				return errors.New("cannot remove the Open Print Room program files")
			}
		}
	} else if !os.IsNotExist(readErr) {
		return errors.New("cannot remove the Open Print Room program files")
	}
	if currentInInstall {
		if err := onlyRunningProgramRemains(installRoot, exe); err != nil {
			return err
		}
		if err := startSelfDelete(exe, installRoot); err != nil {
			return errors.New("cannot finish removing the Open Print Room program files")
		}
	} else {
		if err := os.RemoveAll(installRoot); err != nil && !os.IsNotExist(err) {
			return errors.New("cannot remove the Open Print Room program files")
		}
		if _, err := os.Stat(installRoot); err == nil {
			return errors.New("cannot remove the Open Print Room program files")
		} else if !os.IsNotExist(err) {
			return errors.New("cannot remove the Open Print Room program files")
		}
	}
	return nil
}

func onlyRunningProgramRemains(installRoot, exe string) error {
	entries, err := os.ReadDir(installRoot)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return errors.New("cannot remove the Open Print Room program files")
	}
	for _, entry := range entries {
		path := filepath.Join(installRoot, entry.Name())
		if !samePath(path, exe) {
			return errors.New("cannot remove the Open Print Room program files")
		}
	}
	return nil
}

// runSetup opens a small local page on 127.0.0.1 in the default browser and
// serves the setup steps until the person closes it.
func runSetup(ctx context.Context) error {
	system := windowsSetupSystem{}
	flow, err := newSetupFlow(system, defaultConfigPath())
	if err != nil {
		return errors.New("cannot open the setup page")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return errors.New("cannot open the setup page")
	}
	flow.origin = "http://" + listener.Addr().String()
	server := &http.Server{
		Handler:           flow.handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	closed := make(chan struct{})
	flow.onClose = func() {
		close(closed)
	}
	go func() {
		_ = server.Serve(listener)
	}()
	url := "http://" + listener.Addr().String() + "/"
	if err := system.OpenBrowser(url); err != nil {
		_ = server.Close()
		return errors.New("cannot open the browser")
	}
	select {
	case <-closed:
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdownCtx)
	return nil
}
