//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func protectedTestRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := applyACL(context.Background(), root, true); err != nil {
		t.Fatal(err)
	}
	return root
}

func writeRunAppConfig(t *testing.T, dir, tempDir, journalPath string) string {
	t.Helper()
	m := validConfigMap()
	m["temp_dir"] = tempDir
	if journalPath != "" {
		m["journal_path"] = journalPath
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "print-pc.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func overrideExecutablePath(t *testing.T, root string) {
	t.Helper()
	oldArgs := os.Args
	os.Args = append([]string(nil), os.Args...)
	os.Args[0] = filepath.Join(root, "print-pc.exe")
	t.Cleanup(func() { os.Args = oldArgs })
}

func TestRunAppRefusesExistingPermissiveDirectory(t *testing.T) {
	root := protectedTestRoot(t)
	overrideExecutablePath(t, root)
	tmpDir := filepath.Join(root, "tmp")
	if err := os.Mkdir(tmpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	setOwner(t, tmpDir, "*S-1-5-32-544")
	runICACLS(t, tmpDir, "/grant", "*S-1-5-32-545:(W)")
	configPath := writeRunAppConfig(t, root, tmpDir, filepath.Join(root, "journal.json"))
	setOwner(t, configPath, "*S-1-5-32-544")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := runApp(ctx, configPath)
	if err == nil {
		t.Fatalf("runApp(existing permissive temp) = nil, want refusal")
	}
	fix := fixCommand(t, err)
	for _, want := range []string{tmpDir, "/reset", "/inheritance:r", "*S-1-5-18", "*S-1-5-32-544"} {
		if !strings.Contains(fix, want) {
			t.Errorf("refusal repair command %q does not contain %q", fix, want)
		}
	}
	if _, statErr := os.Stat(filepath.Join(root, "logs")); !os.IsNotExist(statErr) {
		t.Fatalf("startup created logs folder after refusal: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(root, "journal.json")); !os.IsNotExist(statErr) {
		t.Fatalf("startup created journal after refusal: %v", statErr)
	}
	if listing := icaclsListing(tmpDir); !strings.Contains(listing, "BUILTIN\\Users:") {
		t.Fatalf("refusal silently changed the existing DACL:\n%s", listing)
	}
}

func TestRunAppRefusesExistingPermissiveJournal(t *testing.T) {
	root := protectedTestRoot(t)
	overrideExecutablePath(t, root)
	tmpDir := filepath.Join(root, "tmp")
	journalPath := filepath.Join(root, "journal.json")
	if err := os.WriteFile(journalPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	setOwner(t, journalPath, "*S-1-5-32-544")
	runICACLS(t, journalPath, "/grant", "*S-1-5-32-545:(W)")
	configPath := writeRunAppConfig(t, root, tmpDir, journalPath)
	setOwner(t, configPath, "*S-1-5-32-544")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := runApp(ctx, configPath)
	if err == nil {
		t.Fatalf("runApp(existing permissive journal) = nil, want refusal")
	}
	fix := fixCommand(t, err)
	if !strings.Contains(fix, journalPath) {
		t.Errorf("refusal repair command %q does not name journal %q", fix, journalPath)
	}
	if _, statErr := os.Stat(tmpDir); !os.IsNotExist(statErr) {
		t.Fatalf("startup created temp folder after journal refusal: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(root, "logs")); !os.IsNotExist(statErr) {
		t.Fatalf("startup created logs folder after journal refusal: %v", statErr)
	}
	if listing := icaclsListing(journalPath); !strings.Contains(listing, "BUILTIN\\Users:") {
		t.Fatalf("refusal silently changed the journal DACL:\n%s", listing)
	}
}

func TestRunAppCreatesMissingProtectedDirectoriesLocked(t *testing.T) {
	root := protectedTestRoot(t)
	overrideExecutablePath(t, root)
	tmpDir := filepath.Join(root, "tmp")
	stateDir := filepath.Join(root, "state")
	journalPath := filepath.Join(stateDir, "journal.json")
	configPath := writeRunAppConfig(t, root, tmpDir, journalPath)
	setOwner(t, configPath, "*S-1-5-32-544")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := runApp(ctx, configPath); err != nil {
		t.Fatalf("runApp(missing protected directories) = %v, want nil", err)
	}
	for _, dir := range []string{tmpDir, stateDir, filepath.Join(root, "logs")} {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			t.Fatalf("protected directory %q not created: info=%v err=%v", dir, info, err)
		}
		if err := CheckTokenFileACL(dir); err != nil {
			t.Fatalf("created protected directory %q ACL = %v\n%s", dir, err, icaclsListing(dir))
		}
		assertOnlySystemAndAdministrators(t, dir)
	}
}

func TestRunAppDoesNotLogWhenSecuringMissingDirectoryFails(t *testing.T) {
	root := protectedTestRoot(t)
	overrideExecutablePath(t, root)
	tmpDir := filepath.Join(root, "tmp")
	configPath := writeRunAppConfig(t, root, tmpDir, filepath.Join(root, "journal.json"))
	setOwner(t, configPath, "*S-1-5-32-544")

	oldRunner := runWindowsCommand
	t.Cleanup(func() { runWindowsCommand = oldRunner })
	runWindowsCommand = func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("icacls failed")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := runApp(ctx, configPath); err == nil {
		t.Fatal("runApp(ACL failure) = nil, want error")
	}
	if _, statErr := os.Stat(filepath.Join(root, "logs")); !os.IsNotExist(statErr) {
		t.Fatalf("startup created logs folder before securing directories: %v", statErr)
	}
}
