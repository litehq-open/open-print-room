//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

func runICACLS(t *testing.T, args ...string) {
	t.Helper()
	out, err := exec.Command("icacls", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("icacls %v: %v: %s", args, err, out)
	}
}

func icaclsListing(path string) string {
	out, err := exec.Command("icacls", path).CombinedOutput()
	if err != nil {
		return fmt.Sprintf("icacls %s: %v: %s", path, err, out)
	}
	return string(out)
}

func TestIsAllowedReadSID(t *testing.T) {
	system := []byte{1, 1, 0, 0, 0, 0, 0, 5, 18, 0, 0, 0}
	admins := []byte{1, 2, 0, 0, 0, 0, 0, 5, 32, 0, 0, 0, 0x20, 0x02, 0, 0}
	everyone := []byte{1, 1, 0, 0, 0, 0, 0, 5, 0, 0, 0, 0}
	users := []byte{1, 2, 0, 0, 0, 0, 0, 5, 32, 0, 0, 0, 0x21, 0x02, 0, 0}
	if !isAllowedReadSID(system) {
		t.Error("SYSTEM SID was not allowed")
	}
	if !isAllowedReadSID(admins) {
		t.Error("Administrators SID was not allowed")
	}
	if isAllowedReadSID(everyone) {
		t.Error("Everyone SID was allowed")
	}
	if isAllowedReadSID(users) {
		t.Error("Users SID was allowed")
	}
	if isAllowedReadSID([]byte{1}) {
		t.Error("short SID was allowed")
	}
}

func TestCheckTokenFileACL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "print-pc.json")
	if err := os.WriteFile(path, []byte(`{"token":"test"}`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	// Readable by Everyone is refused.
	runICACLS(t, path, "/inheritance:r", "/grant:r", "*S-1-1-0:(R)")
	err := CheckTokenFileACL(path)
	if err == nil {
		t.Fatal("CheckTokenFileACL(Everyone can read) = nil, want refusal")
	}
	if !strings.Contains(err.Error(), "icacls") {
		t.Errorf("refusal error = %q, want it to name the icacls command", err)
	}

	// Only SYSTEM and Administrators is accepted.
	current, err := user.Current()
	if err != nil {
		t.Fatalf("user.Current() error = %v", err)
	}
	principal := "*" + current.Uid
	if current.Uid == "" {
		principal = current.Username
	}
	runICACLS(t, path, "/inheritance:r", "/remove:g", principal, "/remove:g", "*S-1-1-0", "/grant:r", "*S-1-5-18:(R)", "*S-1-5-32-544:(R)")
	if err := CheckTokenFileACL(path); err != nil {
		t.Errorf("CheckTokenFileACL(SYSTEM and Administrators only) = %v, want nil\n%s", err, icaclsListing(path))
	}

	// A missing file cannot be checked.
	if err := CheckTokenFileACL(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("CheckTokenFileACL(missing file) = nil, want error")
	}
}
