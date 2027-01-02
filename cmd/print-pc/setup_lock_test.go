package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"path/filepath"
	"testing"
)

func uniqueSetupLockName(t *testing.T) string {
	t.Helper()
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	return "OpenPrintRoomSetupTest-" + hex.EncodeToString(raw[:])
}

func TestSetupLockRefusesSecondInstance(t *testing.T) {
	name := uniqueSetupLockName(t)
	release, err := acquireSetupLock(name)
	if err != nil {
		t.Fatalf("first acquireSetupLock() = %v", err)
	}
	secondRelease, secondErr := acquireSetupLock(name)
	if secondErr == nil {
		secondRelease()
		release()
		t.Fatal("second acquireSetupLock() succeeded while the first was held")
	}
	if !errors.Is(secondErr, errSetupAlreadyOpen) {
		release()
		t.Fatalf("second acquireSetupLock() = %v, want errSetupAlreadyOpen", secondErr)
	}
	if !errors.Is(errSetupAlreadyOpen, errSetupAlreadyOpen) || secondErr.Error() != errSetupAlreadyOpen.Error() {
		t.Fatalf("second error text = %q, want %q", secondErr.Error(), errSetupAlreadyOpen.Error())
	}
	release()
	release()
	thirdRelease, err := acquireSetupLock(name)
	if err != nil {
		t.Fatalf("acquireSetupLock() after release = %v", err)
	}
	thirdRelease()
}

func TestSetupRunPageRefusesSecondInstance(t *testing.T) {
	name := uniqueSetupLockName(t)
	release, err := acquireSetupLock(name)
	if err != nil {
		t.Fatalf("first acquireSetupLock() = %v", err)
	}
	defer release()
	system := &setupFakeSystem{}
	browserCalled := false
	handoverRoot := t.TempDir()
	err = runSetupPage(context.Background(), setupRunOptions{
		system:       system,
		configPath:   filepath.Join(t.TempDir(), "Open Print Room", "print-pc.json"),
		lockName:     name,
		handoverRoot: handoverRoot,
		openBrowser: func(path string) error {
			browserCalled = true
			return nil
		},
	})
	if !errors.Is(err, errSetupAlreadyOpen) {
		t.Fatalf("runSetupPage() with the lock held = %v, want errSetupAlreadyOpen", err)
	}
	if browserCalled {
		t.Fatal("second setup run opened a browser")
	}
	if system.existingCalls != 0 || system.listCalls != 0 || len(system.configs()) != 0 || system.installCalls != 0 {
		t.Fatalf("second setup run touched state: existing=%d list=%d config=%d install=%d", system.existingCalls, system.listCalls, len(system.configs()), system.installCalls)
	}
	entries, readErr := filepath.Glob(filepath.Join(handoverRoot, "*"))
	if readErr != nil || len(entries) != 0 {
		t.Fatalf("second setup run left handover files: %v %v", entries, readErr)
	}
}
