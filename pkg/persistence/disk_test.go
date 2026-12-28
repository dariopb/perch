//go:build unix

package persistence

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/config"
	"github.com/dariopb/perch/pkg/model"
)

// A deterministic request cancellation after temp write/sync/close exercises
// rollback and cleanup at the last pre-rename context check, without OS mocks.
type lateContext struct {
	context.Context
	checks int
	at     int
	hook   func()
}

func (c *lateContext) Err() error {
	c.checks++
	if c.checks == c.at {
		if c.hook != nil {
			c.hook()
		}
		return context.Canceled
	}
	return nil
}

func TestLateCancellationLeavesOldDiskAndMemory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	o := initialOptions()
	o.Hosts[0].Token = "original-secret"
	f := newFile(t, path, o)
	must(t, f.Save(ctx))
	oldData := readFile(t, path)
	oldFingerprint := f.fingerprint
	oldHost := firstHost(t, f)
	h := oldHost
	h.Label = "must not commit"
	c := &lateContext{Context: ctx, at: 4, hook: func() {
		entries, err := os.ReadDir(filepath.Dir(path))
		must(t, err)
		if len(entries) != 2 {
			t.Fatal("expected completed temporary file before cancellation")
		}
	}}
	if err := f.Registry().SaveHost(c, h, "replacement-secret"); err != context.Canceled {
		t.Fatalf("late cancellation: %v", err)
	}
	if !bytes.Equal(oldData, readFile(t, path)) || !oldFingerprint.equal(f.fingerprint) || firstHost(t, f) != oldHost {
		t.Fatal("failed transaction changed committed state")
	}
	secret, err := f.Secrets().Get(ctx, "one")
	must(t, err)
	if secret != "original-secret" {
		t.Fatal("failed transaction changed credential")
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	must(t, err)
	if len(entries) != 1 {
		t.Fatal("temporary file leaked after cancellation")
	}
	// Rollback must leave the fingerprint usable for the next transaction.
	must(t, f.Registry().SaveHost(ctx, h, "replacement-secret"))
}

func TestFingerprintChecksContentWithUnchangedMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	f := newFile(t, path, config.Defaults())
	must(t, f.Save(ctx))
	info, err := os.Stat(path)
	must(t, err)
	data := readFile(t, path)
	modified := bytes.Replace(data, []byte("system"), []byte("edited"), 1)
	if bytes.Equal(data, modified) || len(data) != len(modified) {
		t.Fatal("invalid test setup")
	}
	must(t, os.WriteFile(path, modified, 0600))
	must(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
	assertFailure(t, f.Save(ctx))
	if !bytes.Equal(modified, readFile(t, path)) {
		t.Fatal("hash conflict overwrote external edit")
	}
}

func TestRealDiskWriteFailureKeepsCommittedState(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory write permissions")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	f := newFile(t, path, initialOptions())
	must(t, f.Save(ctx))
	before := readFile(t, path)
	old := firstHost(t, f)
	must(t, os.Chmod(dir, 0500))
	defer os.Chmod(dir, 0700)
	h := old
	h.Label = "uncommitted"
	assertFailure(t, f.Registry().SaveHost(ctx, h, "uncommitted-secret"))
	if firstHost(t, f) != old || !bytes.Equal(before, readFile(t, path)) {
		t.Fatal("disk failure changed state")
	}
	must(t, os.Chmod(dir, 0700))
	must(t, f.Registry().SaveHost(ctx, h, "committed-secret"))
}

func TestSpecialFilesAndLimits(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	must(t, syscall.Mkfifo(fifo, 0600))
	finished := make(chan error, 1)
	go func() { _, err := New(fifo, config.Defaults()); finished <- err }()
	select {
	case err := <-finished:
		assertFailure(t, err)
	case <-time.After(time.Second):
		t.Fatal("opening FIFO blocked")
	}
	path := filepath.Join(dir, "oversize")
	must(t, os.WriteFile(path, bytes.Repeat([]byte("x"), maxFileSize+1), 0600))
	_, err := New(path, config.Defaults())
	assertFailure(t, err)
	f := newFile(t, filepath.Join(dir, "config.yaml"), config.Defaults())
	must(t, f.Save(ctx))
	before := readFile(t, f.path)
	// Each credential is individually valid, but the complete YAML must remain
	// within the loader's limit; an oversized transaction cannot publish.
	for i := 0; i < 15; i++ {
		h := model.Host{ID: string(rune('a' + i)), Endpoint: "wss://example.test", Enabled: true}
		must(t, f.Registry().SaveHost(ctx, h, strings.Repeat("s", 64<<10)))
	}
	before = readFile(t, f.path)
	assertFailure(t, f.Registry().SaveHost(ctx, model.Host{ID: "oversize", Endpoint: "wss://example.test"}, strings.Repeat("s", 64<<10)))
	hosts, err := f.Registry().List(ctx)
	must(t, err)
	if len(hosts) != 15 || !bytes.Equal(before, readFile(t, f.path)) {
		t.Fatal("oversized transaction published")
	}
}
