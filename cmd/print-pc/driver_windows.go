//go:build windows

package main

import (
	"encoding/binary"
	"errors"
	"runtime"
	"unsafe"
)

// winDriverVersion reads the driver version through winspool.drv rather than
// the registry, so the spooler itself is the source of truth.
type winDriverVersion struct{}

// DriverVersion calls GetPrinterDriverW at level 2 for queue and returns
// DRIVER_INFO_2W.cVersion (3 for a version 3 driver, 4 for version 4).
func (winDriverVersion) DriverVersion(queue string) (uint32, error) {
	h, err := openPrinter(queue)
	if err != nil {
		return 0, err
	}
	defer closePrinter(h)
	api, err := loadWinspool()
	if err != nil {
		return 0, err
	}

	var needed uint32
	r1, _, _ := api.getPrinterDriverW.Call(
		uintptr(h),
		0,
		2,
		0,
		0,
		uintptr(unsafe.Pointer(&needed)),
	)
	if needed < 4 {
		if r1 == 0 {
			return 0, errors.New("read printer driver: no driver information")
		}
		return 0, errors.New("read printer driver: driver information is empty")
	}

	buf := make([]byte, needed)
	r1, _, e1 := api.getPrinterDriverW.Call(
		uintptr(h),
		0,
		2,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(needed),
		uintptr(unsafe.Pointer(&needed)),
	)
	runtime.KeepAlive(buf)
	if r1 == 0 {
		return 0, winspoolError("read printer driver", e1)
	}
	if len(buf) < 4 {
		return 0, errors.New("read printer driver: driver information is too short")
	}
	return binary.LittleEndian.Uint32(buf[:4]), nil
}
