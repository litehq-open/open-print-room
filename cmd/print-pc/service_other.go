//go:build !windows

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

var errWindowsOnly = errors.New("install and uninstall are only available on Windows")

// refreshServiceAfterPairPlatform tells the person to restart the program
// because there is no Windows service to restart.
func refreshServiceAfterPairPlatform(ctx context.Context) (string, error) {
	return " Restart the print-pc program to use the new pairing.", nil
}

func installPlatform(configPath string) error { return errWindowsOnly }
func uninstallPlatform() error { return errWindowsOnly }

func secureProtectedDirectory(path string) error {
	return os.MkdirAll(filepath.Clean(path), 0o700)
}

// runPlatform runs in the foreground on systems without a Windows service
// manager.
func runPlatform(ctx context.Context, configPath string) error {
	return runApp(ctx, configPath)
}
