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
	var commands []string
	runWindowsCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
		commands = append(commands, name+" "+strings.Join(args, " "))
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
	if len(commands) < 3 || !strings.Contains(commands[0], "/setowner") || !strings.Contains(commands[1], "/reset") || !strings.Contains(commands[2], "/inheritance:r") || !strings.Contains(commands[2], "*S-1-5-18:(OI)(CI)(F)") || !strings.Contains(commands[2], "*S-1-5-32-544:(OI)(CI)(F)") {
		t.Fatalf("new directory ACL was not reset then locked: %v", commands)
	}
}

func TestSecureProtectedDirectoryRefusesExistingPermissiveACL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing")
	if err := os.Mkdir(path, 0o700); err != nil { t.Fatal(err) }
	runICACLS(t, path, "/grant", "*S-1-5-32-545:(W)")
	err := secureProtectedDirectory(path)
	if err == nil || !strings.Contains(err.Error(), "icacls") {
		t.Fatalf("secureProtectedDirectory(existing permissive) = %v, want repair refusal", err)
	}
	if _, statErr := os.Stat(filepath.Join(path, "should-not-exist")); !os.IsNotExist(statErr) {
		t.Fatalf("startup wrote into refused directory: %v", statErr)
	}
	if listing := icaclsListing(path); !strings.Contains(listing, "BUILTIN\\Users:") {
		t.Fatalf("refusal silently changed the existing DACL:\n%s", listing)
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
	rollbackInstall(context.Background(), runner, true, nil, true, false, false, statePath)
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

func TestRollbackInstallRestoresExistingServiceConfiguration(t *testing.T) {
	var calls []string
	runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return nil, nil
	}
	prior := &serviceConfig{binPath: `"C:\old path\print-pc.exe" -config "C:\old\print-pc.json"`, start: "demand"}
	rollbackInstall(context.Background(), runner, false, prior, true, false, true, filepath.Join(t.TempDir(), "state"))
	joined := strings.Join(calls, "\n")
	want := "sc.exe config " + serviceName + " binPath= " + prior.binPath + " start= demand"
	if !strings.Contains(joined, want) {
		t.Fatalf("rollback calls %q do not restore prior service configuration %q", joined, want)
	}
	if strings.Contains(joined, "sc.exe delete") || strings.Contains(joined, "sc.exe stop") {
		t.Fatalf("rollback removed or stopped existing service: %q", joined)
	}
}

func TestQueryServiceConfig(t *testing.T) {
	runner := func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return []byte("SERVICE_NAME: OpenPrintRoomPrintPC\r\n        TYPE               : 10  WIN32_OWN_PROCESS\r\n        START_TYPE         : 3   DEMAND_START\r\n        BINARY_PATH_NAME   : C:\\old\\print-pc.exe -config C:\\old\\print-pc.json\r\n"), nil
	}
	got, err := queryServiceConfig(context.Background(), runner)
	if err != nil {
		t.Fatal(err)
	}
	if got.start != "demand" || got.binPath != `C:\old\print-pc.exe -config C:\old\print-pc.json` {
		t.Fatalf("queryServiceConfig() = %#v", got)
	}
}
