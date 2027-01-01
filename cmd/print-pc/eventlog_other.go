//go:build !windows

package main

import (
	"context"
	"errors"
)

// winEventLog is the non-Windows stub. The real implementation lives in
// eventlog_windows.go.
type winEventLog struct{}

func (winEventLog) Enable(ctx context.Context) (bool, error) {
	return false, errors.New("the print service event log is only available on Windows")
}

func (winEventLog) PagesForJob(ctx context.Context, docName string) (*int, error) {
	return nil, errors.New("the print service event log is only available on Windows")
}
