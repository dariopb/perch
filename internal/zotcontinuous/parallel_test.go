package zotcontinuous

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"testing"
	"time"
)

func TestParallelPolicySkipsUnmanagedBusyAndMatchingSnapshots(t *testing.T) {
	yes, no := true, false
	s := Snapshot{Conversation: Conversation{ID: "c", Config: Config{All: map[string]any{"parallel_tools": true}}}}
	// No transport: an unexpected configuration call fails this test.
	for _, tc := range []struct {
		policy *bool
		snap   Snapshot
	}{
		{nil, s}, {&yes, s}, {&yes, Snapshot{Chain: func() *json.RawMessage { v := rawValue(chain{ConversationID: "c"}); return &v }()}},
		{&no, Snapshot{Conversation: Conversation{Config: Config{All: map[string]any{}}}}},
	} {
		c := &Client{parallelTools: tc.policy}
		if err := c.applyParallelTools(context.Background(), tc.snap); err != nil {
			t.Fatal(err)
		}
	}
}
func TestParallelPolicyOptimisticMergeAndConflict(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(map[bool]string{false: "merge", true: "conflict"}[conflict], func(t *testing.T) {
			local, remote := net.Pipe()
			yes := true
			c := &Client{conn: local, conversation: "c", parallelTools: &yes, pending: map[string]chan response{}, frames: make(chan json.RawMessage, 16), done: make(chan struct{})}
			go c.readLoop()
			t.Cleanup(func() { c.Close(); remote.Close(); <-c.done })
			requests := make(chan map[string]any, 1)
			go func() {
				sc := bufio.NewScanner(remote)
				if !sc.Scan() {
					return
				}
				var req map[string]any
				_ = json.Unmarshal(sc.Bytes(), &req)
				requests <- req
				reply := rawValue(map[string]any{"type": "response", "id": req["id"], "success": !conflict, "code": "conflict", "data": map[string]any{}})
				_, _ = remote.Write(append(reply, '\n'))
			}()
			original := map[string]any{"model": "model", "provider": "provider", "reasoning": "high", "instructions": "preserve", "tools": []any{"read", "subagent"}}
			s := Snapshot{Conversation: Conversation{ID: "c", Revision: 17, Config: Config{All: original}}}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := c.applyParallelTools(ctx, s)
			if conflict {
				var p *ProtocolError
				if !errors.As(err, &p) || p.Code != "conflict" {
					t.Fatalf("conflict %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			req := <-requests
			p := req["params"].(map[string]any)
			cfg := p["config"].(map[string]any)
			if req["method"] != "conversation.configure" || p["expected_revision"] != float64(17) || cfg["parallel_tools"] != true || cfg["instructions"] != "preserve" || cfg["reasoning"] != "high" || len(cfg["tools"].([]any)) != 2 {
				t.Fatalf("request %+v", req)
			}
			if _, exists := original["parallel_tools"]; exists {
				t.Fatal("snapshot config mutated")
			}
		})
	}
}
