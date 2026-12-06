package bridge

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func childFixture(t *testing.T) (*Bridge, *session) {
	t.Helper()
	h := ahphost.New(ahphost.Options{}, nil)
	b := New(h, Options{})
	s := &session{uri: ahphost.SessionURI("session"), chat: ahphost.ChatURI("session"), conversation: "root", cwd: t.TempDir(), createdAt: now(), cmds: make(chan func(), 16)}
	h.Do(func() {
		h.CreateSessionLocked(s.uri, &ahptypes.SessionState{Title: "Root", Lifecycle: ahptypes.SessionLifecycleReady, Chats: []ahptypes.ChatSummary{}, WorkingDirectories: []string{ahphost.PathToFileURI(s.cwd)}, DefaultChat: &s.chat})
		h.CreateChatLocked(s.chat, &ahptypes.ChatState{Resource: s.chat, Title: "Root", Turns: []ahptypes.Turn{}})
		h.DispatchLocked(s.uri, act(&ahptypes.SessionChatAddedAction{Summary: chatSummaryOf(h.ChatLocked(s.chat))}))
		b.sessions[s.uri] = s
		b.onEventLocked(s, zotrpc.Event{Type: "user_message", Message: "delegate"})
		b.onEventLocked(s, zotrpc.Event{Type: "tool_call", RunID: "run", ID: "parent-call", Name: "subagent", Args: json.RawMessage(`{"task":"Review UI"}`)})
	})
	return b, s
}
func childInfo() *zotrpc.ChildChat {
	return &zotrpc.ChildChat{ID: "child", ParentID: "root", ParentRunID: "run", ParentCallID: "parent-call", RunID: "child-run", Title: "UI review", Model: "model", Snapshot: true, Events: []zotrpc.Event{
		{Type: "user_message", ID: "child-user", Message: "Review UI"},
		{Type: "reasoning_delta", Delta: "Readable reasoning"},
		{Type: "tool_call", ID: "read", Name: "read", Args: json.RawMessage(`{"path":"README.md"}`)},
		{Type: "tool_result", ID: "read", Content: []zotrpc.ContentBlock{{Type: "text", Text: "file contents"}}},
		{Type: "tool_call", ID: "nested-call", Name: "subagent", Args: json.RawMessage(`{"task":"Nested review"}`)},
		{Type: "activity", Text: "Thinking (turn 10)"},
	}}
}
func TestChildChatsLinkImmediateParentAndStreamOwnTimeline(t *testing.T) {
	b, s := childFixture(t)
	b.host.Do(func() {
		b.onEventLocked(s, zotrpc.Event{Type: "child_chat", Child: childInfo()})
		node := s.children["child"]
		if node == nil {
			t.Fatal("child not registered")
		}
		child := b.host.ChatLocked(node.uri)
		if child.Interactivity == nil || *child.Interactivity != ahptypes.ChatInteractivityReadOnly || child.ActiveTurn == nil {
			t.Fatalf("child %+v", child)
		}
		origin := child.Origin.Value.(*ahptypes.ChatToolOrigin)
		if origin.Chat != s.chat || origin.ToolCallId != "parent-call" {
			t.Fatalf("origin %+v", origin)
		}
		root := b.host.ChatLocked(s.chat)
		card := spawningCard(root, s.mapper, "run", "parent-call")
		if cardChildURI(card) != node.uri {
			t.Fatal("wrong forward edge")
		}
		tool := card.ToolCall.Value.(*ahptypes.ToolCallRunningState)
		if string(tool.Meta["toolKind"]) != `"subagent"` || !strings.Contains(string(tool.Meta["progressMessage"]), "turn 10") {
			t.Fatalf("native metadata %+v", tool.Meta)
		}
		found := false
		for _, block := range tool.Content {
			if ref, ok := block.Value.(*ahptypes.ToolResultSubagentContent); ok {
				found = ref.Resource == node.uri
			}
		}
		if !found {
			t.Fatal("missing typed child discovery content")
		}
		if len(child.ActiveTurn.ResponseParts) != 3 {
			t.Fatalf("child timeline %+v", child.ActiveTurn.ResponseParts)
		}
		// Nested child must link to the card in the child chat, not the root card.
		nested := &zotrpc.ChildChat{ID: "nested", ParentID: "child", ParentRunID: "child-run", ParentCallID: "nested-call", RunID: "nested-run", Title: "Nested review", Snapshot: true, Events: []zotrpc.Event{{Type: "user_message", ID: "nested-user", Message: "nested"}, {Type: "text_delta", Delta: "Nested answer"}, {Type: "done"}}}
		b.onEventLocked(s, zotrpc.Event{Type: "child_chat", Child: nested})
		nestedNode := s.children["nested"]
		nestedChat := b.host.ChatLocked(nestedNode.uri)
		if nestedChat.Origin.Value.(*ahptypes.ChatToolOrigin).Chat != node.uri {
			t.Fatal("grandchild linked to root")
		}
		nestedCard := spawningCard(child, node.mapper, "child-run", "nested-call")
		if cardChildURI(nestedCard) != nestedNode.uri || cardChildURI(card) != node.uri {
			t.Fatal("forward edge crossed parent")
		}
		if len(b.host.SessionLocked(s.uri).Chats) != 3 || len(b.summaryLocked(s).Chats) != 3 || *b.host.SessionLocked(s.uri).DefaultChat != s.chat {
			t.Fatal("catalog/default chat mismatch")
		}
		// Rebuilt snapshots retain stable chat/turn identity and restore nested links.
		turn := child.ActiveTurn.Id
		b.onEventLocked(s, zotrpc.Event{Type: "child_chat", Child: childInfo()})
		child = b.host.ChatLocked(node.uri)
		if child.ActiveTurn.Id != turn || cardChildURI(spawningCard(child, node.mapper, "child-run", "nested-call")) != nestedNode.uri {
			t.Fatal("resnapshot lost identity or nested link")
		}
		update := *childInfo()
		update.Snapshot = false
		update.Events = []zotrpc.Event{{Type: "text_delta", Delta: "Live answer"}}
		b.onEventLocked(s, zotrpc.Event{Type: "child_chat", Child: &update})
		wire, _ := json.Marshal(child)
		if !strings.Contains(string(wire), "Live answer") {
			t.Fatal("child delta not rendered")
		}
		rootWire, _ := json.Marshal(root.ActiveTurn.ResponseParts)
		if strings.Contains(string(rootWire), "Live answer") {
			t.Fatal("child prose polluted root response")
		}
		if b.ValidateClientAction(node.uri, act(&ahptypes.ChatTurnStartedAction{TurnId: "injected"}), "client") == "" || b.ValidateClientAction(node.uri, act(&ahptypes.ChatDraftChangedAction{}), "client") == "" {
			t.Fatal("read-only chat accepted mutation")
		}
	})
}
func TestChildChatsRejectWrongParentAndCardRebinding(t *testing.T) {
	b, s := childFixture(t)
	b.host.Do(func() {
		invalid := *childInfo()
		invalid.ParentID = "foreign"
		b.onEventLocked(s, zotrpc.Event{Type: "child_chat", Child: &invalid})
		if len(s.children) != 0 {
			t.Fatal("foreign parent admitted")
		}
		b.onEventLocked(s, zotrpc.Event{Type: "child_chat", Child: childInfo()})
		other := *childInfo()
		other.ID = "other-child"
		b.onEventLocked(s, zotrpc.Event{Type: "child_chat", Child: &other})
		if len(s.children) != 1 {
			t.Fatal("spawning card rebound to another child")
		}
		changed := *childInfo()
		changed.ParentCallID = "different-call"
		changed.Events = []zotrpc.Event{{Type: "text_delta", Delta: "foreign content"}}
		b.onEventLocked(s, zotrpc.Event{Type: "child_chat", Child: &changed})
		raw, _ := json.Marshal(b.host.ChatLocked(s.children["child"].uri))
		if strings.Contains(string(raw), "foreign content") {
			t.Fatal("wrong owner stream accepted")
		}
	})
}
func TestCompletedChildLinksSurviveParentCompletionAndDisposalCleansChannels(t *testing.T) {
	b, s := childFixture(t)
	b.host.Do(func() {
		info := childInfo()
		info.Events = []zotrpc.Event{{Type: "user_message", ID: "child-user", Message: "review"}, {Type: "text_delta", Delta: "Finished review"}, {Type: "done"}}
		b.onEventLocked(s, zotrpc.Event{Type: "child_chat", Child: info})
		uri := s.children["child"].uri
		b.onEventLocked(s, zotrpc.Event{Type: "tool_result", ID: "parent-call", Content: []zotrpc.ContentBlock{{Type: "text", Text: "Parent result"}}})
		b.onEventLocked(s, zotrpc.Event{Type: "done"})
		root := b.host.ChatLocked(s.chat)
		card := spawningCard(root, nil, "run", "parent-call")
		if cardChildURI(card) != uri || b.host.ChatLocked(uri) == nil {
			t.Fatal("completion removed child link")
		}
		b.onEventLocked(s, zotrpc.Event{Type: "child_chat", Child: info})
		if len(b.host.SessionLocked(s.uri).Chats) != 2 || len(b.host.ChatLocked(uri).Turns) != 1 {
			t.Fatal("snapshot duplicated catalog/history")
		}
		if err := b.DisposeSession(s.uri, false); err != nil {
			t.Fatal(err)
		}
		if b.host.ChatLocked(uri) != nil {
			t.Fatal("orphan child channel after disposal")
		}
	})
}
