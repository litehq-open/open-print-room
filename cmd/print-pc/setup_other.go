//go:build !windows

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

// runSetup is only implemented on Windows. The other platforms compile the
// setup page code so its tests run there, but setup itself refuses to start.
func runSetup(ctx context.Context) error {
	return errSetupWindowsOnly
}

func setupHandoverDir() (string, error) {
	if base := os.Getenv("LOCALAPPDATA"); base != "" && filepath.IsAbs(base) {
		return filepath.Join(base, setupHandoverFolderName), nil
	}
	return filepath.Join(os.TempDir(), "OpenPrintRoomSetup"), nil
}

func secureSetupHandoverDir(dir string) error {
	if err := os.Chmod(dir, 0o700); err != nil {
		return errors.New("cannot secure the setup handover folder")
	}
	return nil
}

func secureSetupHandoverFile(path string) error {
	if err := os.Chmod(path, 0o600); err != nil {
		return errors.New("cannot secure the setup handover file")
	}
	return nil
}

func openSetupBrowser(handoverPath string) error {
	return errSetupWindowsOnly
}
