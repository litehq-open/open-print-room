//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

const (
	serviceName = "OpenPrintRoomPrintPC"

	serviceWin32OwnProcess = 0x00000010

	serviceStartPending = 2
	serviceStopPending  = 3
	serviceRunning      = 4
	serviceStopped      = 1

	serviceAcceptStop     = 0x00000001
	serviceAcceptShutdown = 0x00000004

	serviceControlStop        = 1
	serviceControlInterrogate = 4
	serviceControlShutdown    = 5

	errorFailedServiceControllerConnect = 1063
	errorServiceSpecificError           = 1066
)

var (
	advapi32DLL = syscall.NewLazyDLL("advapi32.dll")

	procStartServiceCtrlDispatcherW    = advapi32DLL.NewProc("StartServiceCtrlDispatcherW")
	procRegisterServiceCtrlHandlerExW  = advapi32DLL.NewProc("RegisterServiceCtrlHandlerExW")
	procSetServiceStatus               = advapi32DLL.NewProc("SetServiceStatus")

	serviceMainCallback        = syscall.NewCallback(serviceMain)
	serviceCtrlHandlerCallback = syscall.NewCallback(serviceCtrlHandler)
)

var (
	serviceConfigPath string

	serviceMu       sync.Mutex
	serviceHandle   uintptr
	serviceCancel   context.CancelFunc
	serviceStatusMu sync.Mutex
)

// serviceTableEntry matches SERVICE_TABLE_ENTRYW.
type serviceTableEntry struct {
	ServiceName *uint16
	ServiceProc  uintptr
}

// serviceStatus mirrors SERVICE_STATUS.
type serviceStatus struct {
	ServiceType             uint32
	CurrentState            uint32
	ControlsAccepted        uint32
	Win32ExitCode           uint32
	ServiceSpecificExitCode uint32
	CheckPoint              uint32
	WaitHint                uint32
}

// runPlatform starts as a Windows service. When started from a console the
// service dispatcher fails with error 1063, so the program runs in the
// foreground for development instead.
func runPlatform(ctx context.Context, configPath string) error {
	serviceConfigPath = configPath

	namePtr, err := syscall.UTF16PtrFromString(serviceName)
	if err != nil {
		return fmt.Errorf("service name: %w", err)
	}
	table := [2]serviceTableEntry{
		{ServiceName: namePtr, ServiceProc: serviceMainCallback},
		{},
	}
	r1, _, e1 := procStartServiceCtrlDispatcherW.Call(uintptr(unsafe.Pointer(&table[0])))
	runtime.KeepAlive(table)
	runtime.KeepAlive(namePtr)
	if r1 != 0 {
		return nil
	}
	if errno, ok := e1.(syscall.Errno); ok && errno == errorFailedServiceControllerConnect {
		return runApp(ctx, configPath)
	}
	if e1 != nil && e1 != syscall.Errno(0) {
		return fmt.Errorf("start service dispatcher: %w", e1)
	}
	return errors.New("start service dispatcher failed")
}

func serviceMain(argc, argv uintptr) uintptr {
	ctx, cancel := context.WithCancel(context.Background())

	namePtr, err := syscall.UTF16PtrFromString(serviceName)
	if err != nil {
		cancel()
		return 0
	}
	h, _, _ := procRegisterServiceCtrlHandlerExW.Call(
		uintptr(unsafe.Pointer(namePtr)),
		serviceCtrlHandlerCallback,
		0,
	)
	runtime.KeepAlive(namePtr)
	if h == 0 {
		cancel()
		return 0
	}

	serviceMu.Lock()
	serviceHandle = h
	serviceCancel = cancel
	serviceMu.Unlock()

	setServiceStatus(h, serviceStartPending, 0, 0)

	done := make(chan error, 1)
	go func() {
		done <- runApp(ctx, serviceConfigPath)
	}()

	setServiceStatus(h, serviceRunning, serviceAcceptStop|serviceAcceptShutdown, 0)

	err = <-done
	cancel()

	setServiceStatus(h, serviceStopPending, 0, 0)

	var exitCode uint32
	if err != nil && !errors.Is(err, context.Canceled) {
		exitCode = 1
	}
	setServiceStatus(h, serviceStopped, 0, exitCode)

	serviceMu.Lock()
	serviceHandle = 0
	serviceCancel = nil
	serviceMu.Unlock()
	return 0
}

func serviceCtrlHandler(control, eventType, eventData, context uintptr) uintptr {
	switch uint32(control) {
	case serviceControlStop, serviceControlShutdown:
		serviceMu.Lock()
		h := serviceHandle
		cancel := serviceCancel
		serviceMu.Unlock()
		if h != 0 {
			setServiceStatus(h, serviceStopPending, 0, 0)
		}
		if cancel != nil {
			cancel()
		}
	case serviceControlInterrogate:
		serviceMu.Lock()
		h := serviceHandle
		serviceMu.Unlock()
		if h != 0 {
			setServiceStatus(h, serviceRunning, serviceAcceptStop|serviceAcceptShutdown, 0)
		}
	}
	return 0
}

// refreshServiceAfterPairPlatform restarts the print-pc service after a
// pairing so a running service picks up the new config and token. When the
// service is not installed it says plainly what to do instead.
func refreshServiceAfterPairPlatform(ctx context.Context) (string, error) {
	return refreshServiceAfterPairWith(ctx, runWindowsCommand)
}

func refreshServiceAfterPairWith(ctx context.Context, runner commandRunner) (string, error) {
	out, err := runner(ctx, "sc.exe", "query", serviceName)
	if err != nil {
		if strings.Contains(strings.ToLower(string(out)), "1060") {
			return " The print-pc service is not installed yet. Run print-pc -install to start it with the new pairing.", nil
		}
		return pairRestartFallback, err
	}
	state, err := queryServiceState(ctx, runner)
	if err != nil {
		return pairRestartFallback, err
	}
	if state != "stopped" {
		if err := stopService(ctx, runner); err != nil {
			return pairRestartFallback, err
		}
	}
	if _, err := runner(ctx, "sc.exe", "start", serviceName); err != nil {
		return pairRestartFallback, err
	}
	config, err := queryServiceConfig(ctx, runner)
	if err != nil {
		return pairRestartFallback, err
	}
	if err := verifyServiceRunning(ctx, runner, config.binPath); err != nil {
		return pairRestartFallback, err
	}
	return " The print-pc service was restarted.", nil
}

func setServiceStatus(h uintptr, state, accepted, exitCode uint32) {
	st := serviceStatus{
		ServiceType:      serviceWin32OwnProcess,
		CurrentState:     state,
		ControlsAccepted: accepted,
		WaitHint:         3000,
	}
	if exitCode != 0 {
		st.Win32ExitCode = errorServiceSpecificError
		st.ServiceSpecificExitCode = exitCode
	}
	serviceStatusMu.Lock()
	procSetServiceStatus.Call(h, uintptr(unsafe.Pointer(&st)))
	runtime.KeepAlive(st)
	serviceStatusMu.Unlock()
}
