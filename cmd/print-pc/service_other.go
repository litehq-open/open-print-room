//go:build !windows

package main

import "context"

// runPlatform runs in the foreground on systems without a Windows service
// manager.
func runPlatform(ctx context.Context, configPath string) error {
	return runApp(ctx, configPath)
}
