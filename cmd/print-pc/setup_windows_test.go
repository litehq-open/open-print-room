//go:build windows

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

type setupFakeDriver struct {
	version uint32
	err     error
}

func (d setupFakeDriver) DriverVersion(queue string) (uint32, error) {
	if d.err != nil {
		return 0, d.err
	}
	return d.version, nil
}

type setupFakeSpooler struct {
	calls    int
	queue    string
	docName  string
	dataType string
	data     []byte
	err      error
}

func (s *setupFakeSpooler) Spool(queue, docName, dataType string, data []byte) error {
	s.calls++
	s.queue = queue
	s.docName = docName
	s.dataType = dataType
	s.data = append([]byte(nil), data...)
	return s.err
}

type printerInfo4TestEntry struct {
	name   string
	server string
}

func utf16Units(t *testing.T, value string) []uint16 {
	t.Helper()
	units, err := syscall.UTF16FromString(value)
	if err != nil {
		t.Fatalf("UTF16FromString(%q) = %v", value, err)
	}
	return units
}

func buildPrinterInfo4Buffer(t *testing.T, entries []printerInfo4TestEntry) []byte {
	t.Helper()
	entrySize := int(unsafe.Sizeof(printerInfo4{}))
	names := make([][]uint16, len(entries))
	servers := make([][]uint16, len(entries))
	total := entrySize * len(entries)
	for i, entry := range entries {
		if entry.name != "" {
			names[i] = utf16Units(t, entry.name)
			total += 2 * len(names[i])
		}
		if entry.server != "" {
			servers[i] = utf16Units(t, entry.server)
			total += 2 * len(servers[i])
		}
	}
	buf := make([]byte, entrySize*len(entries), total)
	for i := range entries {
		info := (*printerInfo4)(unsafe.Pointer(&buf[i*entrySize]))
		info.Attributes = printerEnumLocal
		if names[i] != nil {
			offset := len(buf)
			for _, unit := range names[i] {
				buf = append(buf, byte(unit), byte(unit>>8))
			}
			info.PrinterName = (*uint16)(unsafe.Pointer(&buf[offset]))
		}
		if servers[i] != nil {
			offset := len(buf)
			for _, unit := range servers[i] {
				buf = append(buf, byte(unit), byte(unit>>8))
			}
			info.ServerName = (*uint16)(unsafe.Pointer(&buf[offset]))
		}
	}
	return buf
}

func TestParsePrinterInfo4ReturnsSortedNamesAndSkipsBadEntries(t *testing.T) {
	buf := buildPrinterInfo4Buffer(t, []printerInfo4TestEntry{
		{name: "", server: `\\harbour-print`},
		{name: "Harbour Front", server: `\\harbour-print`},
		{name: "Harbour Copy", server: `\\harbour-print`},
		{name: "", server: ""},
	})
	got := parsePrinterInfo4(buf, 4)
	want := []string{"Harbour Copy", "Harbour Front"}
	if len(got) != len(want) {
		t.Fatalf("parsePrinterInfo4() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("parsePrinterInfo4() = %v, want %v", got, want)
		}
	}

	clamped := parsePrinterInfo4(buf, 99)
	if len(clamped) != len(want) {
		t.Fatalf("parsePrinterInfo4(count beyond buffer) = %v, want %v", clamped, want)
	}

	small := buildPrinterInfo4Buffer(t, []printerInfo4TestEntry{
		{name: "Harbour Front"},
		{name: "Harbour Copy"},
	})
	outside, err := syscall.UTF16PtrFromString("Outside")
	if err != nil {
		t.Fatal(err)
	}
	first := (*printerInfo4)(unsafe.Pointer(&small[0]))
	first.PrinterName = outside
	got = parsePrinterInfo4(small, 2)
	runtime.KeepAlive(outside)
	if len(got) != 1 || got[0] != "Harbour Copy" {
		t.Fatalf("parsePrinterInfo4(out-of-buffer pointer) = %v, want [Harbour Copy]", got)
	}

	nilFirst := buildPrinterInfo4Buffer(t, []printerInfo4TestEntry{
		{name: "Harbour Front"},
		{name: "Harbour Copy"},
	})
	(*printerInfo4)(unsafe.Pointer(&nilFirst[0])).PrinterName = nil
	got = parsePrinterInfo4(nilFirst, 2)
	if len(got) != 1 || got[0] != "Harbour Copy" {
		t.Fatalf("parsePrinterInfo4(nil pointer) = %v, want [Harbour Copy]", got)
	}

	if got := parsePrinterInfo4(nil, 3); len(got) != 0 {
		t.Fatalf("parsePrinterInfo4(nil) = %v, want empty", got)
	}
	if got := parsePrinterInfo4([]byte{1, 2, 3}, 1); len(got) != 0 {
		t.Fatalf("parsePrinterInfo4(short buffer) = %v, want empty", got)
	}
}

func TestEnumPrintersFirstCallError(t *testing.T) {
	cases := []struct {
		name    string
		r1      uintptr
		e1      error
		wantErr bool
	}{
		{name: "buffer too small", r1: 0, e1: errorInsufficientBuffer, wantErr: false},
		{name: "wrapped buffer too small", r1: 0, e1: errors.Join(errors.New("outer"), errorInsufficientBuffer), wantErr: false},
		{name: "success", r1: 1, e1: nil, wantErr: false},
		{name: "api error", r1: 0, e1: syscall.Errno(5), wantErr: true},
		{name: "zero count without error", r1: 0, e1: nil, wantErr: true},
		{name: "zero count with zero errno", r1: 0, e1: syscall.Errno(0), wantErr: true},
	}
	for _, tc := range cases {
		err := enumPrintersFirstCallError(tc.r1, tc.e1)
		if tc.wantErr && err == nil {
			t.Errorf("%s: enumPrintersFirstCallError() = nil, want error", tc.name)
		}
		if !tc.wantErr && err != nil {
			t.Errorf("%s: enumPrintersFirstCallError() = %v, want nil", tc.name, err)
		}
	}
}

func TestEnumerateInstalledPrintersFailsClosedWhenSystemDirectoryFails(t *testing.T) {
	resetWinspoolForTest(t)
	oldCall := callGetSystemDirectoryW
	t.Cleanup(func() { callGetSystemDirectoryW = oldCall })
	callGetSystemDirectoryW = func(*uint16, uint32) (uint32, error) {
		return 0, syscall.Errno(5)
	}
	printers, err := enumerateInstalledPrinters()
	if err == nil {
		t.Fatal("enumerateInstalledPrinters() = nil, want error when System32 cannot be located")
	}
	if len(printers) != 0 {
		t.Fatalf("enumerateInstalledPrinters() returned %v with an error", printers)
	}
	if !strings.Contains(err.Error(), "system folder") {
		t.Fatalf("enumerateInstalledPrinters() error = %v, want a system folder error", err)
	}
	if winspoolProcs != nil {
		t.Fatal("winspool was loaded although GetSystemDirectoryW failed")
	}
}

func TestValidSetupSID(t *testing.T) {
	accepted := []string{
		"S-1-5-18",
		"S-1-5-32-544",
		"S-1-5-21-1234567890-1234567890-1234567890-1001",
	}
	for _, sid := range accepted {
		if !validSetupSID(sid) {
			t.Errorf("validSetupSID(%q) = false, want true", sid)
		}
	}
	refused := []string{
		"",
		"S-1-",
		"S-2-5-18",
		"S-1-5-21-x",
		"S-1--5-18",
		"S-1-5-18-",
		" S-1-5-18",
		"S-1-5-18 ",
		"S-1-5-18;calc",
		"*S-1-5-18",
		"S-1-5-18/../x",
		"S-1-" + strings.Repeat("1", 200),
	}
	for _, sid := range refused {
		if validSetupSID(sid) {
			t.Errorf("validSetupSID(%q) = true, want false", sid)
		}
	}
}

func assertSetupHandoverDACL(t *testing.T, path string) {
	t.Helper()
	sids := daclSIDs(t, path)
	if len(sids) != 3 {
		t.Fatalf("%q DACL has %d ACEs, want current user, SYSTEM and Administrators:\n%s", path, len(sids), icaclsListing(path))
	}
	sawSystem, sawAdmins, sawUser := false, false, false
	for _, sid := range sids {
		switch {
		case bytes.Equal(sid, sidSystem):
			sawSystem = true
		case bytes.Equal(sid, sidAdmins):
			sawAdmins = true
		case bytes.Equal(sid, sidEveryone), bytes.Equal(sid, sidUsers), bytes.Equal(sid, sidAuthenticatedUsers):
			t.Fatalf("%q DACL grants a broad group %v:\n%s", path, sid, icaclsListing(path))
		default:
			sawUser = true
		}
	}
	if !sawSystem || !sawAdmins || !sawUser {
		t.Fatalf("%q DACL = %v, want current user, SYSTEM and Administrators:\n%s", path, sids, icaclsListing(path))
	}
	listing := icaclsListing(path)
	if strings.Contains(listing, "Everyone") || strings.Contains(listing, "BUILTIN\\Users:") || strings.Contains(listing, "Authenticated Users") {
		t.Fatalf("%q ACL grants a broad group:\n%s", path, listing)
	}
	if !strings.Contains(listing, "SYSTEM") || !strings.Contains(listing, "Administrators") {
		t.Fatalf("%q ACL does not name SYSTEM and Administrators:\n%s", path, listing)
	}
}

func TestWriteSetupHandoverLocksFileToCurrentUserSystemAndAdministrators(t *testing.T) {
	base := t.TempDir()
	t.Setenv("LOCALAPPDATA", base)
	dir, err := setupHandoverDir()
	if err != nil {
		t.Fatalf("setupHandoverDir() = %v", err)
	}
	if dir != filepath.Join(base, "Open Print Room") {
		t.Fatalf("setupHandoverDir() = %q, want per-user LocalAppData folder", dir)
	}
	path, err := writeSetupHandover("http://127.0.0.1:45678/?s=handover-secret", dir)
	if err != nil {
		t.Fatalf("writeSetupHandover() = %v", err)
	}
	if path != filepath.Join(dir, "setup.url") {
		t.Fatalf("writeSetupHandover() path = %q", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "[InternetShortcut]\r\nURL=http://127.0.0.1:45678/?s=handover-secret\r\n" {
		t.Fatalf("handover content = %q", data)
	}
	assertSetupHandoverDACL(t, dir)
	assertSetupHandoverDACL(t, path)
	removeSetupHandover(path)
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("handover file was not removed: %v", statErr)
	}
	removeSetupHandover(path)
}

func TestVerifyInstalledAdminManifestRefusesMissingManifest(t *testing.T) {
	installRoot := filepath.Join(t.TempDir(), "Program Files", "Open Print Room")
	t.Setenv("ProgramData", t.TempDir())
	oldInstallDir := installDir
	oldExecutable := executablePath
	t.Cleanup(func() {
		installDir = oldInstallDir
		executablePath = oldExecutable
	})
	installDir = installRoot
	if err := os.MkdirAll(installRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(installRoot, "print-pc.exe")
	if err := os.WriteFile(installed, []byte("not a PE file"), 0o600); err != nil {
		t.Fatal(err)
	}
	fallback := filepath.Join(t.TempDir(), "print-pc.exe")
	if err := os.WriteFile(fallback, []byte("also not a PE file"), 0o600); err != nil {
		t.Fatal(err)
	}
	executablePath = func() (string, error) {
		return fallback, nil
	}
	err := verifyInstalledAdminManifest()
	if err == nil || !strings.Contains(err.Error(), "administrator rights manifest") {
		t.Fatalf("verifyInstalledAdminManifest() = %v, want the administrator rights manifest error", err)
	}
	if err := os.Remove(installed); err != nil {
		t.Fatal(err)
	}
	err = verifyInstalledAdminManifest()
	if err == nil || !strings.Contains(err.Error(), "administrator rights manifest") {
		t.Fatalf("verifyInstalledAdminManifest() fallback = %v, want the administrator rights manifest error", err)
	}
	if err := os.Remove(fallback); err != nil {
		t.Fatal(err)
	}
	if err := verifyInstalledAdminManifest(); err == nil {
		t.Fatal("verifyInstalledAdminManifest() = nil when no executable exists")
	}
}

func TestOpenSetupBrowserUsesExplorerWithHandoverFile(t *testing.T) {
	oldRunner := runSetupBrowserCommand
	t.Cleanup(func() { runSetupBrowserCommand = oldRunner })
	var gotProgram string
	var gotArgs []string
	runSetupBrowserCommand = func(program string, args ...string) error {
		gotProgram = program
		gotArgs = append([]string(nil), args...)
		return nil
	}
	handover := filepath.Join(t.TempDir(), "setup.url")
	const content = "[InternetShortcut]\r\nURL=http://127.0.0.1:45678/?s=browser-secret\r\n"
	if err := os.WriteFile(handover, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := openSetupBrowser(handover); err != nil {
		t.Fatalf("openSetupBrowser() = %v", err)
	}
	explorer, err := setupExplorerPath()
	if err != nil {
		t.Fatalf("setupExplorerPath() = %v", err)
	}
	if !strings.EqualFold(gotProgram, explorer) {
		t.Fatalf("browser program = %q, want %q", gotProgram, explorer)
	}
	if !strings.EqualFold(filepath.Base(gotProgram), "explorer.exe") {
		t.Fatalf("browser program = %q, want explorer.exe", gotProgram)
	}
	if len(gotArgs) != 1 || gotArgs[0] != handover {
		t.Fatalf("browser args = %v, want only the handover file %q", gotArgs, handover)
	}
	for _, arg := range append([]string{gotProgram}, gotArgs...) {
		if strings.Contains(arg, "?s=") || strings.Contains(arg, "browser-secret") || strings.Contains(arg, "http://") {
			t.Fatalf("browser command line %q contains the setup secret or URL", arg)
		}
	}
	runSetupBrowserCommand = func(string, ...string) error {
		return errors.New("explorer refused")
	}
	if err := openSetupBrowser(handover); err == nil {
		t.Fatal("openSetupBrowser() = nil although explorer failed")
	}
}

func TestSetupExplorerPathIsInWindowsFolder(t *testing.T) {
	realDir, err := realGetWindowsDirectory()
	if err != nil {
		t.Skipf("real GetWindowsDirectoryW failed: %v", err)
	}
	path, err := setupExplorerPath()
	if err != nil {
		t.Fatalf("setupExplorerPath() = %v", err)
	}
	want := filepath.Join(realDir, "explorer.exe")
	if !strings.EqualFold(filepath.Clean(path), filepath.Clean(want)) {
		t.Fatalf("setupExplorerPath() = %q, want %q", path, want)
	}
	if !filepath.IsAbs(path) {
		t.Fatalf("setupExplorerPath() = %q, want an absolute path", path)
	}
	oldCall := callGetWindowsDirectoryW
	t.Cleanup(func() { callGetWindowsDirectoryW = oldCall })
	callGetWindowsDirectoryW = func(*uint16, uint32) (uint32, error) {
		return 0, syscall.Errno(5)
	}
	if path, err := setupExplorerPath(); err == nil || path != "" {
		t.Fatalf("setupExplorerPath() with a failing Windows folder lookup = %q, %v, want a plain error", path, err)
	}
}

func TestSetupHandoverDirUsesPerUserLocalAppData(t *testing.T) {
	base := t.TempDir()
	profile := t.TempDir()
	t.Setenv("LOCALAPPDATA", base)
	t.Setenv("USERPROFILE", profile)
	dir, err := setupHandoverDir()
	if err != nil {
		t.Fatalf("setupHandoverDir() = %v", err)
	}
	if dir != filepath.Join(base, "Open Print Room") {
		t.Fatalf("setupHandoverDir() = %q, want %q", dir, filepath.Join(base, "Open Print Room"))
	}
	t.Setenv("LOCALAPPDATA", "")
	dir, err = setupHandoverDir()
	if err != nil {
		t.Fatalf("setupHandoverDir() with USERPROFILE fallback = %v", err)
	}
	want := filepath.Join(profile, "AppData", "Local", "Open Print Room")
	if dir != want {
		t.Fatalf("setupHandoverDir() fallback = %q, want %q", dir, want)
	}
	t.Setenv("LOCALAPPDATA", "relative-folder")
	if dir, err := setupHandoverDir(); err == nil || dir != "" {
		t.Fatalf("setupHandoverDir() with a relative LOCALAPPDATA = %q, %v, want a plain error", dir, err)
	}
	t.Setenv("LOCALAPPDATA", "")
	t.Setenv("USERPROFILE", "")
	if dir, err := setupHandoverDir(); err == nil || dir != "" {
		t.Fatalf("setupHandoverDir() with no profile = %q, %v, want a plain error", dir, err)
	}
}

func TestWindowsSetupSystemPrintTestPageUsesDriverDataType(t *testing.T) {
	oldDriver := setupDriver
	oldSpooler := setupSpooler
	t.Cleanup(func() {
		setupDriver = oldDriver
		setupSpooler = oldSpooler
	})
	cases := []struct {
		version uint32
		want    string
	}{
		{version: 3, want: dataTypeRAW},
		{version: 4, want: dataTypeXPSPass},
	}
	for _, tc := range cases {
		spooler := &setupFakeSpooler{}
		setupDriver = setupFakeDriver{version: tc.version}
		setupSpooler = spooler
		if err := (windowsSetupSystem{}).PrintTestPage("Harbour Front", "Front office"); err != nil {
			t.Fatalf("PrintTestPage() with driver version %d = %v", tc.version, err)
		}
		if spooler.calls != 1 {
			t.Fatalf("driver version %d spool calls = %d, want 1", tc.version, spooler.calls)
		}
		if spooler.queue != "Harbour Front" {
			t.Errorf("driver version %d queue = %q, want Harbour Front", tc.version, spooler.queue)
		}
		if spooler.docName != "Open Print Room test page" {
			t.Errorf("driver version %d doc name = %q", tc.version, spooler.docName)
		}
		if spooler.dataType != tc.want {
			t.Errorf("driver version %d data type = %q, want %q", tc.version, spooler.dataType, tc.want)
		}
		if !bytes.HasPrefix(spooler.data, []byte("%PDF-1.4\n")) {
			t.Errorf("driver version %d test page is not a PDF: %q", tc.version, spooler.data[:min(len(spooler.data), 16)])
		}
		if !bytes.Contains(spooler.data, []byte("Open Print Room test page")) {
			t.Errorf("driver version %d test page has no label", tc.version)
		}
	}

	setupDriver = setupFakeDriver{err: errors.New("driver unreadable")}
	spooler := &setupFakeSpooler{}
	setupSpooler = spooler
	if err := (windowsSetupSystem{}).PrintTestPage("Harbour Front", "Front office"); err == nil {
		t.Fatal("PrintTestPage() = nil when the driver version cannot be read")
	}
	if spooler.calls != 0 {
		t.Fatalf("spooler was called %d times after a driver version error", spooler.calls)
	}

	setupDriver = setupFakeDriver{version: 3}
	spooler = &setupFakeSpooler{err: errors.New("spooler refused")}
	setupSpooler = spooler
	if err := (windowsSetupSystem{}).PrintTestPage("Harbour Front", "Front office"); err == nil {
		t.Fatal("PrintTestPage() = nil when the spooler refused the job")
	}
}

func TestWindowsSetupSystemWriteConfigWritesFile(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "print-pc.json")
	cfg := Config{
		ServiceURL:     "https://prints.harbour-house.example",
		PrintPCID:      "harbour-front-pc",
		Token:          "harbour-token",
		Queue:          "Harbour Front",
		PrinterID:      "harbour-front",
		TempDir:        filepath.Join(dir, "tmp"),
		TimeoutMinutes: 30,
		PollSeconds:    25,
	}
	if err := (windowsSetupSystem{}).WriteConfig(configPath, cfg); err != nil {
		t.Fatalf("WriteConfig() = %v", err)
	}
	saved, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("LoadConfig() = %v", err)
	}
	if saved.Token != cfg.Token || saved.Queue != cfg.Queue || saved.ServiceURL != cfg.ServiceURL || saved.PrintPCID != cfg.PrintPCID || saved.PrinterID != cfg.PrinterID {
		t.Fatalf("saved config = %+v", saved)
	}
}

func TestWindowsSetupSystemRegisterAppUsesInstallRoot(t *testing.T) {
	programData := t.TempDir()
	t.Setenv("ProgramData", programData)
	installRoot := filepath.Join(t.TempDir(), "Program Files", "Open Print Room")
	oldInstallDir := installDir
	t.Cleanup(func() { installDir = oldInstallDir })
	installDir = installRoot
	oldRunner := runWindowsCommand
	t.Cleanup(func() { runWindowsCommand = oldRunner })
	var calls [][]string
	runWindowsCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string{name}, args...))
		return nil, nil
	}
	if err := (windowsSetupSystem{}).RegisterApp(context.Background(), programVersion); err != nil {
		t.Fatalf("RegisterApp() = %v", err)
	}
	if len(calls) != 8 {
		t.Fatalf("registry calls = %d, want 8", len(calls))
	}
	sawUninstall := false
	for _, call := range calls {
		if len(call) < 6 || call[0] != "reg.exe" || call[1] != "add" || call[2] != uninstallRegistryKey {
			t.Fatalf("unexpected registry call %v", call)
		}
		for i := 3; i+1 < len(call); i++ {
			if call[i] == "/d" && strings.Contains(call[i+1], "print-pc.exe") {
				if !strings.Contains(call[i+1], installRoot) {
					t.Fatalf("registry value %q is not inside the install root %q", call[i+1], installRoot)
				}
				if strings.Contains(call[i+1], "-uninstall-all") {
					sawUninstall = true
				}
			}
		}
	}
	if !sawUninstall {
		t.Fatal("Installed apps entry has no -uninstall-all command")
	}
}
