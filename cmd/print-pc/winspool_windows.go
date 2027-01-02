//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"
)

var (
	winspoolKernel32DLL     = syscall.NewLazyDLL("kernel32.dll")
	procGetSystemDirectoryW = winspoolKernel32DLL.NewProc("GetSystemDirectoryW")

	winspoolDLL = syscall.NewLazyDLL(winspoolLibraryPath())

	procWinspoolOpenPrinterW      = winspoolDLL.NewProc("OpenPrinterW")
	procWinspoolClosePrinter      = winspoolDLL.NewProc("ClosePrinter")
	procWinspoolGetPrinterDriverW = winspoolDLL.NewProc("GetPrinterDriverW")
	procWinspoolStartDocPrinterW  = winspoolDLL.NewProc("StartDocPrinterW")
	procWinspoolStartPagePrinter  = winspoolDLL.NewProc("StartPagePrinter")
	procWinspoolWritePrinter      = winspoolDLL.NewProc("WritePrinter")
	procWinspoolEndPagePrinter    = winspoolDLL.NewProc("EndPagePrinter")
	procWinspoolEndDocPrinter     = winspoolDLL.NewProc("EndDocPrinter")
)

// system32Path returns System32 from the system itself, not the environment.
func system32Path() string {
	buf := make([]uint16, 260)
	n, _, _ := procGetSystemDirectoryW.Call(
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
	)
	if n > 0 && int(n) < len(buf) {
		return syscall.UTF16ToString(buf[:int(n)])
	}
	root := os.Getenv("SystemRoot")
	if root == "" || !filepath.IsAbs(root) {
		root = `C:\Windows`
	}
	return filepath.Join(root, "System32")
}

// winspoolLibraryPath returns winspool.drv in System32, never beside the exe.
func winspoolLibraryPath() string {
	return filepath.Join(system32Path(), "winspool.drv")
}

func openPrinter(queue string) (syscall.Handle, error) {
	name, err := syscall.UTF16PtrFromString(queue)
	if err != nil {
		return 0, fmt.Errorf("printer name is not valid: %w", err)
	}
	var h syscall.Handle
	r1, _, e1 := procWinspoolOpenPrinterW.Call(
		uintptr(unsafe.Pointer(name)),
		uintptr(unsafe.Pointer(&h)),
		0,
	)
	runtime.KeepAlive(name)
	if r1 == 0 {
		return 0, winspoolError("open printer", e1)
	}
	if h == 0 {
		return 0, errors.New("open printer returned no handle")
	}
	return h, nil
}

func closePrinter(h syscall.Handle) {
	if h != 0 {
		procWinspoolClosePrinter.Call(uintptr(h))
	}
}

func winspoolError(action string, e1 error) error {
	if errno, ok := e1.(syscall.Errno); ok && errno != 0 {
		return fmt.Errorf("%s: %w", action, errno)
	}
	return fmt.Errorf("%s failed", action)
}
