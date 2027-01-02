//go:build windows

package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	for _, command := range commands {
		if !strings.HasSuffix(command, " /L") {
			t.Errorf("icacls command %q does not pass /L", command)
		}
	}
	if !strings.Contains(commands[3], path+` /setowner`) || !strings.Contains(commands[4], path+` /reset`) || !strings.Contains(commands[5], path+` /inheritance:r`) || !strings.Contains(commands[5], "*S-1-5-18:(OI)(CI)(F)") || !strings.Contains(commands[5], "*S-1-5-32-544:(OI)(CI)(F)") {
		t.Fatalf("created leaf directory ACL was not reset then locked: %v", commands)
	}
}

func TestSecureProtectedDirectoryRefusesExistingPermissiveACL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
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
	rollbackInstall(runner, installRollback{
		serviceCreated: true,
		logChanged:     true,
		wasEnabled:     false,
		stateExisted:   false,
		statePath:      statePath,
	})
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
	prior := &serviceConfig{
		binPath: `"C:\old path\print-pc.exe" -config "C:\old\print-pc.json"`,
		start:   "demand",
	}
	rollbackInstall(runner, installRollback{
		priorService: prior,
		logChanged:   true,
		wasEnabled:   false,
		stateExisted: true,
		statePath:    filepath.Join(t.TempDir(), "state"),
	})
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

func TestPrintLogEnabled(t *testing.T) {
	for _, tc := range []struct {
		name    string
		output  string
		err     error
		want    bool
		wantErr bool
	}{
		{
			name:   "enabled",
			output: "Log: Microsoft-Windows-PrintService/Operational\r\n  Enabled: true\r\n",
			want:   true,
		},
		{
			name:   "disabled",
			output: "Log: Microsoft-Windows-PrintService/Operational\r\n  Enabled: false\r\n",
			want:   false,
		},
		{
			name:    "command error",
			err:     errors.New("wevtutil failed"),
			want:    false,
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldRunner := runWindowsCommand
			t.Cleanup(func() { runWindowsCommand = oldRunner })
			runWindowsCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name != wevtutilPath() || len(args) < 2 || args[0] != "gl" {
					return nil, errors.New("unexpected command")
				}
				return []byte(tc.output), tc.err
			}
			got, err := printLogEnabled(context.Background())
			if (err != nil) != tc.wantErr {
				t.Fatalf("printLogEnabled() error = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("printLogEnabled() = %v, want %v", got, tc.want)
			}
		})
	}
}

// allowTestProtectedPaths lets tests that use temporary folders keep their
// own owner and no links. The real owner and link checks are covered on
// Windows by TestRealPathOwnerAllowed and TestRealPathIsReparsePoint.
func allowTestProtectedPaths(t *testing.T) {
	t.Helper()
	oldIsReparse, oldOwnerAllowed := pathIsReparsePoint, pathOwnerAllowed
	t.Cleanup(func() {
		pathIsReparsePoint, pathOwnerAllowed = oldIsReparse, oldOwnerAllowed
	})
	pathIsReparsePoint = func(string) (bool, error) { return false, nil }
	pathOwnerAllowed = func(string) (bool, error) { return true, nil }
}

func setupInstallTest(t *testing.T) string {
	t.Helper()
	allowTestProtectedPaths(t)
	root := t.TempDir()
	programData := filepath.Join(root, "programdata")
	t.Setenv("ProgramData", programData)
	dataDir := filepath.Join(programData, "Open Print Room")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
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

func writeInstallConfig(t *testing.T, path string, overrides map[string]any) {
	t.Helper()
	m := validConfigMap()
	m["temp_dir"] = filepath.Join(filepath.Dir(path), "tmp")
	for key, value := range overrides {
		m[key] = value
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func installTestRunner(calls *[]string, existing, running, failLog, failStart bool, priorBin string) commandRunner {
	serviceInstalled := existing
	binPath := priorBin
	startType := "demand"
	if !existing {
		binPath = ""
		startType = ""
	}
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		*calls = append(*calls, name+" "+strings.Join(args, " "))
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		switch {
		case name == "icacls.exe":
			return nil, nil
		case name == "sc.exe" && len(args) > 0:
			switch args[0] {
			case "create":
				if existing {
					return nil, errors.New("service already exists")
				}
				serviceInstalled = true
				binPath = scArgValue(args, "binPath=")
				startType = scArgValue(args, "start=")
				return nil, nil
			case "qc":
				if !serviceInstalled {
					return nil, errors.New("service does not exist")
				}
				return []byte(serviceConfigOutput(binPath, startType)), nil
			case "config":
				if !serviceInstalled {
					return nil, errors.New("service does not exist")
				}
				binPath = scArgValue(args, "binPath=")
				startType = scArgValue(args, "start=")
				return nil, nil
			case "start":
				if failStart {
					return nil, errors.New("start failed")
				}
				running = true
				return nil, nil
			case "query":
				if !serviceInstalled {
					return []byte("FAILED 1060: The specified service does not exist as an installed service."), errors.New("exit status 1060")
				}
				if running {
					return []byte("STATE              : 4  RUNNING"), nil
				}
				return []byte("STATE              : 1  STOPPED"), nil
			case "stop":
				running = false
				return nil, nil
			case "delete":
				serviceInstalled = false
				running = false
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

func serviceConfigOutput(binPath, startType string) string {
	start := "3   DEMAND_START"
	if startType == "auto" {
		start = "2   AUTO_START"
	}
	return "SERVICE_NAME: " + serviceName + "\r\n        START_TYPE         : " + start + "\r\n        BINARY_PATH_NAME   : " + binPath + "\r\n"
}

func scArgValue(args []string, key string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == key {
			return args[i+1]
		}
	}
	return ""
}

func callIndex(calls []string, want string) int {
	for i, call := range calls {
		if call == want {
			return i
		}
	}
	return -1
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
			runWindowsCommand = installTestRunner(&calls, false, false, tc.failLog, !tc.failLog, "")
			err := installPlatform(configPath)
			if err == nil {
				t.Fatal("installPlatform() = nil, want error")
			}
			if !strings.Contains(err.Error(), "the earlier version runs again") || strings.Contains(err.Error(), "sc.exe delete") {
				t.Errorf("installPlatform() error = %v, want the rolled back message without service removal advice", err)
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

func TestInstallPlatformRollbackUsesFreshContext(t *testing.T) {
	configPath := setupInstallTest(t)
	installCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls []string
	var refused []string
	var rollbackCalls []string
	fake := installTestRunner(&calls, false, false, false, true, "")
	runWindowsCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if ctx.Err() != nil {
			refused = append(refused, name+" "+strings.Join(args, " "))
			return nil, ctx.Err()
		}
		if name == "sc.exe" && len(args) > 0 && args[0] == "start" {
			calls = append(calls, name+" "+strings.Join(args, " "))
			cancel()
			return nil, context.DeadlineExceeded
		}
		out, err := fake(ctx, name, args...)
		if name == "sc.exe" && len(args) > 0 && (args[0] == "stop" || args[0] == "delete") {
			rollbackCalls = append(rollbackCalls, name+" "+strings.Join(args, " "))
		}
		if strings.HasSuffix(strings.ToLower(name), "wevtutil.exe") && len(args) > 2 && args[0] == "sl" && args[2] == "/e:false" {
			rollbackCalls = append(rollbackCalls, name+" "+strings.Join(args, " "))
		}
		return out, err
	}
	if err := installWithContext(installCtx, configPath); err == nil {
		t.Fatal("installWithContext() = nil, want error")
	}
	for _, call := range refused {
		for _, want := range []string{"sc.exe stop", "sc.exe delete", "/e:false"} {
			if strings.Contains(call, want) {
				t.Errorf("rollback command ran on the expired install context: %q", call)
			}
		}
	}
	joined := strings.Join(rollbackCalls, "\n")
	for _, want := range []string{
		"sc.exe stop " + serviceName,
		"sc.exe delete " + serviceName,
		"sl " + printServiceLog + " /e:false",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("rollback calls %q do not contain %q", joined, want)
		}
	}
	if _, statErr := os.Stat(installStatePath()); !os.IsNotExist(statErr) {
		t.Errorf("state file remains after rollback: %v", statErr)
	}
}

func TestInstallPlatformSavesLogStateBeforeEnabling(t *testing.T) {
	for _, tc := range []struct {
		name       string
		logEnabled bool
		wantState  string
	}{
		{"log disabled", false, "enabled-by-install\n"},
		{"log already enabled", true, "already-enabled\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configPath := setupInstallTest(t)
			var calls []string
			fake := installTestRunner(&calls, false, false, false, false, "")
			var stateWhenEnabled string
			var sawEnable bool
			runWindowsCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if strings.HasSuffix(strings.ToLower(name), "wevtutil.exe") && len(args) > 0 && args[0] == "gl" {
					calls = append(calls, name+" "+strings.Join(args, " "))
					if tc.logEnabled {
						return []byte("Log: Microsoft-Windows-PrintService/Operational\r\n  Enabled: true\r\n"), nil
					}
					return []byte("Log: Microsoft-Windows-PrintService/Operational\r\n  Enabled: false\r\n"), nil
				}
				if strings.HasSuffix(strings.ToLower(name), "wevtutil.exe") && len(args) > 0 && args[0] == "sl" {
					sawEnable = true
					data, err := os.ReadFile(installStatePath())
					if err != nil {
						t.Errorf("install state not saved before enabling log: %v", err)
					} else {
						stateWhenEnabled = string(data)
					}
				}
				return fake(ctx, name, args...)
			}
			if err := installPlatform(configPath); err != nil {
				t.Fatalf("installPlatform() = %v, want nil", err)
			}
			if !sawEnable {
				t.Fatal("install did not enable the event log")
			}
			if stateWhenEnabled != tc.wantState {
				t.Errorf("state saved before enabling = %q, want %q", stateWhenEnabled, tc.wantState)
			}
			data, err := os.ReadFile(installStatePath())
			if err != nil {
				t.Fatalf("read saved log state after install: %v", err)
			}
			if string(data) != tc.wantState {
				t.Errorf("saved log state after install = %q, want %q", data, tc.wantState)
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
	fake := installTestRunner(&calls, false, false, false, false, "")
	runWindowsCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "icacls.exe" {
			if len(args) == 0 || args[len(args)-1] != "/L" {
				t.Errorf("icacls command %v does not pass /L", args)
			}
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

func TestInstallRechecksProtectedPathsAfterLocking(t *testing.T) {
	configPath := setupInstallTest(t)
	var calls []string
	fake := installTestRunner(&calls, false, false, false, false, "")
	swapped := false
	oldRunner := runWindowsCommand
	t.Cleanup(func() { runWindowsCommand = oldRunner })
	runWindowsCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "icacls.exe" && !swapped {
			swapped = true
		}
		return fake(ctx, name, args...)
	}
	oldOwnerAllowed := pathOwnerAllowed
	t.Cleanup(func() { pathOwnerAllowed = oldOwnerAllowed })
	pathOwnerAllowed = func(path string) (bool, error) {
		if swapped && samePath(path, configPath) {
			return false, nil
		}
		return true, nil
	}
	err := installPlatform(configPath)
	if err == nil {
		t.Fatal("installPlatform() = nil, want re-check refusal")
	}
	if !strings.Contains(err.Error(), "owned by an account other than SYSTEM") {
		t.Fatalf("installPlatform() error = %v, want protected path owner refusal", err)
	}
	if !swapped {
		t.Fatal("install never locked a folder before the re-check")
	}
	joined := strings.ToLower(strings.Join(calls, "\n"))
	for _, want := range []string{"sc.exe", "wevtutil.exe"} {
		if strings.Contains(joined, want) {
			t.Errorf("install ran %s before the re-check passed: %q", want, calls)
		}
	}
	for _, name := range []string{"print-pc.exe", "print-pc.new.exe"} {
		if _, statErr := os.Stat(filepath.Join(installDir, name)); !os.IsNotExist(statErr) {
			t.Errorf("%s was copied before the re-check passed: %v", name, statErr)
		}
	}
	if _, statErr := os.Stat(installStatePath()); !os.IsNotExist(statErr) {
		t.Errorf("install state was created before the re-check passed: %v", statErr)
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
			runWindowsCommand = installTestRunner(&calls, true, false, tc.failLog, !tc.failLog, prior)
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

func TestInstallPlatformStopsAndStartsRunningService(t *testing.T) {
	prior := `"C:\old\print-pc.exe" -config "C:\old\print-pc.json"`
	configPath := setupInstallTest(t)
	var calls []string
	runWindowsCommand = installTestRunner(&calls, true, true, false, false, prior)
	if err := installPlatform(configPath); err != nil {
		t.Fatalf("installPlatform() = %v, want nil", err)
	}
	newBin := serviceBinaryPath(filepath.Join(installDir, "print-pc.exe"), configPath)
	stopIndex := callIndex(calls, "sc.exe stop "+serviceName)
	configIndex := callIndex(calls, "sc.exe config "+serviceName+" binPath= "+newBin+" start= auto")
	startIndex := callIndex(calls, "sc.exe start "+serviceName)
	if stopIndex < 0 {
		t.Fatalf("install did not stop the running service: %q", calls)
	}
	if configIndex < 0 {
		t.Fatalf("install did not reconfigure the service: %q", calls)
	}
	if startIndex < 0 {
		t.Fatalf("install did not start the service: %q", calls)
	}
	if !(stopIndex < configIndex && configIndex < startIndex) {
		t.Fatalf("install order stop=%d config=%d start=%d, want stop before config before start: %q", stopIndex, configIndex, startIndex, calls)
	}
}

func TestInstallPlatformFailsWhenServiceDoesNotRunNewConfig(t *testing.T) {
	prior := `"C:\old\print-pc.exe" -config "C:\old\print-pc.json"`
	configPath := setupInstallTest(t)
	var calls []string
	fake := installTestRunner(&calls, true, true, false, false, prior)
	runWindowsCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "sc.exe" && len(args) > 0 && args[0] == "qc" {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return []byte(serviceConfigOutput(prior, "demand")), nil
		}
		return fake(ctx, name, args...)
	}
	err := installPlatform(configPath)
	if err == nil {
		t.Fatal("installPlatform() = nil, want error")
	}
	if !strings.Contains(err.Error(), "not running the new configuration") {
		t.Errorf("installPlatform() error = %v, want new configuration failure", err)
	}
	joined := strings.Join(calls, "\n")
	wantRestore := "sc.exe config " + serviceName + " binPath= " + prior + " start= demand"
	if !strings.Contains(joined, wantRestore) {
		t.Errorf("rollback calls %q do not restore prior configuration %q", joined, wantRestore)
	}
	if !strings.Contains(joined, "sc.exe start "+serviceName) {
		t.Errorf("rollback calls %q do not restart the previously running service", joined)
	}
}

func TestUninstallPlatformRestoresLogState(t *testing.T) {
	for _, tc := range []struct {
		name          string
		state         string
		statePresent  bool
		deleteErr     error
		queryOutput   string
		queryErr      error
		wantErr       bool
		wantLogOff    bool
		wantStateKept bool
	}{
		{
			name:         "enabled by install",
			state:        "enabled-by-install\n",
			statePresent: true,
			wantLogOff:   true,
		},
		{
			name:         "already enabled",
			state:        "already-enabled\n",
			statePresent: true,
			wantLogOff:   false,
		},
		{
			name:         "missing state",
			statePresent: false,
			wantLogOff:   false,
		},
		{
			name:         "service absent 1060 repeat",
			statePresent: false,
			deleteErr:    errors.New("exit status 1060"),
			queryOutput:  "FAILED 1060: The specified service does not exist as an installed service.",
			queryErr:     errors.New("exit status 1060"),
			wantLogOff:   false,
		},
		{
			name:         "service absent 1060 restores saved state",
			state:        "enabled-by-install\n",
			statePresent: true,
			deleteErr:    errors.New("exit status 1060"),
			queryOutput:  "FAILED 1060: The specified service does not exist as an installed service.",
			queryErr:     errors.New("exit status 1060"),
			wantLogOff:   true,
		},
		{
			name:          "delete fails and query fails",
			state:         "enabled-by-install\n",
			statePresent:  true,
			deleteErr:     errors.New("access denied"),
			queryErr:      errors.New("query failed"),
			wantErr:       true,
			wantStateKept: true,
		},
		{
			name:          "delete fails and query reports other error",
			state:         "enabled-by-install\n",
			statePresent:  true,
			deleteErr:     errors.New("access denied"),
			queryOutput:   "FAILED 5: Access is denied.",
			wantErr:       true,
			wantStateKept: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			allowTestProtectedPaths(t)
			root := t.TempDir()
			t.Setenv("ProgramData", filepath.Join(root, "programdata"))
			oldInstallDir := installDir
			t.Cleanup(func() { installDir = oldInstallDir })
			installDir = filepath.Join(root, "install")
			statePath := installStatePath()
			if tc.statePresent {
				if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(statePath, []byte(tc.state), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			oldRunner := runWindowsCommand
			t.Cleanup(func() { runWindowsCommand = oldRunner })
			var calls []string
			runWindowsCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				calls = append(calls, name+" "+strings.Join(args, " "))
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				switch {
				case name == "sc.exe" && len(args) > 0:
					switch args[0] {
					case "stop":
						return nil, nil
					case "delete":
						if tc.deleteErr != nil {
							return []byte("delete failed"), tc.deleteErr
						}
						return nil, nil
					case "query":
						if tc.queryErr != nil || tc.queryOutput != "" {
							return []byte(tc.queryOutput), tc.queryErr
						}
						return []byte("STATE              : 1  STOPPED"), nil
					}
				case strings.HasSuffix(strings.ToLower(name), "wevtutil.exe") && len(args) > 0 && args[0] == "sl":
					return nil, nil
				}
				return nil, errors.New("unexpected command: " + name + " " + strings.Join(args, " "))
			}
			err := uninstallPlatform()
			if (err != nil) != tc.wantErr {
				t.Fatalf("uninstallPlatform() error = %v, wantErr %v", err, tc.wantErr)
			}
			joined := strings.Join(calls, "\n")
			wantLogCall := "sl " + printServiceLog + " /e:false"
			if hasLogOff := strings.Contains(joined, wantLogCall); hasLogOff != tc.wantLogOff {
				t.Errorf("log restore called = %v, want %v; calls %q", hasLogOff, tc.wantLogOff, joined)
			}
			_, statErr := os.Stat(statePath)
			stateExists := statErr == nil
			if tc.wantStateKept {
				if !stateExists {
					t.Errorf("state file was removed after failed uninstall")
				}
			} else if stateExists {
				t.Errorf("state file remains after uninstall")
			}
		})
	}
}

func TestInstallRefusesPathsOutsideProtectedFolders(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configIn  string
		overrides func(sibling string) map[string]any
	}{
		{
			name:     "config in sibling folder",
			configIn: "sibling",
		},
		{
			name:      "temp_dir in sibling folder",
			overrides: func(sibling string) map[string]any {
				return map[string]any{"temp_dir": filepath.Join(sibling, "tmp")}
			},
		},
		{
			name:      "journal_path in sibling folder",
			overrides: func(sibling string) map[string]any {
				return map[string]any{"journal_path": filepath.Join(sibling, "journal.json")}
			},
		},
		{
			name:      "temp_dir in Windows Temp",
			overrides: func(_ string) map[string]any {
				return map[string]any{"temp_dir": `C:\Windows\Temp`}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configPath := setupInstallTest(t)
			dataDir := filepath.Dir(configPath)
			sibling := filepath.Join(filepath.Dir(dataDir), "Open Print Room2")
			installPath := configPath
			var overrides map[string]any
			if tc.configIn == "sibling" {
				installPath = filepath.Join(sibling, "print-pc.json")
			} else {
				overrides = tc.overrides(sibling)
			}
			writeInstallConfig(t, installPath, overrides)
			var calls []string
			runWindowsCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
				calls = append(calls, name+" "+strings.Join(args, " "))
				return nil, errors.New("unexpected command")
			}
			err := installPlatform(installPath)
			if err == nil {
				t.Fatal("installPlatform() = nil, want refusal")
			}
			if !strings.Contains(err.Error(), "must be inside") {
				t.Errorf("installPlatform() error = %v, want the folder rule sentence", err)
			}
			if len(calls) != 0 {
				t.Errorf("install ran commands before refusing: %v", calls)
			}
			if _, statErr := os.Stat(installDir); !os.IsNotExist(statErr) {
				t.Errorf("install folder was created before refusing: %v", statErr)
			}
			if _, statErr := os.Stat(installStatePath()); !os.IsNotExist(statErr) {
				t.Errorf("state file was created before refusing: %v", statErr)
			}
			if _, statErr := os.Stat(filepath.Join(dataDir, "tmp")); !os.IsNotExist(statErr) {
				t.Errorf("tmp folder was created before refusing: %v", statErr)
			}
			if _, statErr := os.Stat(filepath.Join(dataDir, "logs")); !os.IsNotExist(statErr) {
				t.Errorf("logs folder was created before refusing: %v", statErr)
			}
			if _, statErr := os.Stat(filepath.Join(sibling, "tmp")); !os.IsNotExist(statErr) {
				t.Errorf("sibling tmp folder was created before refusing: %v", statErr)
			}
		})
	}
}

func TestInstallAcceptsPathsInsideProtectedFoldersIgnoringCase(t *testing.T) {
	configPath := setupInstallTest(t)
	dataDir := filepath.Dir(configPath)
	upperConfigPath := strings.ToUpper(configPath)
	writeInstallConfig(t, configPath, map[string]any{
		"temp_dir":     strings.ToUpper(filepath.Join(dataDir, "tmp")),
		"journal_path": strings.ToUpper(filepath.Join(dataDir, "journal.json")),
	})
	var calls []string
	runWindowsCommand = installTestRunner(&calls, false, false, false, false, "")
	if err := installPlatform(upperConfigPath); err != nil {
		t.Fatalf("installPlatform() = %v, want nil", err)
	}
	if _, err := os.Stat(filepath.Join(installDir, "print-pc.exe")); err != nil {
		t.Fatalf("installed executable missing: %v", err)
	}
}

func TestInstallWaitsForRunningAfterStartPending(t *testing.T) {
	configPath := setupInstallTest(t)
	var calls []string
	fake := installTestRunner(&calls, false, false, false, false, "")
	pendingLeft := 2
	pendingQueries := 0
	started := false
	sawRunning := false
	runWindowsCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "sc.exe" && len(args) > 0 {
			switch args[0] {
			case "start":
				started = true
			case "query":
				if started && pendingLeft > 0 {
					pendingLeft--
					pendingQueries++
					calls = append(calls, name+" "+strings.Join(args, " "))
					return []byte("STATE              : 2  START_PENDING"), nil
				}
				if started {
					out, err := fake(ctx, name, args...)
					if err == nil && strings.Contains(string(out), "RUNNING") {
						sawRunning = true
					}
					return out, err
				}
			}
		}
		return fake(ctx, name, args...)
	}
	if err := installPlatform(configPath); err != nil {
		t.Fatalf("installPlatform() = %v, want nil", err)
	}
	if pendingQueries != 2 {
		t.Errorf("pending queries = %d, want 2", pendingQueries)
	}
	if !sawRunning {
		t.Errorf("install did not observe RUNNING; calls %q", calls)
	}
	joined := strings.Join(calls, "\n")
	if strings.Contains(joined, "sc.exe stop "+serviceName) || strings.Contains(joined, "sc.exe delete "+serviceName) {
		t.Errorf("install rolled back a pending start that became running: %q", calls)
	}
}

func TestInstallRollsBackAtOnceWhenServiceStopsAfterStart(t *testing.T) {
	configPath := setupInstallTest(t)
	var calls []string
	fake := installTestRunner(&calls, false, false, false, false, "")
	started := false
	rollbackSeen := false
	queriesBeforeRollback := 0
	runWindowsCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "sc.exe" && len(args) > 0 {
			switch args[0] {
			case "start":
				started = true
			case "stop":
				rollbackSeen = true
			case "query":
				if started && !rollbackSeen {
					queriesBeforeRollback++
					calls = append(calls, name+" "+strings.Join(args, " "))
					return []byte("STATE              : 1  STOPPED"), nil
				}
			}
		}
		return fake(ctx, name, args...)
	}
	startedAt := time.Now()
	err := installPlatform(configPath)
	elapsed := time.Since(startedAt)
	if err == nil {
		t.Fatal("installPlatform() = nil, want error")
	}
	if !strings.Contains(err.Error(), "stopped after start") {
		t.Errorf("installPlatform() error = %v, want stopped after start", err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("install waited %s after the service stopped", elapsed)
	}
	if queriesBeforeRollback != 1 {
		t.Errorf("queries after start before rollback = %d, want 1", queriesBeforeRollback)
	}
	joined := strings.Join(calls, "\n")
	for _, want := range []string{"sc.exe stop " + serviceName, "sc.exe delete " + serviceName} {
		if !strings.Contains(joined, want) {
			t.Errorf("rollback calls %q do not contain %q", joined, want)
		}
	}
	if _, statErr := os.Stat(installStatePath()); !os.IsNotExist(statErr) {
		t.Errorf("state file remains after rollback: %v", statErr)
	}
}

func TestInstallUpdateFailedStartRestoresOldExecutableAndService(t *testing.T) {
	configPath := setupInstallTest(t)
	target := filepath.Join(installDir, "print-pc.exe")
	oldPath := filepath.Join(installDir, "print-pc.old.exe")
	newPath := filepath.Join(installDir, "print-pc.new.exe")
	if err := os.MkdirAll(installDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("old-binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	prior := `"C:\old\print-pc.exe" -config "C:\old\print-pc.json"`
	var calls []string
	fake := installTestRunner(&calls, true, true, false, false, prior)
	startCalls := 0
	contentAtRollbackStart := ""
	runWindowsCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "sc.exe" && len(args) > 0 && args[0] == "start" {
			startCalls++
			if startCalls == 1 {
				calls = append(calls, name+" "+strings.Join(args, " "))
				return nil, errors.New("start failed")
			}
			data, err := os.ReadFile(target)
			if err == nil {
				contentAtRollbackStart = string(data)
			}
		}
		return fake(ctx, name, args...)
	}
	err := installPlatform(configPath)
	if err == nil {
		t.Fatal("installPlatform() = nil, want error")
	}
	if !strings.Contains(err.Error(), "the earlier version runs again") || strings.Contains(err.Error(), "sc.exe delete") {
		t.Errorf("installPlatform() error = %v, want the rolled back message without service removal advice", err)
	}
	if startCalls != 2 {
		t.Fatalf("service starts = %d, want failed start then rollback start", startCalls)
	}
	if contentAtRollbackStart != "old-binary" {
		t.Errorf("old executable at rollback start = %q, want old-binary", contentAtRollbackStart)
	}
	data, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatalf("read restored executable: %v", readErr)
	}
	if string(data) != "old-binary" {
		t.Errorf("executable after rollback = %q, want old-binary", data)
	}
	if _, statErr := os.Stat(oldPath); !os.IsNotExist(statErr) {
		t.Errorf("backup executable remains after rollback: %v", statErr)
	}
	if _, statErr := os.Stat(newPath); !os.IsNotExist(statErr) {
		t.Errorf("new executable remains after rollback: %v", statErr)
	}
	joined := strings.Join(calls, "\n")
	wantRestore := "sc.exe config " + serviceName + " binPath= " + prior + " start= demand"
	if !strings.Contains(joined, wantRestore) {
		t.Errorf("rollback calls %q do not restore prior service configuration %q", joined, wantRestore)
	}
	out, queryErr := fake(context.Background(), "sc.exe", "query", serviceName)
	if queryErr != nil {
		t.Fatalf("query service after rollback: %v", queryErr)
	}
	if !strings.Contains(string(out), "RUNNING") {
		t.Errorf("service after rollback = %q, want RUNNING", out)
	}
}

func TestInstallUpdateRemovesOldExecutableOnlyAfterRunning(t *testing.T) {
	configPath := setupInstallTest(t)
	target := filepath.Join(installDir, "print-pc.exe")
	oldPath := filepath.Join(installDir, "print-pc.old.exe")
	newPath := filepath.Join(installDir, "print-pc.new.exe")
	if err := os.MkdirAll(installDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("old-binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	prior := `"C:\old\print-pc.exe" -config "C:\old\print-pc.json"`
	var calls []string
	fake := installTestRunner(&calls, true, true, false, false, prior)
	started := false
	oldAtStart := false
	oldAtRunning := false
	oldAtConfig := false
	runWindowsCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "sc.exe" && len(args) > 0 {
			switch args[0] {
			case "start":
				started = true
				if _, statErr := os.Stat(oldPath); statErr == nil {
					oldAtStart = true
				}
			case "query":
				out, err := fake(ctx, name, args...)
				if started && err == nil && strings.Contains(string(out), "RUNNING") {
					if _, statErr := os.Stat(oldPath); statErr == nil {
						oldAtRunning = true
					}
				}
				return out, err
			case "qc":
				out, err := fake(ctx, name, args...)
				if started && err == nil {
					if _, statErr := os.Stat(oldPath); statErr == nil {
						oldAtConfig = true
					}
				}
				return out, err
			}
		}
		return fake(ctx, name, args...)
	}
	if err := installPlatform(configPath); err != nil {
		t.Fatalf("installPlatform() = %v, want nil", err)
	}
	if !oldAtStart {
		t.Error("old executable was removed before the service start")
	}
	if !oldAtRunning {
		t.Error("old executable was removed before the service reported RUNNING")
	}
	if !oldAtConfig {
		t.Error("old executable was removed before the running service configuration was checked")
	}
	if _, statErr := os.Stat(oldPath); !os.IsNotExist(statErr) {
		t.Errorf("old executable remains after a successful update: %v", statErr)
	}
	if _, statErr := os.Stat(newPath); !os.IsNotExist(statErr) {
		t.Errorf("new executable remains after a successful update: %v", statErr)
	}
	data, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatalf("read updated executable: %v", readErr)
	}
	if string(data) != "stub" {
		t.Errorf("updated executable = %q, want stub", data)
	}
}

func TestInstallFailedRollbackKeepsRepairMessage(t *testing.T) {
	configPath := setupInstallTest(t)
	var calls []string
	fake := installTestRunner(&calls, false, false, false, true, "")
	runWindowsCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "sc.exe" && len(args) > 0 && args[0] == "delete" {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return nil, errors.New("delete failed")
		}
		return fake(ctx, name, args...)
	}
	err := installPlatform(configPath)
	if err == nil {
		t.Fatal("installPlatform() = nil, want error")
	}
	if !strings.Contains(err.Error(), "sc.exe delete") {
		t.Errorf("installPlatform() error = %v, want the repair hint when rollback fails", err)
	}
	if strings.Contains(err.Error(), "the earlier version runs again") {
		t.Errorf("installPlatform() error = %v, must not claim the earlier version runs again", err)
	}
}

func TestInstallCopyFailureRemovesPartialNewExecutable(t *testing.T) {
	configPath := setupInstallTest(t)
	sourceDir := filepath.Join(filepath.Dir(configPath), "source-dir")
	if err := os.Mkdir(sourceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	executablePath = func() (string, error) { return sourceDir, nil }
	var calls []string
	runWindowsCommand = installTestRunner(&calls, false, false, false, false, "")
	err := installPlatform(configPath)
	if err == nil {
		t.Fatal("installPlatform() = nil, want copy failure")
	}
	if !strings.Contains(err.Error(), "cannot copy print-pc executable") {
		t.Fatalf("installPlatform() error = %v, want copy failure", err)
	}
	newPath := filepath.Join(installDir, "print-pc.new.exe")
	if _, statErr := os.Stat(newPath); !os.IsNotExist(statErr) {
		t.Fatalf("half-written executable remains after copy failure: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(installDir, "print-pc.exe")); !os.IsNotExist(statErr) {
		t.Fatalf("installed executable exists after copy failure: %v", statErr)
	}
	if joined := strings.Join(calls, "\n"); strings.Contains(joined, "sc.exe") {
		t.Errorf("install touched the service after copy failure: %q", calls)
	}
}

func TestInstallSucceedsWhenOldExecutableCannotBeRemoved(t *testing.T) {
	configPath := setupInstallTest(t)
	target := filepath.Join(installDir, "print-pc.exe")
	oldPath := filepath.Join(installDir, "print-pc.old.exe")
	if err := os.MkdirAll(installDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("old-binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	prior := `"C:\old\print-pc.exe" -config "C:\old\print-pc.json"`
	var calls []string
	fake := installTestRunner(&calls, true, false, false, false, prior)
	started := false
	locked := false
	runWindowsCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "sc.exe" && len(args) > 0 && args[0] == "qc" && started && !locked {
			out, err := fake(ctx, name, args...)
			if err == nil {
				if removeErr := os.Remove(oldPath); removeErr != nil {
					t.Errorf("remove old executable before locking it: %v", removeErr)
				}
				// A non-empty folder cannot be removed on any system, so the
				// final cleanup of the old executable fails.
				if mkdirErr := os.MkdirAll(filepath.Join(oldPath, "locked"), 0o700); mkdirErr != nil {
					t.Errorf("make old executable undeletable: %v", mkdirErr)
				}
				locked = true
			}
			return out, err
		}
		if name == "sc.exe" && len(args) > 0 && args[0] == "start" {
			started = true
		}
		return fake(ctx, name, args...)
	}
	if err := installPlatform(configPath); err != nil {
		t.Fatalf("installPlatform() = %v, want nil", err)
	}
	if !locked {
		t.Fatal("old executable was not locked before removal")
	}
	if _, statErr := os.Stat(oldPath); statErr != nil {
		t.Fatalf("old executable should remain for the next install: %v", statErr)
	}
	data, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatalf("read updated executable: %v", readErr)
	}
	if string(data) != "stub" {
		t.Errorf("updated executable = %q, want stub", data)
	}
	joined := strings.Join(calls, "\n")
	if strings.Contains(joined, "sc.exe stop "+serviceName) || strings.Contains(joined, "sc.exe delete "+serviceName) {
		t.Errorf("install rolled back when only the old file could not be removed: %q", calls)
	}
}

func TestPairedConfigPassesInstallPathCheck(t *testing.T) {
	root := t.TempDir()
	programData := filepath.Join(root, "programdata")
	t.Setenv("ProgramData", programData)
	dataDir := filepath.Join(programData, "Open Print Room")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(pairExchangeResponse{PrintPCID: "pc-test", PrinterID: "printer-test", Token: "token-test"})
	}))
	defer server.Close()
	caPath := filepath.Join(root, "ca.pem")
	pemData := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(caPath, pemData, 0600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dataDir, "print-pc.json")
	initial := Config{CAFile: caPath}
	data, err := json.Marshal(initial)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := pairPrintPC(context.Background(), server.URL, "23456-789AB", configPath, "Local queue", "Desk", false); err != nil {
		t.Fatalf("pairPrintPC() = %v", err)
	}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err = resolveConfigPaths(configPath, cfg)
	if err != nil {
		t.Fatal(err)
	}
	installRoot, dataRoot, err := installRoots()
	if err != nil {
		t.Fatal(err)
	}
	journalDir := dataDir
	if err := checkInstallPaths(dataDir, cfg.TempDir, journalDir, installRoot, dataRoot); err != nil {
		t.Fatalf("paired config refused by install path check: %v", err)
	}
	if cfg.TempDir != filepath.Join(dataDir, "tmp") {
		t.Fatalf("paired temp_dir = %q, want %q", cfg.TempDir, filepath.Join(dataDir, "tmp"))
	}
	oldTemp := filepath.Join(os.TempDir(), "OpenPrintRoom", "files")
	err = checkInstallPaths(dataDir, oldTemp, journalDir, installRoot, dataRoot)
	if err == nil {
		t.Fatalf("install path check accepted the old user temp folder %q", oldTemp)
	}
	if !strings.Contains(err.Error(), "temp_dir") || !strings.Contains(err.Error(), "must be inside") {
		t.Fatalf("install path check error = %v, want temp_dir refusal", err)
	}
}

func TestInstallFreshWithoutOldExecutable(t *testing.T) {
	configPath := setupInstallTest(t)
	target := filepath.Join(installDir, "print-pc.exe")
	oldPath := filepath.Join(installDir, "print-pc.old.exe")
	newPath := filepath.Join(installDir, "print-pc.new.exe")
	var calls []string
	runWindowsCommand = installTestRunner(&calls, false, false, false, false, "")
	if err := installPlatform(configPath); err != nil {
		t.Fatalf("installPlatform() = %v, want nil", err)
	}
	data, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatalf("read installed executable: %v", readErr)
	}
	if string(data) != "stub" {
		t.Errorf("installed executable = %q, want stub", data)
	}
	if _, statErr := os.Stat(oldPath); !os.IsNotExist(statErr) {
		t.Errorf("old executable exists after fresh install: %v", statErr)
	}
	if _, statErr := os.Stat(newPath); !os.IsNotExist(statErr) {
		t.Errorf("new executable remains after fresh install: %v", statErr)
	}
}

func TestInstallRefusesLinkedOrForeignProtectedFolder(t *testing.T) {
	for _, tc := range []struct {
		name    string
		target  string
		link    bool
		wantErr string
	}{
		{"linked data folder", "data", true, "is a link"},
		{"foreign owner data folder", "data", false, "owned by an account other than SYSTEM"},
		{"linked install folder", "install", true, "is a link"},
		{"foreign owner install folder", "install", false, "owned by an account other than SYSTEM"},
		{"linked config file", "config", true, "is a link"},
		{"foreign owner config file", "config", false, "owned by an account other than SYSTEM"},
		{"linked logs folder", "logs", true, "is a link"},
		{"foreign owner logs folder", "logs", false, "owned by an account other than SYSTEM"},
		{"linked tmp folder", "tmp", true, "is a link"},
		{"foreign owner tmp folder", "tmp", false, "owned by an account other than SYSTEM"},
		{"linked journal file", "journal", true, "is a link"},
		{"foreign owner journal file", "journal", false, "owned by an account other than SYSTEM"},
		{"linked install-state file", "install-state", true, "is a link"},
		{"foreign owner install-state file", "install-state", false, "owned by an account other than SYSTEM"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configPath := setupInstallTest(t)
			dataRoot := filepath.Dir(configPath)
			paths := map[string]string{
				"data":          dataRoot,
				"install":       installDir,
				"config":        configPath,
				"logs":          filepath.Join(dataRoot, "logs"),
				"tmp":           filepath.Join(dataRoot, "tmp"),
				"journal":       filepath.Join(dataRoot, "journal.json"),
				"install-state": installStatePath(),
			}
			target := paths[tc.target]
			switch tc.target {
			case "install":
				if err := os.MkdirAll(installDir, 0o700); err != nil {
					t.Fatal(err)
				}
			case "logs", "tmp":
				if err := os.MkdirAll(target, 0o700); err != nil {
					t.Fatal(err)
				}
			case "journal", "install-state":
				if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			runWindowsCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
				t.Fatalf("install ran a command before refusing: %s %v", name, args)
				return nil, nil
			}
			if tc.link {
				pathIsReparsePoint = func(path string) (bool, error) { return samePath(path, target), nil }
			} else {
				pathOwnerAllowed = func(path string) (bool, error) { return !samePath(path, target), nil }
			}
			err = installPlatform(configPath)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("installPlatform() error = %v, want %q", err, tc.wantErr)
			}
			for name, path := range paths {
				if name == "data" || name == "config" || name == tc.target {
					continue
				}
				if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
					t.Errorf("%s was created before refusing: %v", path, statErr)
				}
			}
			if after, readErr := os.ReadFile(configPath); readErr != nil || string(after) != string(before) {
				t.Errorf("config file changed after refusing: err=%v", readErr)
			}
		})
	}
}

func TestInstallAcceptsSystemOrAdministratorsOwner(t *testing.T) {
	for _, owner := range []string{"SYSTEM", "Administrators"} {
		t.Run(owner, func(t *testing.T) {
			configPath := setupInstallTest(t)
			dataRoot := filepath.Dir(configPath)
			var calls []string
			runWindowsCommand = installTestRunner(&calls, false, false, false, false, "")
			pathOwnerAllowed = func(path string) (bool, error) { return pathInsideAny(path, installDir, dataRoot), nil }
			if err := installPlatform(configPath); err != nil {
				t.Fatalf("installPlatform() with %s owner = %v, want nil", owner, err)
			}
		})
	}
}

func TestInstallRemovesLeftoverOldExecutables(t *testing.T) {
	configPath := setupInstallTest(t)
	if err := os.MkdirAll(installDir, 0o700); err != nil {
		t.Fatal(err)
	}
	leftovers := []string{
		filepath.Join(installDir, "old-0123456789abcdef.exe"),
		filepath.Join(installDir, "old-FEDCBA9876543210.exe"),
	}
	for _, path := range leftovers {
		if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dirNamedOld := filepath.Join(installDir, "old-2222222222222222.exe")
	if err := os.Mkdir(dirNamedOld, 0o700); err != nil {
		t.Fatal(err)
	}
	kept := []string{
		filepath.Join(installDir, "old-xyz.exe"),
		filepath.Join(installDir, "old-0123456789abcde.exe"),
		filepath.Join(installDir, "old-0123456789abcdeg.exe"),
		filepath.Join(installDir, "keep.txt"),
	}
	for _, path := range kept {
		if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var calls []string
	runWindowsCommand = installTestRunner(&calls, false, false, false, false, "")
	if err := installWithContext(context.Background(), configPath); err != nil {
		t.Fatalf("installWithContext() = %v, want nil", err)
	}
	for _, path := range leftovers {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("leftover %q remains after install: %v", filepath.Base(path), err)
		}
	}
	if info, err := os.Stat(dirNamedOld); err != nil || !info.IsDir() {
		t.Errorf("directory named like an old executable was removed: info=%v err=%v", info, err)
	}
	for _, path := range kept {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("unrelated file %q was removed: %v", filepath.Base(path), err)
		}
	}
	if _, err := os.Stat(filepath.Join(installDir, "print-pc.exe")); err != nil {
		t.Errorf("installed executable missing: %v", err)
	}
}

func TestRemoveOldExecutablesSkipsLinksAndNestedFiles(t *testing.T) {
	allowTestProtectedPaths(t)
	root := t.TempDir()
	oldLink := filepath.Join(root, "old-0123456789abcdef.exe")
	oldRegular := filepath.Join(root, "old-1111111111111111.exe")
	nestedDir := filepath.Join(root, "sub")
	if err := os.Mkdir(nestedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(nestedDir, "old-0123456789abcdef.exe")
	for path, content := range map[string]string{
		oldLink:    "link target",
		oldRegular: "old",
		nested:     "nested",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pathIsReparsePoint = func(path string) (bool, error) {
		if samePath(path, oldLink) {
			return true, nil
		}
		return false, nil
	}
	removeOldExecutables(root)
	if _, err := os.Stat(oldLink); err != nil {
		t.Errorf("link named like an old executable was removed: %v", err)
	}
	if _, err := os.Stat(oldRegular); !os.IsNotExist(err) {
		t.Errorf("regular old executable remains: %v", err)
	}
	if _, err := os.Stat(nested); err != nil {
		t.Errorf("nested old executable was touched: %v", err)
	}
}

func TestInstallSucceedsWhenOldExecutableCleanupFails(t *testing.T) {
	configPath := setupInstallTest(t)
	if err := os.MkdirAll(installDir, 0o700); err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(installDir, "old-0123456789abcdef.exe")
	if err := os.WriteFile(leftover, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldRemove := removeOldExecutable
	t.Cleanup(func() { removeOldExecutable = oldRemove })
	removeOldExecutable = func(path string) error {
		return errors.New("file is in use")
	}
	var calls []string
	runWindowsCommand = installTestRunner(&calls, false, false, false, false, "")
	if err := installWithContext(context.Background(), configPath); err != nil {
		t.Fatalf("installWithContext() = %v, want nil", err)
	}
	if _, err := os.Stat(leftover); err != nil {
		t.Errorf("leftover should stay for the next install: %v", err)
	}
	joined := strings.Join(calls, "\n")
	if strings.Contains(joined, "sc.exe stop "+serviceName) || strings.Contains(joined, "sc.exe delete "+serviceName) {
		t.Errorf("install rolled back when only an old file could not be removed: %q", calls)
	}
	if _, err := os.Stat(filepath.Join(installDir, "print-pc.exe")); err != nil {
		t.Errorf("installed executable missing: %v", err)
	}
}

func TestUninstallRefusesLinkedOrForeignDataFolder(t *testing.T) {
	for _, tc := range []struct {
		name    string
		target  string
		link    bool
		wantErr string
	}{
		{"link data folder", "data", true, "is a link"},
		{"foreign owner data folder", "data", false, "owned by an account other than SYSTEM"},
		{"link config file", "config", true, "is a link"},
		{"foreign owner config file", "config", false, "owned by an account other than SYSTEM"},
		{"link logs folder", "logs", true, "is a link"},
		{"foreign owner logs folder", "logs", false, "owned by an account other than SYSTEM"},
		{"link tmp folder", "tmp", true, "is a link"},
		{"foreign owner tmp folder", "tmp", false, "owned by an account other than SYSTEM"},
		{"link journal file", "journal", true, "is a link"},
		{"foreign owner journal file", "journal", false, "owned by an account other than SYSTEM"},
		{"link install-state file", "install-state", true, "is a link"},
		{"foreign owner install-state file", "install-state", false, "owned by an account other than SYSTEM"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configPath := setupInstallTest(t)
			dataRoot := filepath.Dir(configPath)
			statePath := installStatePath()
			if err := os.WriteFile(statePath, []byte("enabled-by-install\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			paths := map[string]string{
				"data":          dataRoot,
				"config":        configPath,
				"logs":          filepath.Join(dataRoot, "logs"),
				"tmp":           filepath.Join(dataRoot, "tmp"),
				"journal":       filepath.Join(dataRoot, "journal.json"),
				"install-state": statePath,
			}
			target := paths[tc.target]
			switch tc.target {
			case "logs", "tmp":
				if err := os.MkdirAll(target, 0o700); err != nil {
					t.Fatal(err)
				}
			case "journal":
				if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			beforeConfig, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			beforeState, err := os.ReadFile(statePath)
			if err != nil {
				t.Fatal(err)
			}
			runWindowsCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
				t.Fatalf("uninstall ran a command before refusing: %s %v", name, args)
				return nil, nil
			}
			if tc.link {
				pathIsReparsePoint = func(path string) (bool, error) { return samePath(path, target), nil }
			} else {
				pathOwnerAllowed = func(path string) (bool, error) { return !samePath(path, target), nil }
			}
			err = uninstallPlatform()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("uninstallPlatform() error = %v, want %q", err, tc.wantErr)
			}
			if after, readErr := os.ReadFile(statePath); readErr != nil || string(after) != string(beforeState) {
				t.Errorf("state file changed before refusing: err=%v", readErr)
			}
			if after, readErr := os.ReadFile(configPath); readErr != nil || string(after) != string(beforeConfig) {
				t.Errorf("config file changed before refusing: err=%v", readErr)
			}
		})
	}
}
