//go:build windows

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

var (
	sidSystem             = []byte{1, 1, 0, 0, 0, 0, 0, 5, 18, 0, 0, 0}
	sidAdmins             = []byte{1, 2, 0, 0, 0, 0, 0, 5, 32, 0, 0, 0, 0x20, 0x02, 0, 0}
	sidEveryone           = []byte{1, 1, 0, 0, 0, 0, 0, 5, 0, 0, 0, 0}
	sidUsers              = []byte{1, 2, 0, 0, 0, 0, 0, 5, 32, 0, 0, 0, 0x21, 0x02, 0, 0}
	sidAuthenticatedUsers = []byte{1, 1, 0, 0, 0, 0, 0, 5, 11, 0, 0, 0}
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

func currentPrincipal(t *testing.T) string {
	t.Helper()
	current, err := user.Current()
	if err != nil {
		t.Fatalf("user.Current() error = %v", err)
	}
	if current.Uid != "" {
		return "*" + current.Uid
	}
	return current.Username
}

func newConfigFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "print-pc.json")
	if err := os.WriteFile(path, []byte(`{"token":"test"}`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// lockToAllowedAccounts removes inherited ACEs and the runner's own explicit
// ACE, then grants full control to SYSTEM and Administrators only. The owner
// is left unchanged.
func lockToAllowedAccounts(t *testing.T, path string) {
	t.Helper()
	runICACLS(t, path, "/inheritance:r", "/remove:g", currentPrincipal(t), "/grant:r", "*S-1-5-18:(F)", "*S-1-5-32-544:(F)")
}

func setOwner(t *testing.T, path, sid string) {
	t.Helper()
	runICACLS(t, path, "/setowner", sid)
}

// fixCommand returns the icacls command printed after "fix it with: ".
func fixCommand(t *testing.T, err error) string {
	t.Helper()
	const marker = "fix it with: "
	msg := err.Error()
	i := strings.Index(msg, marker)
	if i < 0 {
		t.Fatalf("error = %q, want it to name the icacls command", msg)
	}
	cmd := strings.TrimSpace(msg[i+len(marker):])
	if cmd == "" {
		t.Fatalf("error = %q, want a non-empty icacls command", msg)
	}
	return cmd
}

func buildACE(aceType byte, mask uint32, sids ...[]byte) []byte {
	raw := make([]byte, 8, 8+len(sids)*16)
	raw[0] = aceType
	raw[4] = byte(mask)
	raw[5] = byte(mask >> 8)
	raw[6] = byte(mask >> 16)
	raw[7] = byte(mask >> 24)
	for _, sid := range sids {
		raw = append(raw, sid...)
	}
	size := len(raw)
	raw[2] = byte(size)
	raw[3] = byte(size >> 8)
	return raw
}

func buildObjectACE(aceType byte, mask, flags uint32, sid []byte) []byte {
	raw := make([]byte, 12, 12+32+len(sid))
	raw[0] = aceType
	raw[4] = byte(mask)
	raw[5] = byte(mask >> 8)
	raw[6] = byte(mask >> 16)
	raw[7] = byte(mask >> 24)
	raw[8] = byte(flags)
	raw[9] = byte(flags >> 8)
	raw[10] = byte(flags >> 16)
	raw[11] = byte(flags >> 24)
	if flags&aceObjectTypePresent != 0 {
		raw = append(raw, make([]byte, 16)...)
	}
	if flags&aceInheritedObjectTypePresent != 0 {
		raw = append(raw, make([]byte, 16)...)
	}
	raw = append(raw, sid...)
	size := len(raw)
	raw[2] = byte(size)
	raw[3] = byte(size >> 8)
	return raw
}

func TestIsAllowedReadSID(t *testing.T) {
	if !isAllowedReadSID(sidSystem) {
		t.Error("SYSTEM SID was not allowed")
	}
	if !isAllowedReadSID(sidAdmins) {
		t.Error("Administrators SID was not allowed")
	}
	if isAllowedReadSID(sidEveryone) {
		t.Error("Everyone SID was allowed")
	}
	if isAllowedReadSID(sidUsers) {
		t.Error("Users SID was allowed")
	}
	if isAllowedReadSID(sidAuthenticatedUsers) {
		t.Error("Authenticated Users SID was allowed")
	}
	if isAllowedReadSID([]byte{1}) {
		t.Error("short SID was allowed")
	}
}

func TestAceDisallowedRead(t *testing.T) {
	const read = fileReadData
	const writeOnly = 0x00000002
	cases := []struct {
		name       string
		raw        []byte
		disallowed bool
		ok         bool
	}{
		{"allow SYSTEM", buildACE(accessAllowedAceType, read, sidSystem), false, true},
		{"allow Everyone", buildACE(accessAllowedAceType, read, sidEveryone), true, true},
		{"allow Users", buildACE(accessAllowedAceType, read, sidUsers), true, true},
		{"write access for Everyone", buildACE(accessAllowedAceType, writeOnly, sidEveryone), true, true},
		{"directory delete child for Everyone", buildACE(accessAllowedAceType, fileDeleteChild, sidEveryone), true, true},
		{"synchronize for Everyone", buildACE(accessAllowedAceType, synchronize, sidEveryone), true, true},
		{"deny Everyone", buildACE(accessDeniedAceType, read, sidEveryone), false, true},
		{"callback allow Everyone", buildACE(accessAllowedCallbackAceType, read, sidEveryone), true, true},
		{"callback allow SYSTEM", buildACE(accessAllowedCallbackAceType, read, sidSystem), false, true},
		{"object allow Everyone", buildObjectACE(accessAllowedObjectAceType, read, 0, sidEveryone), true, true},
		{"object allow SYSTEM with GUIDs", buildObjectACE(accessAllowedObjectAceType, read, aceObjectTypePresent|aceInheritedObjectTypePresent, sidSystem), false, true},
		{"callback object allow Everyone with GUIDs", buildObjectACE(accessAllowedCallbackObjectAceType, read, aceObjectTypePresent|aceInheritedObjectTypePresent, sidEveryone), true, true},
		{"callback object allow SYSTEM", buildObjectACE(accessAllowedCallbackObjectAceType, read, aceInheritedObjectTypePresent, sidSystem), false, true},
		{"unknown ACE type", buildACE(99, read, sidSystem), true, false},
		{"truncated object ACE", buildObjectACE(accessAllowedObjectAceType, read, 0, nil)[:10], true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			disallowed, ok := aceDisallowedRead(tc.raw)
			if disallowed != tc.disallowed || ok != tc.ok {
				t.Errorf("aceDisallowedRead() = (%v, %v), want (%v, %v)", disallowed, ok, tc.disallowed, tc.ok)
			}
		})
	}
}

func TestApplyACLRemovesExplicitNonAdminGrants(t *testing.T) {
	path := filepath.Join(t.TempDir(), "protected")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	runICACLS(t, path, "/grant", "*S-1-5-32-545:(W)")
	if err := applyACL(context.Background(), path, true); err != nil {
		t.Fatal(err)
	}
	if err := CheckTokenFileACL(path); err != nil {
		t.Fatalf("protected directory ACL check after applyACL: %v\n%s", err, icaclsListing(path))
	}
	listing := icaclsListing(path)
	if strings.Contains(listing, "S-1-5-32-545") || strings.Contains(strings.ToLower(listing), "users:") {
		t.Fatalf("non-admin grant remains after applyACL:\n%s", listing)
	}
}

func TestCheckTokenFileACL(t *testing.T) {
	for _, tc := range []struct {
		name string
		sid  string
	}{
		{"Everyone", "*S-1-1-0"},
		{"Users", "*S-1-5-32-545"},
		{"Authenticated Users", "*S-1-5-11"},
	} {
		t.Run(tc.name+" can read", func(t *testing.T) {
			path := newConfigFile(t)
			lockToAllowedAccounts(t, path)
			setOwner(t, path, "*S-1-5-18")
			runICACLS(t, path, "/grant", tc.sid+":(R)")

			err := CheckTokenFileACL(path)
			if err == nil {
				t.Fatalf("CheckTokenFileACL(%s can read) = nil, want refusal\n%s", tc.name, icaclsListing(path))
			}
			if !strings.Contains(err.Error(), "icacls") {
				t.Errorf("refusal error = %q, want it to name the icacls command", err)
			}
		})
	}

	t.Run("printed fix repairs explicit ACEs", func(t *testing.T) {
		path := newConfigFile(t)
		lockToAllowedAccounts(t, path)
		setOwner(t, path, "*S-1-5-18")
		runICACLS(t, path, "/grant", "*S-1-1-0:(R)")
		runICACLS(t, path, "/grant", "*S-1-5-32-545:(R)")

		err := CheckTokenFileACL(path)
		if err == nil {
			t.Fatalf("CheckTokenFileACL(Everyone and Users can read) = nil, want refusal\n%s", icaclsListing(path))
		}
		fix := fixCommand(t, err)
		cmd := exec.Command("cmd")
		cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd /C ` + fix}
		out, runErr := cmd.CombinedOutput()
		if runErr != nil {
			t.Fatalf("printed fix %q failed: %v: %s\n%s", fix, runErr, out, icaclsListing(path))
		}
		if err := CheckTokenFileACL(path); err != nil {
			t.Errorf("CheckTokenFileACL(after printed fix) = %v, want nil\n%s", err, icaclsListing(path))
		}
	})

	t.Run("non-admin owner refused", func(t *testing.T) {
		path := newConfigFile(t)
		lockToAllowedAccounts(t, path)
		current, err := user.Current()
		if err != nil {
			t.Fatalf("user.Current() error = %v", err)
		}
		// An elevated account creates files owned by BUILTIN\Administrators, so
		// set the owner to the current user (or Users if running as SYSTEM or
		// Administrators) to get a non-admin owner.
		owner := currentPrincipal(t)
		if current.Uid == "" || current.Uid == "S-1-5-18" || current.Uid == "S-1-5-32-544" {
			owner = "*S-1-5-32-545"
		}
		setOwner(t, path, owner)

		err = CheckTokenFileACL(path)
		if err == nil {
			t.Fatalf("CheckTokenFileACL(non-admin owner) = nil, want refusal\n%s", icaclsListing(path))
		}
		msg := err.Error()
		if !strings.Contains(msg, "/setowner") || !strings.Contains(msg, "*S-1-5-18") || !strings.Contains(msg, "*S-1-5-32-544") {
			t.Errorf("owner refusal = %q, want icacls /setowner naming the SYSTEM and Administrators SIDs", msg)
		}

		setOwner(t, path, "*S-1-5-18")
		if err := CheckTokenFileACL(path); err != nil {
			t.Errorf("CheckTokenFileACL(owner SYSTEM) = %v, want nil\n%s", err, icaclsListing(path))
		}
	})

	t.Run("missing file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing.json")
		if err := CheckTokenFileACL(path); err == nil {
			t.Error("CheckTokenFileACL(missing file) = nil, want error")
		}
	})
}
