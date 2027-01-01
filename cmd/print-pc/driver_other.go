//go:build !windows

package main

import "errors"

// winDriverVersion is the non-Windows stub. The real implementation lives in
// driver_windows.go.
type winDriverVersion struct{}

func (winDriverVersion) DriverVersion(queue string) (uint32, error) {
	return 0, errors.New("the printer driver version can only be read on Windows")
}
