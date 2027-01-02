//go:build !windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
)

// acquireSetupLock uses an exclusive-create lock file outside Windows so a
// second setup run refuses to start. The Windows build uses a named mutex.
func acquireSetupLock(name string) (func(), error) {
	path := filepath.Join(os.TempDir(), "open-print-room-"+sanitizeSetupLockName(name)+".lock")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, errSetupAlreadyOpen
		}
		return nil, errors.New("cannot create the setup lock file")
	}
	_ = file.Close()
	var once sync.Once
	release := func() {
		once.Do(func() {
			_ = os.Remove(path)
		})
	}
	return release, nil
}
