package zotcontinuous

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

func TestInferenceConfigurationAtomicMergeConflictAndBusy(t *testing.T) {
	for _, mode := range []string{"success", "conflict", "busy", "queue", "malformed"} {
		t.Run(mode, func(t *testing.T) {
			local, remote := net.Pipe()
			c := &Client{conn: local, conversation: "c", pending: map[string]chan response{}, frames: make(chan json.RawMessage, 16), done: make(chan struct{})}
			go c.readLoop()
			t.Cleanup(func() { c.Close(); remote.Close(); <-c.done })
			requests := make(chan map[string]any, 2)
			go func() {
				scanner := bufio.NewScanner(remote)
				for scanner.Scan() {
					var req map[string]any
					if json.Unmarshal(scanner.Bytes(), &req) != nil {
						return
					}
					requests <- req
					var data any
					success, code := true, ""
					switch req["method"] {
					case "conversation.snapshot":
						s := map[string]any{"revision": 99, "conversation": map[string]any{"id": "c", "revision": 17, "config": map[string]any{"provider": "old-provider", "model": "old-model", "reasoning": "medium", "parallel_tools": true, "instructions": "preserved", "tools": []string{"read", "subagent"}}}}
						if mode == "busy" {
							s["chain"] = chain{ConversationID: "c", RunID: "r"}
						}
						if mode == "queue" {
							s["queue"] = []any{map[string]any{"id": "queued"}}
						}
						data = s
					case "conversation.configure":
						if mode == "conflict" {
							success = false
							code = "conflict"
						}
						params := req["params"].(map[string]any)
						data = map[string]any{"id": "c", "revision": 18, "config": params["config"]}
						if mode == "malformed" {
							data = map[string]any{"id": "foreign"}
						}
					default:
						return
					}
					reply := rawValue(map[string]any{"type": "response", "id": req["id"], "success": success, "code": code, "data": data})
					if _, err := remote.Write(append(reply, '\n')); err != nil {
						return
					}
				}
			}()
			model, provider, reason := "new-model", "new-provider", "off"
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			state, err := c.ConfigureInference(ctx, zotrpc.InferenceConfig{Model: &model, Provider: &provider, Reasoning: &reason})
			snapshot := <-requests
			if snapshot["method"] != "conversation.snapshot" {
				t.Fatal("no authoritative snapshot")
			}
			if mode == "busy" || mode == "queue" {
				if !errors.Is(err, ErrConversationBusy) {
					t.Fatalf("busy %v", err)
				}
				if len(requests) != 0 {
					t.Fatal("configured active conversation")
				}
				return
			}
			write := <-requests
			if write["method"] != "conversation.configure" {
				t.Fatal("configuration sent a prompt")
			}
			params := write["params"].(map[string]any)
			cfg := params["config"].(map[string]any)
			if params["expected_revision"] != float64(17) || cfg["model"] != "new-model" || cfg["provider"] != "new-provider" || cfg["reasoning"] != "" || cfg["parallel_tools"] != true || cfg["instructions"] != "preserved" || len(cfg["tools"].([]any)) != 2 {
				t.Fatalf("non-atomic/lossy merge %+v", params)
			}
			switch mode {
			case "success":
				if err != nil || state.Model != "new-model" || state.Provider != "new-provider" || state.Reasoning != "" || state.Revision != 18 {
					t.Fatalf("state %+v %v", state, err)
				}
			case "conflict":
				var p *ProtocolError
				if !errors.As(err, &p) || p.Code != "conflict" {
					t.Fatalf("conflict %v", err)
				}
			case "malformed":
				if err == nil {
					t.Fatal("malformed response accepted")
				}
			}
			if len(requests) != 0 {
				t.Fatal("conflict retried or extra command emitted")
			}
		})
	}
}
