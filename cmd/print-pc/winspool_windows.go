//go:build windows

package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

var (
	winspoolKernel32DLL     = syscall.NewLazyDLL("kernel32.dll")
	procGetSystemDirectoryW = winspoolKernel32DLL.NewProc("GetSystemDirectoryW")

	// callGetSystemDirectoryW is a variable so tests can inject the API result.
	callGetSystemDirectoryW = func(buffer *uint16, size uint32) (uint32, error) {
		n, _, e1 := procGetSystemDirectoryW.Call(
			uintptr(unsafe.Pointer(buffer)),
			uintptr(size),
		)
		if errno, ok := e1.(syscall.Errno); ok && errno != 0 {
			return uint32(n), errno
		}
		return uint32(n), nil
	}
)

var (
	procGetWindowsDirectoryW = winspoolKernel32DLL.NewProc("GetWindowsDirectoryW")

	// callGetWindowsDirectoryW is a variable so tests can inject the API result.
	callGetWindowsDirectoryW = func(buffer *uint16, size uint32) (uint32, error) {
		n, _, e1 := procGetWindowsDirectoryW.Call(
			uintptr(unsafe.Pointer(buffer)),
			uintptr(size),
		)
		if errno, ok := e1.(syscall.Errno); ok && errno != 0 {
			return uint32(n), errno
		}
		return uint32(n), nil
	}

	winspoolMu    sync.Mutex
	winspoolProcs *winspoolAPI
)

type winspoolAPI struct {
	dll               *syscall.LazyDLL
	openPrinterW      *syscall.LazyProc
	closePrinter      *syscall.LazyProc
	getPrinterDriverW *syscall.LazyProc
	enumPrintersW     *syscall.LazyProc
	startDocPrinterW  *syscall.LazyProc
	startPagePrinter  *syscall.LazyProc
	writePrinter      *syscall.LazyProc
	endPagePrinter    *syscall.LazyProc
	endDocPrinter     *syscall.LazyProc
}

// realGetSystemDirectory asks Windows for the system folder. It never reads
// the environment, so a caller-controlled SystemRoot cannot choose the path.
func realGetSystemDirectory() (string, error) {
	buf := make([]uint16, 260)
	n, e1 := callGetSystemDirectoryW(&buf[0], uint32(len(buf)))
	if n == 0 {
		if errno, ok := e1.(syscall.Errno); ok && errno != 0 {
			return "", fmt.Errorf("cannot locate the Windows system folder: %w", errno)
		}
		return "", errors.New("cannot locate the Windows system folder")
	}
	if int(n) >= len(buf) {
		return "", errors.New("the Windows system folder path is too long")
	}
	return syscall.UTF16ToString(buf[:int(n)]), nil
}

// realGetWindowsDirectory asks Windows for the Windows folder. It never reads
// the environment, so a caller-controlled SystemRoot cannot choose the path.
func realGetWindowsDirectory() (string, error) {
	buf := make([]uint16, 260)
	n, e1 := callGetWindowsDirectoryW(&buf[0], uint32(len(buf)))
	if n == 0 {
		if errno, ok := e1.(syscall.Errno); ok && errno != 0 {
			return "", fmt.Errorf("cannot locate the Windows folder: %w", errno)
		}
		return "", errors.New("cannot locate the Windows folder")
	}
	if int(n) >= len(buf) {
		return "", errors.New("the Windows folder path is too long")
	}
	return syscall.UTF16ToString(buf[:int(n)]), nil
}

// system32Path returns System32 from the system itself, not the environment.
// It fails closed: there is no environment-derived fallback.
func system32Path() (string, error) {
	dir, err := realGetSystemDirectory()
	if err != nil {
		return "", err
	}
	if dir == "" || !filepath.IsAbs(dir) {
		return "", errors.New("the Windows system folder is not an absolute path")
	}
	return dir, nil
}

// winspoolLibraryPath returns winspool.drv in System32, never beside the exe.
func winspoolLibraryPath() (string, error) {
	dir, err := system32Path()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "winspool.drv"), nil
}

// loadWinspool loads winspool.drv from the system folder and returns its
// procedures. A failure is returned and nothing is loaded.
func loadWinspool() (*winspoolAPI, error) {
	winspoolMu.Lock()
	defer winspoolMu.Unlock()
	if winspoolProcs != nil {
		return winspoolProcs, nil
	}
	path, err := winspoolLibraryPath()
	if err != nil {
		return nil, err
	}
	dll := syscall.NewLazyDLL(path)
	if err := dll.Load(); err != nil {
		return nil, fmt.Errorf("cannot load winspool from %s: %w", path, err)
	}
	winspoolProcs = &winspoolAPI{
		dll:               dll,
		openPrinterW:      dll.NewProc("OpenPrinterW"),
		closePrinter:      dll.NewProc("ClosePrinter"),
		getPrinterDriverW: dll.NewProc("GetPrinterDriverW"),
		enumPrintersW:     dll.NewProc("EnumPrintersW"),
		startDocPrinterW:  dll.NewProc("StartDocPrinterW"),
		startPagePrinter:  dll.NewProc("StartPagePrinter"),
		writePrinter:      dll.NewProc("WritePrinter"),
		endPagePrinter:    dll.NewProc("EndPagePrinter"),
		endDocPrinter:     dll.NewProc("EndDocPrinter"),
	}
	return winspoolProcs, nil
}

func openPrinter(queue string) (syscall.Handle, error) {
	name, err := syscall.UTF16PtrFromString(queue)
	if err != nil {
		return 0, fmt.Errorf("printer name is not valid: %w", err)
	}
	api, err := loadWinspool()
	if err != nil {
		return 0, err
	}
	var h syscall.Handle
	r1, _, e1 := api.openPrinterW.Call(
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
	if h == 0 {
		return
	}
	api, err := loadWinspool()
	if err != nil {
		return
	}
	api.closePrinter.Call(uintptr(h))
}

func winspoolError(action string, e1 error) error {
	if errno, ok := e1.(syscall.Errno); ok && errno != 0 {
		return fmt.Errorf("%s: %w", action, errno)
	}
	return fmt.Errorf("%s failed", action)
}
