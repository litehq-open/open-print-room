//go:build !windows

package main

import (
	"errors"
	"os"
)

// CheckTokenFileACL is a no-op outside Windows. The Windows ACL check lives in
// acl_windows.go.
func CheckTokenFileACL(path string) error {
	return nil
}

// checkConfigFolderRootPlatform is a no-op outside Windows. Tests inject the
// hook to simulate a config folder outside the install roots on every platform.
func checkConfigFolderRootPlatform(dir string) error {
	return nil
}

// lockConfigFolderPlatform creates the config folder if it is missing. Outside
// Windows there are no Windows ACLs to apply.
func lockConfigFolderPlatform(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return errors.New("config folder could not be created")
	}
	return nil
}

// checkConfigFolderRulePlatform is a no-op outside Windows. Tests inject the
// hook to simulate a refused folder on every platform.
func checkConfigFolderRulePlatform(dir string) error {
	return nil
}

// checkConfigFileRulePlatform is a no-op outside Windows. Tests inject the
// hook to simulate an untrusted config file on every platform.
func checkConfigFileRulePlatform(path, dir string) error {
	return nil
}
