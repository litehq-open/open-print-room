//go:build windows

package main

import (
	"errors"
	"sync"
	"syscall"
	"unsafe"
)

var (
	setupKernel32DLL = syscall.NewLazyDLL("kernel32.dll")
	procCreateMutexW = setupKernel32DLL.NewProc("CreateMutexW")
	procReleaseMutex = setupKernel32DLL.NewProc("ReleaseMutex")
	procSetLastError = setupKernel32DLL.NewProc("SetLastError")
)

const errorSetupAlreadyExists syscall.Errno = 183

// acquireSetupLock holds a named mutex in the local session for the life of
// the setup run, so a second setup window cannot open a second page.
func acquireSetupLock(name string) (func(), error) {
	mutexName, err := syscall.UTF16PtrFromString(`Local\` + sanitizeSetupLockName(name))
	if err != nil {
		return nil, errors.New("cannot create the setup lock")
	}
	procSetLastError.Call(0)
	handle, _, callErr := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(mutexName)))
	if handle == 0 {
		return nil, errors.New("cannot create the setup lock")
	}
	if errno, ok := callErr.(syscall.Errno); ok && errno != 0 {
		if errno == errorSetupAlreadyExists {
			_ = syscall.CloseHandle(syscall.Handle(handle))
			return nil, errSetupAlreadyOpen
		}
		_ = syscall.CloseHandle(syscall.Handle(handle))
		return nil, errors.New("cannot create the setup lock")
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			procReleaseMutex.Call(handle)
			_ = syscall.CloseHandle(syscall.Handle(handle))
		})
	}
	return release, nil
}
