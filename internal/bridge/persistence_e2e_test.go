package bridge_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/dariopb/zot-ahp/internal/bridge"
)

func TestDurableManagedStartupShutdownAndDispose(t *testing.T) {
	// Durable paths need not fit a Unix socket: the client uses a separate,
	// temporary runtime directory for its socket.
	dir := filepath.Join(t.TempDir(), "durable-session-data-with-a-long-path-independent-of-the-runtime-socket-directory")
	e, commands := continuousEnv(t, bridge.Options{SessionsDir: dir})
	c := e.connect("durable", true)
	c.newSession("durable", e.workdir)
	endpoint, conversation := attachment(t, commands)
	data, err := os.ReadFile(filepath.Join(dir, "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var registry struct {
		Sessions []struct{ ID, Title, CWD, CreatedAt, StorageID, ConversationID string }
	}
	if err = json.Unmarshal(data, &registry); err != nil {
		t.Fatal(err)
	}
	if len(registry.Sessions) != 1 {
		t.Fatalf("registry: %s", data)
	}
	r := registry.Sessions[0]
	if r.ID != "durable" || r.CWD != e.workdir || r.CreatedAt == "" || r.ConversationID != conversation {
		t.Fatalf("saved startup identity: %+v", r)
	}
	store := filepath.Join(dir, "stores", r.StorageID)
	runtimeDir := filepath.Dir(endpoint)
	if runtimeDir == store {
		t.Fatalf("socket must not live in durable store: %s", endpoint)
	}
	if _, err := os.Stat(endpoint); err != nil {
		t.Fatalf("runtime socket missing: %v", err)
	}
	durableFile := filepath.Join(store, "fake-continuous.json")
	assertDurableFile := func() {
		t.Helper()
		data, err := os.ReadFile(durableFile)
		if err != nil {
			t.Fatalf("durable host file missing: %v", err)
		}
		var saved struct {
			Conversations map[string]json.RawMessage `json:"conversations"`
		}
		if err := json.Unmarshal(data, &saved); err != nil || saved.Conversations[conversation] == nil {
			t.Fatalf("durable host conversation missing: %s (%v)", data, err)
		}
	}
	assertDurableFile()
	e.bridge.Shutdown()
	assertDurableFile()
	if _, err := os.Lstat(runtimeDir); !os.IsNotExist(err) {
		t.Fatalf("shutdown left ephemeral runtime directory: %v", err)
	}
	if !e.bridge.StopManagementSession("durable") {
		t.Fatal("explicit disposal failed")
	}
	// Even disposal after hosts have stopped is tracked by the next Shutdown.
	e.bridge.Shutdown()
	if _, err := os.Lstat(store); !os.IsNotExist(err) {
		t.Fatalf("orderly shutdown did not complete durable store deletion: %v", err)
	}
	data, err = os.ReadFile(filepath.Join(dir, "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &registry); err != nil {
		t.Fatal(err)
	}
	if len(registry.Sessions) != 0 {
		t.Fatal("disposal kept registry entry")
	}
}
