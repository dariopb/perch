package ahphost

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/clienttools"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func toolTestHost(t *testing.T) (*Host, *Conn, string, string) {
	t.Helper()
	h := New(Options{Logf: t.Logf}, nil)
	h.SetBackend(&validationBackend{})
	session, chat := SessionURI("tools"), ChatURI("tools")
	h.CreateSessionLocked(session, &ahptypes.SessionState{Chats: []ahptypes.ChatSummary{{Resource: chat}}})
	h.CreateChatLocked(chat, &ahptypes.ChatState{})
	h.DispatchLocked(chat, toolAction("chat/turnStarted", map[string]any{"turnId": "turn", "startedAt": "2026-12-26T16:12:42Z", "message": map[string]any{"text": "test", "origin": map[string]any{"kind": "user"}}}))
	c := &Conn{host: h, clientID: "executor", closed: make(chan struct{}), out: make(chan []byte, 100), subs: map[URI]struct{}{session: {}}}
	h.conns[c] = struct{}{}
	h.dispatchClientActionLocked(c, ahptypes.DispatchActionParams{Channel: session, Action: toolAction("session/activeClientSet", map[string]any{"activeClient": map[string]any{"clientId": "executor", "tools": []any{map[string]any{"name": "weather", "description": "Get weather", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]string{"type": "string"}}, "required": []string{"city"}}}}}})})
	t.Cleanup(func() { h.Do(func() { h.CloseClientToolsLocked("") }) })
	return h, c, session, chat
}
func waitClientCall(t *testing.T, h *Host) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var id string
		h.Do(func() {
			for key := range h.toolCalls {
				id = key
			}
		})
		if id != "" {
			return id
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("no client execution")
	return ""
}
func completeClientCall(h *Host, c *Conn, chat, id string) {
	h.Do(func() {
		h.dispatchClientActionLocked(c, ahptypes.DispatchActionParams{Channel: chat, Action: toolAction("chat/toolCallComplete", map[string]any{"turnId": "turn", "toolCallId": id, "result": map[string]any{"success": true, "pastTenseMessage": "Fetched weather", "content": []any{map[string]string{"type": "text", "text": "sunny"}}, "structuredContent": map[string]any{"temperature": 21}}})})
	})
}

func TestClientToolBrokerOwnershipAndResult(t *testing.T) {
	h, c, session, chat := toolTestHost(t)
	done := make(chan ahptypes.ToolCallResult, 1)
	go func() {
		res, err := h.callClientTool(context.Background(), session, toolAlias(c.clientID, "weather"), json.RawMessage(`{"city":"Berlin"}`))
		if err != nil {
			t.Error(err)
		}
		done <- res
	}()
	id := waitClientCall(t, h)
	h.Do(func() {
		if len(h.sessions[session].InputNeeded) != 1 {
			t.Error("execution not mirrored to session")
		}
		intruder := &Conn{clientID: "other"}
		h.dispatchClientActionLocked(intruder, ahptypes.DispatchActionParams{Channel: chat, Action: toolAction("chat/toolCallComplete", map[string]any{"turnId": "turn", "toolCallId": id, "result": map[string]any{"success": true, "pastTenseMessage": "spoof"}})})
		if h.toolCalls[id] == nil {
			t.Error("wrong client settled tool")
		}
	})
	completeClientCall(h, c, chat, id)
	select {
	case res := <-done:
		if !res.Success || len(res.Content) != 1 || len(res.StructuredContent) != 1 {
			t.Fatalf("lost result: %+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("result did not reach caller")
	}
	h.Do(func() {
		if len(h.sessions[session].InputNeeded) != 0 || len(h.toolCalls) != 0 {
			t.Error("pending execution leaked")
		}
	})
}
func TestClientToolCancellationAndWithdrawal(t *testing.T) {
	for _, kind := range []string{"timeout", "removed", "turn-ended", "replacement", "dispose"} {
		t.Run(kind, func(t *testing.T) {
			h, c, session, chat := toolTestHost(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan bool, 1)
			go func() {
				res, err := h.callClientTool(ctx, session, toolAlias(c.clientID, "weather"), nil)
				done <- err != nil || !res.Success
			}()
			id := waitClientCall(t, h)
			h.Do(func() {
				switch kind {
				case "timeout":
					cancel()
				case "removed":
					h.DispatchLocked(session, toolAction("session/activeClientRemoved", map[string]any{"clientId": c.clientID}))
				case "replacement":
					h.DispatchLocked(session, toolAction("session/activeClientSet", map[string]any{"activeClient": map[string]any{"clientId": c.clientID, "tools": []any{}}}))
				case "turn-ended":
					h.DispatchLocked(chat, toolAction("chat/turnComplete", map[string]any{"turnId": "turn", "duration": 1}))
				case "dispose":
					h.DeleteChannelLocked(session)
				}
			})
			select {
			case failed := <-done:
				if !failed {
					t.Error("call succeeded after cancellation")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("call hung")
			}
			h.Do(func() {
				if h.toolCalls[id] != nil {
					t.Error("pending call leaked")
				}
			})
		})
	}
}

func TestAgentAdaptersExecuteRegisteredTools(t *testing.T) {
	for _, mode := range []string{"zot", "mcp"} {
		t.Run(mode, func(t *testing.T) {
			h, c, session, chat := toolTestHost(t)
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
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			finished := make(chan error, 1)
			go func() { finished <- clienttools.Run(ctx, mode, url, input, output); output.Close() }()
			defer write.Close()
			defer read.Close()
			enc, dec := json.NewEncoder(write), json.NewDecoder(read)
			if mode == "zot" {
				var hello map[string]any
				if err := dec.Decode(&hello); err != nil {
					t.Fatal(err)
				}
				if hello["type"] != "hello" {
					t.Fatal(hello)
				}
				_ = enc.Encode(map[string]any{"type": "hello_ack"})
				for i := 0; i < 3; i++ {
					var frame map[string]any
					if err := dec.Decode(&frame); err != nil {
						t.Fatal(err)
					}
				}
				_ = enc.Encode(map[string]any{"type": "tool_call", "id": "list", "name": "ahp_list_client_tools", "args": map[string]any{}})
			} else {
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": "list", "method": "tools/list"})
			}
			var listing json.RawMessage
			if err := dec.Decode(&listing); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(listing), toolAlias(c.clientID, "weather")) {
				t.Fatalf("tool not discoverable: %s", listing)
			}
			params := map[string]any{"name": toolAlias(c.clientID, "weather"), "arguments": map[string]string{"city": "Berlin"}}
			if mode == "zot" {
				_ = enc.Encode(map[string]any{"type": "tool_call", "id": "call", "name": "ahp_call_client_tool", "args": params})
			} else {
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": "call", "method": "tools/call", "params": params})
			}
			id := waitClientCall(t, h)
			completeClientCall(h, c, chat, id)
			var result json.RawMessage
			if err := dec.Decode(&result); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(result), "sunny") || !strings.Contains(string(result), "temperature") {
				t.Fatalf("agent lost result: %s", result)
			}
			write.Close()
			select {
			case err := <-finished:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("adapter did not close")
			}
		})
	}
}

func TestClientToolRegistrationValidationAndIsolation(t *testing.T) {
	h, c, session, _ := toolTestHost(t)
	h.Do(func() {
		if got := h.clientToolDefinitionsLocked(SessionURI("foreign")); len(got) != 0 {
			t.Error("tools leaked across sessions")
		}
		for _, active := range []map[string]any{
			{"clientId": "other", "tools": []any{}},
			{"clientId": c.clientID, "tools": []any{map[string]any{"name": "invalid name"}}},
			{"clientId": c.clientID, "tools": []any{map[string]any{"name": "same"}, map[string]any{"name": "same"}}},
		} {
			a := toolAction("session/activeClientSet", map[string]any{"activeClient": active})
			if _, reason := h.validateToolActionLocked(session, a, c.clientID); reason == "" {
				t.Errorf("accepted invalid registration: %+v", active)
			}
		}
	})
}
