package bridge

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type cleanupClient struct {
	agentClient
	done chan struct{}
}

func (c *cleanupClient) Done() <-chan struct{} { return c.done }

func TestPersistenceShutdownWaitsForDisposedStoreCleanup(t *testing.T) {
	b, h := persistenceBridge(t, t.TempDir())
	uri := ahphost.SessionURI("delete-before-shutdown")
	h.Do(func() {
		if err := b.CreateSession(ahptypes.CreateSessionParams{Channel: uri}); err != nil {
			t.Fatal(err)
		}
	})
	b.starts.Wait()
	var s *session
	h.Do(func() { s = b.sessions[uri] })
	if err := os.MkdirAll(s.store, 0700); err != nil {
		t.Fatal(err)
	}
	// Simulate a cancelled Open that has yet to return a client. Disposal
	// drops the session from b.sessions, but Shutdown must still wait for it.
	s.starts.Add(1)
	c := &cleanupClient{done: make(chan struct{})}
	h.Do(func() {
		s.clients = append(s.clients, c)
		if err := b.DisposeSession(uri, false); err != nil {
			t.Fatal(err)
		}
	})
	if len(registryForTest(t, b.opts.SessionsDir).Sessions) != 0 {
		t.Fatal("disposal did not commit registry removal")
	}
	stopped := make(chan struct{})
	go func() { b.Shutdown(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("Shutdown ignored pending store cleanup")
	case <-time.After(20 * time.Millisecond):
	}
	s.starts.Done()
	select {
	case <-stopped:
		t.Fatal("Shutdown ignored pending process exit")
	case <-time.After(20 * time.Millisecond):
	}
	close(c.done)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not complete after process exit")
	}
	if _, err := os.Lstat(s.store); !os.IsNotExist(err) {
		t.Fatalf("Shutdown returned before store deletion: %v", err)
	}
}

func TestPersistenceCleanupWaitsForStartupAndProcessDone(t *testing.T) {
	b, h := persistenceBridge(t, t.TempDir())
	store := filepath.Join(b.opts.SessionsDir, "stores", "test-owned")
	s := &session{store: store, disposed: true}
	s.starts.Add(1)
	cleaned := make(chan struct{})
	go func() { b.cleanupStore(s); close(cleaned) }()
	// Simulate Open creating a store after cancellation; cleanup must not have
	// finished before this write, or startup could resurrect a deleted store.
	select {
	case <-cleaned:
		t.Fatal("cleanup ignored startup")
	case <-time.After(20 * time.Millisecond):
	}
	if err := os.MkdirAll(store, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(store, "late-startup")
	if err := os.WriteFile(marker, []byte("late"), 0600); err != nil {
		t.Fatal(err)
	}
	c := &cleanupClient{done: make(chan struct{})}
	h.Do(func() { s.clients = append(s.clients, c) })
	s.starts.Done()
	select {
	case <-cleaned:
		t.Fatal("cleanup ignored process Done")
	case <-time.After(20 * time.Millisecond):
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("deleted before process stopped:", err)
	}
	close(c.done)
	select {
	case <-cleaned:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not finish")
	}
	if _, err := os.Stat(store); !os.IsNotExist(err) {
		t.Fatalf("store remains: %v", err)
	}
}
