//go:build windows

package main

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

func TestWinspoolLoadsFromSystem32FullPath(t *testing.T) {
	path := winspoolLibraryPath()
	if !filepath.IsAbs(path) || !strings.EqualFold(filepath.Base(filepath.Dir(path)), "System32") {
		t.Fatalf("winspool path %q is not inside System32", path)
	}
	if strings.EqualFold(winspoolDLL.Name, "winspool.drv") {
		t.Fatal("winspool.drv is loaded by bare name, which searches beside the exe")
	}
	if err := winspoolDLL.Load(); err != nil {
		t.Fatalf("load winspool from %q: %v", path, err)
	}
	if loaded := loadedModulePath(winspoolDLL.Handle()); !strings.EqualFold(filepath.Clean(loaded), filepath.Clean(path)) {
		t.Fatalf("winspool loaded from %q, want %q", loaded, path)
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
