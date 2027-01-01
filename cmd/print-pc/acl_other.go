//go:build !windows

package main

// CheckTokenFileACL is a no-op outside Windows. The Windows ACL check lives in
// acl_windows.go.
func CheckTokenFileACL(path string) error {
	return nil
}
