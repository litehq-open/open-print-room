//go:build !windows

package main

import "context"

func runSetup(ctx context.Context) error {
	return errWindowsOnly
}

func uninstallAllPlatform() error {
	return errWindowsOnly
}
