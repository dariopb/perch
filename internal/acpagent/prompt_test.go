package acpagent

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/service"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type permissionFrames chan packet

func (w permissionFrames) Write(b []byte) (int, error) {
	var p packet
	if err := json.Unmarshal(b, &p); err != nil {
		return 0, err
	}
	if p.Method == "session/request_permission" {
		w <- p
	}
	return len(b), nil
}

func TestRenderReopenedPermissionWithoutIntermediateSnapshot(t *testing.T) {
	for _, result := range []bool{false, true} {
		name := "tool"
		if result {
			name = "result"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			frames := make(permissionFrames, 4)
			active := &turn{id: "turn", ctx: ctx}
			a := &session{id: "session", chat: "ahp-chat:/session", turn: active}
			s := &server{ctx: ctx, out: json.NewEncoder(frames), sessions: map[string]*session{a.id: a}, replies: make(map[string]chan packet)}
			r := &renderState{}
			defer r.close()
			key := permissionKey{toolID: "same-tool", result: result}
			tool := ahptypes.ToolCallState{Value: &ahptypes.ToolCallPendingConfirmationState{ToolCallId: key.toolID}}
			action := ahptypes.StateAction{Value: &ahptypes.ChatToolCallConfirmedAction{TurnId: active.id, ToolCallId: key.toolID}}
			if result {
				tool.Value = &ahptypes.ToolCallPendingResultConfirmationState{ToolCallId: key.toolID}
				action.Value = &ahptypes.ChatToolCallResultConfirmedAction{TurnId: active.id, ToolCallId: key.toolID}
			}
			parts := []ahptypes.ResponsePart{{Value: &ahptypes.ToolCallResponsePart{ToolCall: tool}}}
			render := func() { _ = s.render(a, active, parts, active.confirmations, r) }
			next := func() string {
				t.Helper()
				select {
				case p := <-frames:
					return string(p.ID)
				case <-time.After(time.Second):
					t.Fatal("missing ACP permission request")
					return ""
				}
			}
			render()
			first := next()
			rejected := "already resolved"
			e := ahptypes.ActionEnvelope{Channel: a.chat, Action: action, ServerSeq: 10, RejectionReason: &rejected}
			s.recordConfirmation(service.Update{Generation: 1, Envelope: &e})
			render()
			if active.permissionRevision != 0 {
				t.Fatal("a rejected confirmation must not reopen a permission")
			}
			e.RejectionReason = nil
			e.ServerSeq++
			s.recordConfirmation(service.Update{Generation: 1, Envelope: &e})
			render()
			if second := next(); second == first {
				t.Fatal("reopened approval reused the old ACP request ID")
			}
			s.recordConfirmation(service.Update{Generation: 1, Envelope: &e})
			render()
			if active.permissionRevision != 1 {
				t.Fatal("replayed confirmation must not reopen a permission")
			}
		})
	}
}
