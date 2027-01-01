//go:build windows

package main

import (
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"unsafe"
)

var (
	winspoolDLL = syscall.NewLazyDLL("winspool.drv")

	procWinspoolOpenPrinterW      = winspoolDLL.NewProc("OpenPrinterW")
	procWinspoolClosePrinter      = winspoolDLL.NewProc("ClosePrinter")
	procWinspoolGetPrinterDriverW = winspoolDLL.NewProc("GetPrinterDriverW")
	procWinspoolStartDocPrinterW  = winspoolDLL.NewProc("StartDocPrinterW")
	procWinspoolStartPagePrinter  = winspoolDLL.NewProc("StartPagePrinter")
	procWinspoolWritePrinter      = winspoolDLL.NewProc("WritePrinter")
	procWinspoolEndPagePrinter    = winspoolDLL.NewProc("EndPagePrinter")
	procWinspoolEndDocPrinter     = winspoolDLL.NewProc("EndDocPrinter")
)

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
