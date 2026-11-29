//go:build unix

package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSessionDirectoryLock(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")
	release, err := lockSessions(dir)
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()

	if secondRelease, err := lockSessions(dir); err == nil {
		secondRelease()
		t.Fatal("second lock on the same sessions directory succeeded")
	} else if !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("second lock failed for an unexpected reason: %v", err)
	}

	release()
	release = nil
	reacquiredRelease, err := lockSessions(dir)
	if err != nil {
		t.Fatalf("reacquire after release: %v", err)
	}
	defer reacquiredRelease()
}
