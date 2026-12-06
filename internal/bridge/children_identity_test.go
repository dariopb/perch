package bridge

import (
	"testing"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestHistoricalChildNeverRebindsRepeatedActiveCallID(t *testing.T) {
	b, s := childFixture(t)
	b.host.Do(func() {
		b.onEventLocked(s, zotrpc.Event{Type: "tool_result", ID: "parent-call"})
		b.onEventLocked(s, zotrpc.Event{Type: "done"})
		b.onEventLocked(s, zotrpc.Event{Type: "user_message", Message: "another run"})
		b.onEventLocked(s, zotrpc.Event{Type: "tool_call", RunID: "second-run", ID: "parent-call", Name: "subagent"})
		info := childInfo()
		info.Events = []zotrpc.Event{{Type: "user_message", ID: "u", Message: "old task"}, {Type: "done"}}
		b.onEventLocked(s, zotrpc.Event{Type: "child_chat", Child: info})
		root := b.host.ChatLocked(s.chat)
		active := root.ActiveTurn.ResponseParts[0].Value.(*ahptypes.ToolCallResponsePart)
		old := root.Turns[0].ResponseParts[0].Value.(*ahptypes.ToolCallResponsePart)
		if cardChildURI(active) != "" || cardChildURI(old) == "" {
			t.Fatal("historical child linked to repeated current call")
		}
	})
}
func TestAmbiguousHistoricalCallIDsFailClosed(t *testing.T) {
	b, s := childFixture(t)
	b.host.Do(func() {
		b.onEventLocked(s, zotrpc.Event{Type: "tool_result", ID: "parent-call"})
		b.onEventLocked(s, zotrpc.Event{Type: "done"})
		b.onEventLocked(s, zotrpc.Event{Type: "user_message", Message: "another"})
		b.onEventLocked(s, zotrpc.Event{Type: "tool_call", RunID: "second-run", ID: "parent-call", Name: "subagent"})
		b.onEventLocked(s, zotrpc.Event{Type: "tool_result", ID: "parent-call"})
		b.onEventLocked(s, zotrpc.Event{Type: "done"})
		b.onEventLocked(s, zotrpc.Event{Type: "child_chat", Child: childInfo()})
		if len(s.children) != 0 {
			t.Fatal("ambiguous historical card was guessed")
		}
	})
}
func TestChildChatURIsAreStableAndSessionScoped(t *testing.T) {
	if childChatURI("session-a", "child") != childChatURI("session-a", "child") || childChatURI("session-a", "child") == childChatURI("session-b", "child") {
		t.Fatal("child URI identity is not stable/session-scoped")
	}
}
