//go:build !windows

package main

import (
	"context"
	"errors"
)

var errWindowsOnly = errors.New("install and uninstall are only available on Windows")

func installPlatform(configPath string) error { return errWindowsOnly }
func uninstallPlatform() error { return errWindowsOnly }

// runPlatform runs in the foreground on systems without a Windows service
// manager.
func runPlatform(ctx context.Context, configPath string) error {
	return runApp(ctx, configPath)
}
