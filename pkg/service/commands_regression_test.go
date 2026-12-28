package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// Only Chat changes between reads; all connection and dispatch behavior remains
// the standard test backend's. This reproduces a host update between the public
// DTO read and the authoritative command-validation snapshot.
type commandSnapshotBackend struct {
	*fakeBackend
	second *ahptypes.ChatState
	reads  int
}

func (b *commandSnapshotBackend) Chat(ctx context.Context, host, uri string) (*ahptypes.ChatState, error) {
	b.reads++
	if b.reads == 2 {
		return testClone(b.second), nil
	}
	return b.fakeBackend.Chat(ctx, host, uri)
}

func TestCommandAuthoritativeSecondSnapshot(t *testing.T) {
	active := `"status":8,"activeTurn":{"id":"running"}`
	other := `"status":8,"activeTurn":{"id":"other"}`
	tool := func(status string) string {
		return `"status":24,"activeTurn":{"id":"running","responseParts":[{"kind":"toolCall","toolCall":{"toolCallId":"tool","status":"` + status + `"}}]}`
	}
	input := func(response, kind string) string {
		return `"status":24,"activeTurn":{"id":"running","responseParts":[{"kind":"inputRequest","request":{"id":"request","questions":[{"kind":"` + kind + `","id":"answer","required":true}]}` + response + `}]}`
	}
	resume := `"turns":[{"id":"latest","state":"error","responseParts":[{"kind":"error","resumable":true}]}]`
	queue := `"queuedMessages":[{"id":"queued","kind":"queued"}]`
	cases := []struct {
		name, kind, target, body, first, second, code string
	}{
		{"cancel replaced turn", "turn.cancel", "running", `{}`, active, other, "conflict"},
		{"cancel current turn", "turn.cancel", "other", `{}`, active, other, ""},
		{"cancel ended turn", "turn.cancel", "running", `{}`, active, ``, "conflict"},
		{"send now idle", "chat.message", "", `{"mode":"send","text":"hello"}`, active, ``, ""},
		{"send now active", "chat.message", "", `{"mode":"send","text":"hello"}`, ``, active, "conflict"},
		{"steer now active", "chat.message", "", `{"mode":"steer","text":"hello"}`, ``, active, ""},
		{"steer now idle", "chat.message", "", `{"mode":"steer","text":"hello"}`, active, ``, "conflict"},
		{"resume no longer latest", "turn.resume", "latest", `{}`, resume, `"turns":[{"id":"newer","state":"complete"}]`, "conflict"},
		{"resume now resumable", "turn.resume", "latest", `{}`, ``, resume, ""},
		{"tool already completed", "tool.confirm", "tool", `{"turnId":"running","approved":true}`, tool("pending-confirmation"), tool("completed"), "conflict"},
		{"tool phase changed", "tool.confirm", "tool", `{"turnId":"running","approved":false}`, tool("pending-confirmation"), tool("pending-result-confirmation"), ""},
		{"input already answered", "input.submit", "request", `{"answers":{"answer":{"state":"submitted","value":{"kind":"text","value":"yes"}}}}`, input("", "text"), input(`,"response":"accept"`, "text"), "conflict"},
		{"input schema changed", "input.submit", "request", `{"answers":{"answer":{"state":"submitted","value":{"kind":"text","value":"yes"}}}}`, input("", "text"), input("", "boolean"), "invalid_request"},
		{"queue order removed", "queue.order", "", `{"order":["queued"]}`, queue, ``, "conflict"},
		{"queue order added", "queue.order", "", `{"order":["queued"]}`, queue, `"queuedMessages":[{"id":"queued"},{"id":"new"}]`, "conflict"},
		{"queue order replaced", "queue.order", "", `{"order":["queued"]}`, queue, `"queuedMessages":[{"id":"new"}]`, "conflict"},
		{"queue order now queued", "queue.order", "", `{"order":["queued"]}`, ``, queue, ""},
		{"queue order now steering", "queue.order", "", `{"order":["queued"]}`, queue, `"queuedMessages":[{"id":"queued","kind":"steering"}]`, "conflict"},
		{"queue removed", "queue.remove", "queued", `{}`, queue, ``, "conflict"},
		{"queue kind changed", "queue.remove", "queued", `{}`, queue, `"queuedMessages":[{"id":"queued","kind":"steering"}]`, ""},
		{"second snapshot inconsistent", "turn.cancel", "running", `{}`, active, `"activeTurn":{"id":"running"}`, "conflict"},
		{"second resource differs", "turn.cancel", "running", `{}`, active, `"resource":"ahp-chat:/other",` + active, "conflict"},
		{"second not interactive", "turn.cancel", "running", `{}`, active, `"interactivity":"read-only",` + active, "unsupported"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			validationChat(t, b, tc.first)
			second := &ahptypes.ChatState{Resource: testChatURI, Status: ahptypes.SessionStatusIdle}
			if err := json.Unmarshal([]byte(`{`+tc.second+`}`), second); err != nil {
				t.Fatal(err)
			}
			wrapper := &commandSnapshotBackend{fakeBackend: b, second: second}
			s.opts.Backend = wrapper
			c := testCommand(tc.kind, tc.body)
			c.Target = tc.target
			p, err := s.prepare(context.Background(), c)
			if tc.code != "" {
				requireCode(t, err, tc.code)
				if len(p.actions) != 0 {
					t.Fatal("rejected target produced actions")
				}
			} else {
				if err != nil || len(p.actions) != 1 || p.channel != testChatURI {
					t.Fatalf("prepare = %+v, %v", p, err)
				}
				if tc.target != "" && p.target != tc.target {
					t.Fatalf("target = %q, want %q", p.target, tc.target)
				}
				if tc.name == "tool phase changed" {
					if a, ok := p.actions[0].Value.(*ahptypes.ChatToolCallResultConfirmedAction); !ok || a.ToolCallId != "tool" || a.TurnId != "running" || a.Approved {
						t.Fatalf("wrong confirmation phase: %#v", p.actions[0].Value)
					}
				}
				if tc.name == "queue kind changed" {
					if a, ok := p.actions[0].Value.(*ahptypes.ChatPendingMessageRemovedAction); !ok || a.Kind != ahptypes.PendingMessageKindSteering || a.Id != "queued" {
						t.Fatalf("wrong removal kind: %#v", p.actions[0].Value)
					}
				}
			}
			if wrapper.reads != 2 || len(b.matching("Dispatch")) != 0 {
				t.Fatalf("reads = %d, prepare must not dispatch", wrapper.reads)
			}
		})
	}
}

func TestCommandSecondSnapshotRetainsPublicGates(t *testing.T) {
	for _, name := range []string{"unassociated chat", "stale session", "wrong public chat resource"} {
		t.Run(name, func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			validationChat(t, b, `"status":8,"activeTurn":{"id":"running"}`)
			wrapper := &commandSnapshotBackend{fakeBackend: b, second: &ahptypes.ChatState{
				Resource: testChatURI, Status: ahptypes.SessionStatusInProgress,
				ActiveTurn: &ahptypes.ActiveTurn{Id: "running"},
			}}
			s.opts.Backend = wrapper
			c := testCommand("turn.cancel", `{}`)
			c.Target = "running"
			code, reads := "not_found", 0
			switch name {
			case "unassociated chat":
				b.mu.Lock()
				b.sessions["one"][testSessionURI].Chats = nil
				b.mu.Unlock()
			case "stale session":
				if _, err := s.Session(context.Background(), c.HostID, c.Session); err != nil {
					t.Fatal(err)
				}
				b.emit("one", Update{Kind: "connection", HostID: "one", Status: "reconnecting", Generation: 1})
				code = "host_unavailable"
			case "wrong public chat resource":
				b.mu.Lock()
				b.chats["one"][testChatURI].Resource = "ahp-chat:/other"
				b.mu.Unlock()
				reads = 1
			}
			_, err := s.Execute(context.Background(), c)
			requireCode(t, err, code)
			if wrapper.reads != reads || len(b.matching("Dispatch")) != 0 {
				t.Fatalf("public gate bypassed: reads = %d, dispatches = %d", wrapper.reads, len(b.matching("Dispatch")))
			}
		})
	}
}
