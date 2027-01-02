//go:build windows

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServiceBinaryPathUsesAbsoluteConfigPath(t *testing.T) {
	config, err := filepath.Abs(filepath.Join("relative", "print-pc.json"))
	if err != nil {
		t.Fatal(err)
	}
	command := serviceBinaryPath(filepath.Join(installDir, "print-pc.exe"), config)
	if !strings.Contains(command, `-config "`+config+`"`) {
		t.Fatalf("service command = %q, want absolute config path %q", command, config)
	}
	if !filepath.IsAbs(config) {
		t.Fatalf("test config path %q is not absolute", config)
	}
}

func TestSecureProtectedDirectoryCreatesBeforeACL(t *testing.T) {
	oldRunner := runWindowsCommand
	t.Cleanup(func() { runWindowsCommand = oldRunner })
	var secured string
	runWindowsCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "icacls.exe" && len(args) > 0 {
			secured = args[0]
			return nil, nil
		}
		return nil, errors.New("unexpected command")
	}
	path := filepath.Join(t.TempDir(), "missing", "temp")
	if err := secureProtectedDirectory(path); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		t.Fatalf("protected directory was not created: info=%v err=%v", info, err)
	}
	if secured != path {
		t.Fatalf("ACL applied to %q, want %q", secured, path)
	}
}

func TestRollbackInstallRemovesStateServiceAndLogChange(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "install-state")
	if err := os.WriteFile(statePath, []byte("enabled-by-install\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls []string
	runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return nil, nil
	}
	rollbackInstall(context.Background(), runner, true, true, false, false, statePath)
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("state file remains after rollback: %v", err)
	}
	joined := strings.Join(calls, "\n")
	for _, want := range []string{"sc.exe stop " + serviceName, "sc.exe delete " + serviceName, "/e:false"} {
		if !strings.Contains(joined, want) {
			t.Errorf("rollback calls %q do not contain %q", joined, want)
		}
	}
}
