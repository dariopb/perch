package ahphost

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/dariopb/perch/internal/clienttools"
)

func TestMCPAdapterCancellation(t *testing.T) {
	h, c, session, _ := toolTestHost(t)
	var url string
	h.Do(func() {
		var err error
		url, err = h.ClientToolsEndpointLocked(session)
		if err != nil {
			t.Fatal(err)
		}
	})
	input, write := io.Pipe()
	read, output := io.Pipe()
	defer write.Close()
	defer read.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- clienttools.Run(ctx, "mcp", url, input, output); output.Close() }()
	enc, dec := json.NewEncoder(write), json.NewDecoder(read)
	_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": 42, "method": "tools/call", "params": map[string]any{"name": toolAlias(c.clientID, "weather"), "arguments": map[string]string{"city": "Berlin"}}})
	id := waitClientCall(t, h)
	_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": 42}})
	var response struct {
		ID    int             `json:"id"`
		Error json.RawMessage `json:"error"`
	}
	if err := dec.Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.ID != 42 || len(response.Error) == 0 {
		t.Fatalf("missing cancellation: %+v", response)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		var cleared bool
		h.Do(func() { cleared = h.toolCalls[id] == nil })
		if cleared {
			write.Close()
			<-done
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("cancelled invocation leaked")
}

func TestMCPAdapterAnnouncesCatalogChanges(t *testing.T) {
	h, c, session, _ := toolTestHost(t)
	var url string
	h.Do(func() {
		var err error
		url, err = h.ClientToolsEndpointLocked(session)
		if err != nil {
			t.Fatal(err)
		}
	})
	input, write := io.Pipe()
	read, output := io.Pipe()
	defer write.Close()
	defer read.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() { _ = clienttools.Run(ctx, "mcp", url, input, output); output.Close() }()
	enc, dec := json.NewEncoder(write), json.NewDecoder(read)
	_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": "init", "method": "initialize"})
	var response map[string]any
	if err := dec.Decode(&response); err != nil {
		t.Fatal(err)
	}
	_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	list := func() {
		t.Helper()
		_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": "list", "method": "tools/list"})
		for {
			var reply struct{ ID string }
			if err := dec.Decode(&reply); err != nil {
				t.Fatal(err)
			}
			if reply.ID == "list" {
				return
			}
		}
	}
	var refreshed chan struct{}
	for i := 0; i < 2; i++ {
		var changed struct {
			Method string `json:"method"`
		}
		if err := dec.Decode(&changed); err != nil {
			t.Fatal(err)
		}
		if changed.Method != "notifications/tools/list_changed" {
			t.Fatalf("missing changed event: %+v", changed)
		}
		if i == 0 {
			list()
			h.Do(func() {
				h.DispatchLocked(session, toolAction("session/activeClientRemoved", map[string]any{"clientId": c.clientID}))
			})
			refreshed = make(chan struct{})
			go func() {
				h.WaitClientToolsCatalog(ctx, session)
				close(refreshed)
			}()
		}
	}
	select {
	case <-refreshed:
		t.Fatal("helper polling was mistaken for native tools/list")
	default:
	}
	list()
	select {
	case <-refreshed:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("native tools/list did not release the wait")
	}
}
