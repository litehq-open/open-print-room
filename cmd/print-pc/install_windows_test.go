//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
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
	if len(commands) != 6 || !strings.Contains(commands[0], "/setowner") || !strings.Contains(commands[1], "/reset") || !strings.Contains(commands[2], "/inheritance:r") || !strings.Contains(commands[2], "*S-1-5-18:(OI)(CI)(F)") || !strings.Contains(commands[2], "*S-1-5-32-544:(OI)(CI)(F)") {
		t.Fatalf("new directory ACL was not reset then locked: %v", commands)
	}
	if !strings.Contains(commands[3], path+` /setowner`) || !strings.Contains(commands[4], path+` /reset`) || !strings.Contains(commands[5], path+` /inheritance:r`) || !strings.Contains(commands[5], "*S-1-5-18:(OI)(CI)(F)") || !strings.Contains(commands[5], "*S-1-5-32-544:(OI)(CI)(F)") {
		t.Fatalf("created leaf directory ACL was not reset then locked: %v", commands)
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
	for _, tc := range []struct {
		name      string
		output    string
		wantStart string
		wantBin   string
	}{
		{
			name:      "demand start",
			output:    "SERVICE_NAME: OpenPrintRoomPrintPC\r\n        TYPE               : 10  WIN32_OWN_PROCESS\r\n        START_TYPE         : 3   DEMAND_START\r\n        BINARY_PATH_NAME   : C:\\old\\print-pc.exe -config C:\\old\\print-pc.json\r\n",
			wantStart: "demand",
			wantBin:   `C:\old\print-pc.exe -config C:\old\print-pc.json`,
		},
		{
			name:      "delayed auto start",
			output:    "SERVICE_NAME: OpenPrintRoomPrintPC\r\n        START_TYPE         : 2   AUTO_START (DELAYED)\r\n        BINARY_PATH_NAME   : C:\\old\\print-pc.exe -config C:\\old\\print-pc.json\r\n",
			wantStart: "delayed-auto",
			wantBin:   `C:\old\print-pc.exe -config C:\old\print-pc.json`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return []byte(tc.output), nil
			}
			got, err := queryServiceConfig(context.Background(), runner)
			if err != nil {
				t.Fatal(err)
			}
			if got.start != tc.wantStart || got.binPath != tc.wantBin {
				t.Fatalf("queryServiceConfig() = %#v, want start=%q binPath=%q", got, tc.wantStart, tc.wantBin)
			}
		})
	}
}

func setupInstallTest(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ProgramData", filepath.Join(root, "programdata"))
	oldRunner := runWindowsCommand
	t.Cleanup(func() { runWindowsCommand = oldRunner })
	oldInstallDir := installDir
	t.Cleanup(func() { installDir = oldInstallDir })
	oldExecutable := executablePath
	t.Cleanup(func() { executablePath = oldExecutable })
	installDir = filepath.Join(root, "install")
	source := filepath.Join(root, "source.exe")
	if err := os.WriteFile(source, []byte("stub"), 0o700); err != nil {
		t.Fatal(err)
	}
	executablePath = func() (string, error) { return source, nil }
	m := validConfigMap()
	m["temp_dir"] = filepath.Join(dataDir, "tmp")
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dataDir, "print-pc.json")
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath
}

func installTestRunner(calls *[]string, existing bool, failLog, failStart bool, priorBin string) commandRunner {
	return func(_ context.Context, name string, args ...string) ([]byte, error) {
		*calls = append(*calls, name+" "+strings.Join(args, " "))
		switch {
		case name == "icacls.exe":
			return nil, nil
		case name == "sc.exe" && len(args) > 0:
			switch args[0] {
			case "create":
				if existing {
					return nil, errors.New("service already exists")
				}
				return nil, nil
			case "qc":
				return []byte("SERVICE_NAME: " + serviceName + "\r\n        START_TYPE         : 3   DEMAND_START\r\n        BINARY_PATH_NAME   : " + priorBin + "\r\n"), nil
			case "config":
				return nil, nil
			case "start":
				if failStart {
					return nil, errors.New("start failed")
				}
				return nil, nil
			case "query":
				return []byte("STATE : 1 STOPPED"), nil
			case "stop", "delete":
				return nil, nil
			}
		case strings.HasSuffix(strings.ToLower(name), "wevtutil.exe") && len(args) > 0:
			switch args[0] {
			case "gl":
				return []byte("Enabled: false"), nil
			case "sl":
				if failLog {
					return nil, errors.New("log failed")
				}
				return nil, nil
			}
		}
		return nil, errors.New("unexpected command: " + name + " " + strings.Join(args, " "))
	}
}

func TestInstallPlatformRollsBackNewServiceFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failLog bool
	}{
		{"log enable fails", true},
		{"start fails", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configPath := setupInstallTest(t)
			var calls []string
			runWindowsCommand = installTestRunner(&calls, false, tc.failLog, !tc.failLog, "")
			if err := installPlatform(configPath); err == nil {
				t.Fatal("installPlatform() = nil, want error")
			}
			joined := strings.Join(calls, "\n")
			for _, want := range []string{"sc.exe stop " + serviceName, "sc.exe delete " + serviceName} {
				if !strings.Contains(joined, want) {
					t.Errorf("install rollback calls %q do not contain %q", joined, want)
				}
			}
			if strings.Contains(joined, "sc.exe config ") {
				t.Errorf("new service rollback should not restore config: %q", joined)
			}
			wantLogRestore := !tc.failLog
			if hasLogRestore := strings.Contains(joined, "sl "+printServiceLog+" /e:false"); hasLogRestore != wantLogRestore {
				t.Errorf("log restore present = %v, want %v; calls %q", hasLogRestore, wantLogRestore, joined)
			}
			if _, statErr := os.Stat(installStatePath()); !os.IsNotExist(statErr) {
				t.Errorf("state file remains after rollback: %v", statErr)
			}
		})
	}
}

func TestInstallPlatformLocksProtectedPathsAgainstExplicitNonAdminGrants(t *testing.T) {
	configPath := setupInstallTest(t)
	dataDir := filepath.Dir(configPath)
	tmpDir := filepath.Join(dataDir, "tmp")
	for _, dir := range []string{dataDir, tmpDir, installDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, grant := range []string{"*S-1-5-32-545:(W)", "*S-1-5-11:(W)", "*S-1-1-0:(W)"} {
			runICACLS(t, dir, "/grant", grant)
		}
	}
	var calls []string
	fake := installTestRunner(&calls, false, false, false, "")
	runWindowsCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "icacls.exe" {
			return exec.CommandContext(ctx, name, args...).CombinedOutput()
		}
		return fake(ctx, name, args...)
	}
	if err := installPlatform(configPath); err != nil {
		t.Fatalf("installPlatform() = %v, want nil", err)
	}
	paths := []string{
		dataDir,
		tmpDir,
		installDir,
		filepath.Join(installDir, "print-pc.exe"),
		configPath,
		filepath.Join(dataDir, "logs"),
		installStatePath(),
	}
	for _, path := range paths {
		if err := CheckTokenFileACL(path); err != nil {
			t.Fatalf("installed path %q ACL = %v\n%s", path, err, icaclsListing(path))
		}
		assertOnlySystemAndAdministrators(t, path)
	}
}

func TestInstallPlatformRestoresExistingServiceOnLaterFailure(t *testing.T) {
	prior := `"C:\old\print-pc.exe" -config "C:\old\print-pc.json"`
	for _, tc := range []struct {
		name    string
		failLog bool
	}{
		{"log enable fails", true},
		{"start fails", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configPath := setupInstallTest(t)
			var calls []string
			runWindowsCommand = installTestRunner(&calls, true, tc.failLog, !tc.failLog, prior)
			if err := installPlatform(configPath); err == nil {
				t.Fatal("installPlatform() = nil, want error")
			}
			joined := strings.Join(calls, "\n")
			newBin := serviceBinaryPath(filepath.Join(installDir, "print-pc.exe"), configPath)
			if !strings.Contains(joined, "sc.exe config "+serviceName+" binPath= "+newBin+" start= auto") {
				t.Fatalf("install did not change the existing service configuration: %q", joined)
			}
			want := "sc.exe config " + serviceName + " binPath= " + prior + " start= demand"
			if !strings.Contains(joined, want) {
				t.Fatalf("install rollback calls %q do not restore prior service configuration %q", joined, want)
			}
			if strings.Contains(joined, "sc.exe delete") || strings.Contains(joined, "sc.exe stop") {
				t.Errorf("rollback removed or stopped existing service: %q", joined)
			}
			wantLogRestore := !tc.failLog
			if hasLogRestore := strings.Contains(joined, "sl "+printServiceLog+" /e:false"); hasLogRestore != wantLogRestore {
				t.Errorf("log restore present = %v, want %v; calls %q", hasLogRestore, wantLogRestore, joined)
			}
			if _, statErr := os.Stat(installStatePath()); !os.IsNotExist(statErr) {
				t.Errorf("state file remains after rollback: %v", statErr)
			}
		})
	}
}
