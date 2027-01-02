//go:build windows

package main

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

func resetWinspoolForTest(t *testing.T) {
	t.Helper()
	winspoolMu.Lock()
	winspoolProcs = nil
	winspoolMu.Unlock()
	t.Cleanup(func() {
		winspoolMu.Lock()
		winspoolProcs = nil
		winspoolMu.Unlock()
	})
}

func TestWinspoolLoadsFromSystem32FullPath(t *testing.T) {
	resetWinspoolForTest(t)
	path, err := winspoolLibraryPath()
	if err != nil {
		t.Fatalf("winspoolLibraryPath() = %v", err)
	}
	if !filepath.IsAbs(path) || !strings.EqualFold(filepath.Base(filepath.Dir(path)), "System32") {
		t.Fatalf("winspool path %q is not inside System32", path)
	}
	api, err := loadWinspool()
	if err != nil {
		t.Fatalf("loadWinspool() = %v", err)
	}
	if strings.EqualFold(api.dll.Name, "winspool.drv") {
		t.Fatal("winspool.drv is loaded by bare name, which searches beside the exe")
	}
	if loaded := loadedModulePath(api.dll.Handle()); !strings.EqualFold(filepath.Clean(loaded), filepath.Clean(path)) {
		t.Fatalf("winspool loaded from %q, want %q", loaded, path)
	}
}

func TestWinspoolFailsClosedWhenSystemDirectoryFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    uint32
		err  error
	}{
		{"api error", 0, syscall.Errno(5)},
		{"zero length", 0, nil},
		{"buffer too small", 260, nil},
		{"larger than buffer", 400, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetWinspoolForTest(t)
			oldCall := callGetSystemDirectoryW
			t.Cleanup(func() { callGetSystemDirectoryW = oldCall })
			callGetSystemDirectoryW = func(*uint16, uint32) (uint32, error) {
				return tc.n, tc.err
			}
			path, err := winspoolLibraryPath()
			if err == nil || path != "" {
				t.Fatalf("winspoolLibraryPath() = %q, %v, want a plain error", path, err)
			}
			if !strings.Contains(err.Error(), "Windows system folder") {
				t.Fatalf("winspoolLibraryPath() error = %v, want a system folder error", err)
			}
			if _, err := loadWinspool(); err == nil {
				t.Fatal("loadWinspool() = nil, want an error")
			}
			if winspoolProcs != nil {
				t.Fatal("winspool was loaded although GetSystemDirectoryW failed")
			}
		})
	}
}

func TestWinspoolIgnoresHostileSystemRoot(t *testing.T) {
	resetWinspoolForTest(t)
	realDir, err := realGetSystemDirectory()
	if err != nil {
		t.Skipf("real GetSystemDirectoryW failed: %v", err)
	}
	hostile := t.TempDir()
	t.Setenv("SystemRoot", hostile)
	path, err := winspoolLibraryPath()
	if err != nil {
		t.Fatalf("winspoolLibraryPath() = %v", err)
	}
	want := filepath.Join(realDir, "winspool.drv")
	if !strings.EqualFold(filepath.Clean(path), filepath.Clean(want)) {
		t.Fatalf("winspool path = %q, want %q, not the hostile SystemRoot %q", path, want, hostile)
	}
	if strings.HasPrefix(strings.ToLower(filepath.Clean(path)), strings.ToLower(filepath.Clean(hostile))) {
		t.Fatalf("winspool path %q came from the hostile SystemRoot %q", path, hostile)
	}
	api, err := loadWinspool()
	if err != nil {
		t.Fatalf("loadWinspool() = %v", err)
	}
	if loaded := loadedModulePath(api.dll.Handle()); !strings.EqualFold(filepath.Clean(loaded), filepath.Clean(want)) {
		t.Fatalf("winspool loaded from %q, want %q, not the hostile SystemRoot %q", loaded, want, hostile)
	}
}

func loadedModulePath(module uintptr) string {
	proc := syscall.NewLazyDLL("kernel32.dll").NewProc("GetModuleFileNameW")
	buf := make([]uint16, 1024)
	n, _, _ := proc.Call(module, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 || int(n) >= len(buf) {
		return ""
	}
	return syscall.UTF16ToString(buf[:int(n)])
}
