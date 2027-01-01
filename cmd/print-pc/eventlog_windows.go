//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// wevtutilPath returns the full path of the built-in wevtutil so a different
// program earlier on PATH is never run.
func wevtutilPath() string {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = os.Getenv("windir")
	}
	if root == "" {
		root = `C:\Windows`
	}
	return filepath.Join(root, "System32", "wevtutil.exe")
}

// winEventLog switches on the print service operational log and reads event
// 307 through the built-in wevtutil.
type winEventLog struct{}

// Enable switches Microsoft-Windows-PrintService/Operational on when it is
// off. It reports whether it actually switched the log on, so the caller can
// record that once. If the current state cannot be read it still tries to
// switch it on; switching an already enabled log on is harmless.
func (winEventLog) Enable(ctx context.Context) (bool, error) {
	checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	out, err := exec.CommandContext(checkCtx, wevtutilPath(), "gl", printServiceLog).CombinedOutput()
	cancel()
	if err == nil && strings.Contains(strings.ToLower(string(out)), "enabled: true") {
		return false, nil
	}

	setCtx, cancelSet := context.WithTimeout(ctx, 15*time.Second)
	defer cancelSet()
	if _, err := exec.CommandContext(setCtx, wevtutilPath(), "sl", printServiceLog, "/e:true").CombinedOutput(); err != nil {
		return false, fmt.Errorf("switch on print service log: %w", err)
	}
	return true, nil
}

// PagesForJob returns the page count of the newest event 307 for docName, or
// nil when the log or event is not readable. It checks a bounded number of
// times because the spooler can write the event a moment after EndDocPrinter.
func (winEventLog) PagesForJob(ctx context.Context, docName string) (*int, error) {
	for attempt := 0; attempt < 5; attempt++ {
		pages, found, err := queryEvent307(ctx, docName)
		if err != nil {
			return nil, err
		}
		if found {
			return &pages, nil
		}
		if attempt == 4 {
			break
		}
		timer := time.NewTimer(200 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, nil
}

func queryEvent307(ctx context.Context, docName string) (int, bool, error) {
	qctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(qctx, wevtutilPath(), "qe", printServiceLog,
		"/q:*[System[(EventID=307)]]", "/f:xml", "/c:20", "/rd:true")
	out, err := cmd.Output()
	if err != nil {
		return 0, false, errors.New("read print service events failed")
	}
	pages, ok := parseEvent307XML(out, docName)
	if !ok {
		return 0, false, nil
	}
	return pages, true, nil
}
