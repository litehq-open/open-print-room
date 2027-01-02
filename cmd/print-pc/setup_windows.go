//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/litehq-open/open-print-room/cmd/setup/manifest"
)

var (
	logSetupWriter io.Writer     = os.Stderr
	setupDriver    driverVersion = winDriverVersion{}
	setupSpooler   spooler       = winSpooler{}
)

var runSetupBrowserCommand = func(program string, args ...string) error {
	cmd := exec.Command(program, args...)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func runSetup(ctx context.Context) error {
	return runSetupPage(ctx, setupRunOptions{
		system: windowsSetupSystem{},
	})
}

// windowsSetupSystem uses the 55a install, uninstall and app registration
// code and the existing winspool helpers.
type windowsSetupSystem struct{}

func (windowsSetupSystem) ExistingInstall(ctx context.Context, configPath string) (bool, error) {
	if _, err := os.Stat(configPath); err == nil {
		return true, nil
	} else if !os.IsNotExist(err) {
		return false, errors.New("cannot check the print-pc config")
	}
	installRoot, _, err := installRoots()
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(filepath.Join(installRoot, "print-pc.exe")); err == nil {
		return true, nil
	} else if !os.IsNotExist(err) {
		return false, errors.New("cannot check the installed program")
	}
	out, err := runWindowsCommand(ctx, "sc.exe", "query", serviceName)
	if err == nil {
		return true, nil
	}
	if !strings.Contains(string(out), "1060") {
		return false, errors.New("cannot check the print-pc service")
	}
	if _, err := runWindowsCommand(ctx, "reg.exe", "query", uninstallRegistryKey); err == nil {
		return true, nil
	} else if !registryKeyMissing(err) {
		return false, errors.New("cannot check Open Print Room in Installed apps")
	}
	return false, nil
}

func (windowsSetupSystem) ListPrinters(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.New("printers could not be listed")
	}
	return enumerateInstalledPrinters()
}

func (windowsSetupSystem) WriteConfig(configPath string, cfg Config) error {
	return writeConfigFile(configPath, cfg)
}

func (windowsSetupSystem) Install(ctx context.Context, configPath string) error {
	return installWithContext(ctx, configPath)
}

func (windowsSetupSystem) VerifyInstalledManifest(ctx context.Context) error {
	return verifyInstalledAdminManifest()
}

func (windowsSetupSystem) RegisterApp(ctx context.Context, version string) error {
	installRoot, _, err := installRoots()
	if err != nil {
		return err
	}
	return registerAppWith(ctx, runWindowsCommand, version, installRoot)
}

// PrintTestPage spools one small PDF straight to the chosen queue, using the
// same driver-version data type rule as normal jobs (v3 RAW, v4 XPS_PASS).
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

func (windowsSetupSystem) UninstallAll(ctx context.Context, confirmed bool) error {
	_, err := uninstallAllWith(ctx, confirmed)
	return err
}

func (windowsSetupSystem) Log(line string) {
	fmt.Fprintln(logSetupWriter, line)
}

// verifyInstalledAdminManifest refuses to register the Installed apps entry
// unless the installed print-pc.exe carries the requireAdministrator manifest.
func verifyInstalledAdminManifest() error {
	missing := errors.New("the installed program is missing its administrator rights manifest")
	installRoot, _, err := installRoots()
	if err != nil {
		return missing
	}
	path := filepath.Join(installRoot, "print-pc.exe")
	data, err := os.ReadFile(path)
	if err != nil {
		exe, exeErr := executablePath()
		if exeErr != nil {
			return missing
		}
		data, err = os.ReadFile(exe)
		if err != nil {
			return missing
		}
	}
	ok, err := manifest.HasAdministrator(data)
	if err != nil || !ok {
		return missing
	}
	return nil
}

// setupExplorerPath returns explorer.exe from the real Windows folder, not
// from the environment. Opening the handover shortcut through explorer.exe
// asks the signed-in user's desktop shell to start the browser, so the
// browser does not run with setup's administrator rights.
func setupExplorerPath() (string, error) {
	dir, err := realGetWindowsDirectory()
	if err != nil {
		return "", errors.New("cannot locate the Windows folder")
	}
	if dir == "" || !filepath.IsAbs(dir) {
		return "", errors.New("cannot locate the Windows folder")
	}
	explorer := filepath.Join(dir, "explorer.exe")
	if _, err := os.Stat(explorer); err != nil {
		return "", errors.New("cannot find explorer.exe in the Windows folder")
	}
	return explorer, nil
}

func openSetupBrowser(handoverPath string) error {
	explorer, err := setupExplorerPath()
	if err != nil {
		return err
	}
	if err := runSetupBrowserCommand(explorer, handoverPath); err != nil {
		return errors.New("explorer could not open the setup page")
	}
	return nil
}

func currentSetupUserSID() (string, error) {
	current, err := user.Current()
	if err != nil {
		return "", errors.New("cannot find the signed-in user")
	}
	if !validSetupSID(current.Uid) {
		return "", errors.New("cannot find the signed-in user")
	}
	return current.Uid, nil
}

func validSetupSID(sid string) bool {
	if !strings.HasPrefix(sid, "S-1-") || len(sid) > 200 {
		return false
	}
	rest := sid[len("S-1-"):]
	if rest == "" {
		return false
	}
	for _, part := range strings.Split(rest, "-") {
		if part == "" {
			return false
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

func setupHandoverDir() (string, error) {
	if base := os.Getenv("LOCALAPPDATA"); base != "" {
		if !filepath.IsAbs(base) {
			return "", errors.New("cannot find the per-user setup folder")
		}
		return filepath.Join(base, setupHandoverFolderName), nil
	}
	if profile := os.Getenv("USERPROFILE"); profile != "" {
		if !filepath.IsAbs(profile) {
			return "", errors.New("cannot find the per-user setup folder")
		}
		return filepath.Join(profile, "AppData", "Local", setupHandoverFolderName), nil
	}
	return "", errors.New("cannot find the per-user setup folder")
}

func secureSetupHandoverDir(dir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return applySetupHandoverACL(ctx, dir, true)
}

func secureSetupHandoverFile(path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return applySetupHandoverACL(ctx, path, false)
}

// applySetupHandoverACL leaves the handover folder and file readable only by
// the signed-in user, SYSTEM and Administrators. Errors name no path or data.
func applySetupHandoverACL(ctx context.Context, path string, directory bool) error {
	sid, err := currentSetupUserSID()
	if err != nil {
		return errors.New("cannot secure the setup handover file")
	}
	userPermissions := "(F)"
	adminPermissions := "(F)"
	if directory {
		userPermissions = "(OI)(CI)(F)"
		adminPermissions = "(OI)(CI)(F)"
	}
	if _, err := runWindowsCommand(ctx, "icacls.exe", path, "/reset", "/L"); err != nil {
		return errors.New("cannot secure the setup handover file")
	}
	args := []string{
		path,
		"/inheritance:r",
		"/grant:r",
		"*" + sid + ":" + userPermissions,
		"*S-1-5-18:" + adminPermissions,
		"*S-1-5-32-544:" + adminPermissions,
		"/L",
	}
	if _, err := runWindowsCommand(ctx, "icacls.exe", args...); err != nil {
		return errors.New("cannot secure the setup handover file")
	}
	return nil
}

type printerInfo4 struct {
	PrinterName *uint16
	ServerName  *uint16
	Attributes  uint32
}

const (
	printerEnumLocal       = 0x00000002
	printerEnumConnections = 0x00000004
)

var errorInsufficientBuffer syscall.Errno = 122

func enumPrintersFirstCallError(r1 uintptr, e1 error) error {
	if r1 != 0 {
		return nil
	}
	if errors.Is(e1, errorInsufficientBuffer) {
		return nil
	}
	return errors.New("printers could not be listed")
}

// enumerateInstalledPrinters lists the local and connected printer queues
// through winspool EnumPrintersW at level 4 (PRINTER_INFO_4W).
func enumerateInstalledPrinters() ([]string, error) {
	api, err := loadWinspool()
	if err != nil {
		return nil, err
	}
	flags := uint32(printerEnumLocal | printerEnumConnections)
	var needed uint32
	var returned uint32
	r1, _, e1 := api.enumPrintersW.Call(
		uintptr(flags),
		0,
		4,
		0,
		0,
		uintptr(unsafe.Pointer(&needed)),
		uintptr(unsafe.Pointer(&returned)),
	)
	if err := enumPrintersFirstCallError(r1, e1); err != nil {
		return nil, err
	}
	if needed == 0 {
		return nil, nil
	}
	buf := make([]byte, needed)
	r1, _, e1 = api.enumPrintersW.Call(
		uintptr(flags),
		0,
		4,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(needed),
		uintptr(unsafe.Pointer(&needed)),
		uintptr(unsafe.Pointer(&returned)),
	)
	if r1 == 0 {
		return nil, errors.New("printers could not be listed")
	}
	return parsePrinterInfo4(buf, returned), nil
}

// parsePrinterInfo4 reads the PRINTER_INFO_4W array and its strings, skips
// missing, empty and out-of-buffer names, and returns the names sorted.
func parsePrinterInfo4(buf []byte, count uint32) []string {
	entrySize := int(unsafe.Sizeof(printerInfo4{}))
	if entrySize == 0 || len(buf) < entrySize {
		return nil
	}
	limit := len(buf) / entrySize
	if int(count) > limit {
		count = uint32(limit)
	}
	base := uintptr(unsafe.Pointer(&buf[0]))
	end := base + uintptr(len(buf))
	var names []string
	for i := uint32(0); i < count; i++ {
		info := (*printerInfo4)(unsafe.Pointer(&buf[int(i)*entrySize]))
		if info.PrinterName == nil {
			continue
		}
		address := uintptr(unsafe.Pointer(info.PrinterName))
		if address < base || address >= end {
			continue
		}
		name := utf16StringInBuffer(buf, int(address-base))
		if name == "" {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func utf16StringInBuffer(buf []byte, offset int) string {
	if offset < 0 || offset >= len(buf) {
		return ""
	}
	var units []uint16
	for i := offset; i+1 < len(buf); i += 2 {
		unit := uint16(buf[i]) | uint16(buf[i+1])<<8
		if unit == 0 {
			break
		}
		units = append(units, unit)
	}
	if len(units) == 0 {
		return ""
	}
	return syscall.UTF16ToString(units)
}
