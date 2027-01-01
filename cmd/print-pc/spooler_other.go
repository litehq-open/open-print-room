//go:build !windows

package main

import "errors"

// winSpooler is the non-Windows stub. The real implementation lives in
// spooler_windows.go.
type winSpooler struct{}

func (winSpooler) Spool(queue, docName, dataType string, data []byte) error {
	return errors.New("printing is only available on Windows")
}
