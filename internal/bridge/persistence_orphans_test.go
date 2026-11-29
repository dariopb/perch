package bridge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPersistenceStartupOrphansPreserveFailedRestoration(t *testing.T) {
	dir := t.TempDir()
	stores := filepath.Join(dir, "stores")
	keepID, orphanID := strings.Repeat("1", 32), strings.Repeat("2", 32)
	linkID, fileID := strings.Repeat("3", 32), strings.Repeat("4", 32)
	outside := t.TempDir()
	marker := filepath.Join(outside, "keep")
	if err := os.WriteFile(marker, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{keepID, orphanID, "unrelated", strings.Repeat("A", 32), "abcd"} {
		path := filepath.Join(stores, name)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "data"), []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Neither a candidate symlink nor a symlink inside a deleted directory
	// may lead cleanup into data outside the bridge-owned store.
	for _, path := range []string{filepath.Join(stores, linkID), filepath.Join(stores, orphanID, "outside")} {
		if err := os.Symlink(outside, path); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(stores, fileID), []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	r := sessionRegistry{Version: 1, Sessions: []sessionRecord{{ID: "failed", CWD: filepath.Join(dir, "missing-cwd"), CreatedAt: "now", StorageID: keepID}}}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sessions.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	b, _ := persistenceBridge(t, dir)
	if n, err := b.RestoreSessions(); n != 0 || err == nil {
		t.Fatalf("restore: %d %v", n, err)
	}
	if _, err := os.Lstat(filepath.Join(stores, orphanID)); !os.IsNotExist(err) {
		t.Fatalf("orphan survived startup: %v", err)
	}
	for _, path := range []string{filepath.Join(stores, keepID, "data"), filepath.Join(stores, linkID), filepath.Join(stores, fileID), filepath.Join(stores, "unrelated", "data"), filepath.Join(stores, strings.Repeat("A", 32), "data"), filepath.Join(stores, "abcd", "data"), marker} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("cleanup removed protected data %s: %v", path, err)
		}
	}
	if got := registryForTest(t, dir); len(got.Sessions) != 1 || got.Sessions[0] != r.Sessions[0] {
		t.Fatalf("failed restoration changed registry: %+v", got)
	}
	// The registry is loaded only once; retrying restoration must not rescan
	// stores that could now belong to an in-progress owned startup.
	if err := os.Mkdir(filepath.Join(stores, orphanID), 0700); err != nil {
		t.Fatal(err)
	}
	b.RestoreSessions()
	if _, err := os.Stat(filepath.Join(stores, orphanID)); err != nil {
		t.Fatalf("retry rescanned stores: %v", err)
	}
}

func TestPersistenceStartupOrphansRequireValidRegistry(t *testing.T) {
	for _, registry := range []string{
		`not json`,
		`{"version":2,"sessions":[]}`,
		`{"version":1,"sessions":[{"id":"bad","cwd":"/tmp","createdAt":"now","storageId":"../outside"}]}`,
	} {
		t.Run(registry, func(t *testing.T) {
			dir := t.TempDir()
			orphan := filepath.Join(dir, "stores", strings.Repeat("5", 32))
			if err := os.MkdirAll(orphan, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "sessions.json"), []byte(registry), 0600); err != nil {
				t.Fatal(err)
			}
			b, _ := persistenceBridge(t, dir)
			if _, err := b.RestoreSessions(); err == nil {
				t.Fatal("invalid registry accepted")
			}
			if _, err := os.Stat(orphan); err != nil {
				t.Fatalf("invalid registry caused deletion: %v", err)
			}
		})
	}
}

func TestPersistenceStartupOrphansWithoutRegistry(t *testing.T) {
	dir := t.TempDir()
	orphan := filepath.Join(dir, "stores", strings.Repeat("6", 32))
	if err := os.MkdirAll(orphan, 0700); err != nil {
		t.Fatal(err)
	}
	b, _ := persistenceBridge(t, dir)
	if n, err := b.RestoreSessions(); n != 0 || err != nil {
		t.Fatalf("restore empty registry: %d %v", n, err)
	}
	if _, err := os.Lstat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan survived empty registry: %v", err)
	}
}
