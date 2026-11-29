package bridge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func persistenceBridge(t *testing.T, dir string) (*Bridge, *ahphost.Host) {
	t.Helper()
	h := ahphost.New(ahphost.Options{}, nil)
	b := New(h, Options{SessionsDir: dir, DefaultCWD: t.TempDir(), Zot: zotrpc.Options{Binary: "/does-not-exist/zot"}})
	t.Cleanup(b.Shutdown)
	return b, h
}

func registryForTest(t *testing.T, dir string) sessionRegistry {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var r sessionRegistry
	if err = json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestPersistenceRestoreIdentitiesAndFailedCWD(t *testing.T) {
	dir := t.TempDir()
	b, h := persistenceBridge(t, dir)
	cwd := b.opts.DefaultCWD
	uri := ahphost.SessionURI("stable")
	h.Do(func() {
		if err := b.CreateSession(ahptypes.CreateSessionParams{Channel: uri}); err != nil {
			t.Fatal(err)
		}
		s := b.sessions[uri]
		s.conversation = "saved-conversation"
		h.DispatchLocked(uri, act(&ahptypes.SessionTitleChangedAction{Title: "Saved title"}))
		b.publishLocked(s)
	})
	original := registryForTest(t, dir).Sessions[0]
	b.Shutdown()
	for _, path := range []string{dir, filepath.Join(dir, "stores"), filepath.Join(dir, "sessions.json")} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		want := os.FileMode(0700)
		if !fi.IsDir() {
			want = 0600
		}
		if fi.Mode().Perm() != want {
			t.Fatalf("%s mode %o", path, fi.Mode().Perm())
		}
	}
	// Missing cwd reports a clear recoverable error and does not erase metadata.
	if err := os.RemoveAll(cwd); err != nil {
		t.Fatal(err)
	}
	restored, _ := persistenceBridge(t, dir)
	n, err := restored.RestoreSessions()
	if n != 0 || err == nil || !strings.Contains(err.Error(), "stable") {
		t.Fatalf("restore: %d %v", n, err)
	}
	if got := registryForTest(t, dir).Sessions[0]; got != original {
		t.Fatalf("failed restore changed registry: %+v", got)
	}
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	n, err = restored.RestoreSessions()
	if n != 1 || err != nil {
		t.Fatalf("retry: %d %v", n, err)
	}
	m, ok := restored.ManagementSession("stable")
	if !ok || m.Title != original.Title || m.CreatedAt != original.CreatedAt || m.CWD != original.CWD {
		t.Fatalf("identity: %+v", m)
	}
	restored.host.Do(func() {
		s := restored.sessions[uri]
		if s.conversation != original.ConversationID || filepath.Base(s.store) != original.StorageID {
			t.Fatal("conversation/store identity lost")
		}
	})
	if n, err = restored.RestoreSessions(); n != 0 || err != nil {
		t.Fatalf("idempotence: %d %v", n, err)
	}
}

func TestPersistenceDisposalRegistryFailureHasNoSideEffects(t *testing.T) {
	dir := t.TempDir()
	b, h := persistenceBridge(t, dir)
	uri := ahphost.SessionURI("keep")
	h.Do(func() {
		if err := b.CreateSession(ahptypes.CreateSessionParams{Channel: uri}); err != nil {
			t.Fatal(err)
		}
	})
	b.starts.Wait()
	var store string
	h.Do(func() { store = b.sessions[uri].store })
	if err := os.MkdirAll(store, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(store, "marker")
	if err := os.WriteFile(marker, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	// Rename over a directory fails even when tests run as root.
	path := filepath.Join(dir, "sessions.json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	h.Do(func() {
		if err := b.DisposeSession(uri, false); err == nil {
			t.Fatal("expected registry failure")
		}
		if b.sessions[uri] == nil || b.sessions[uri].disposed {
			t.Fatal("failure disposed session")
		}
	})
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("failure deleted store:", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	h.Do(func() {
		if err := b.DisposeSession(uri, false); err != nil {
			t.Fatal(err)
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := os.Stat(store)
		if os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("store not cleaned up")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(registryForTest(t, dir).Sessions) != 0 {
		t.Fatal("registry not removed")
	}
}

func TestPersistenceRejectsUnsafeStoreAndPreservesRegistry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sessions.json")
	data := []byte(`{"version":1,"sessions":[{"id":"bad","cwd":"/tmp","createdAt":"now","storageId":"../outside"}]}`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	b, _ := persistenceBridge(t, dir)
	if _, err := b.RestoreSessions(); err == nil {
		t.Fatal("unsafe registry accepted")
	}
	got, _ := os.ReadFile(path)
	if string(got) != string(data) {
		t.Fatal("registry erased")
	}
}

func TestPersistenceDisabledForExternalAndLegacy(t *testing.T) {
	for _, opts := range []Options{{Endpoint: "/external"}, {LegacyRPC: true}} {
		opts.SessionsDir = filepath.Join(t.TempDir(), "unused")
		b := &Bridge{opts: opts}
		if n, err := b.RestoreSessions(); n != 0 || err != nil {
			t.Fatalf("restore %d %v", n, err)
		}
		if _, err := os.Stat(opts.SessionsDir); !os.IsNotExist(err) {
			t.Fatal("created persistence for nonmanaged session")
		}
	}
}
