package bridge

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestIdleAccountingIsPublishedAndManagementCopiesAreDetached(t *testing.T) {
	h := ahphost.New(ahphost.Options{}, nil)
	b := New(h, Options{})
	s := &session{uri: ahphost.SessionURI("accounting"), chat: ahphost.ChatURI("accounting"), model: "model", provider: "provider"}
	report := &zotrpc.Accounting{Scope: "rootConversation", Input: 200, Output: 30, CostUSD: 0.25, Known: 2, Unknown: 1}
	h.Do(func() {
		h.CreateSessionLocked(s.uri, &ahptypes.SessionState{Meta: map[string]json.RawMessage{"other": json.RawMessage(`{"keep":true}`)}})
		h.CreateChatLocked(s.chat, &ahptypes.ChatState{})
		b.sessions[s.uri] = s
		b.onEventLocked(s, zotrpc.Event{Type: "accounting", Accounting: report})
	})
	report.Input = 999
	first, ok := b.ManagementSession("accounting")
	if !ok || first.Usage == nil || first.Usage.Input != 200 {
		t.Fatalf("snapshot %+v", first)
	}
	first.Usage.Input = 123
	second, _ := b.ManagementSession("accounting")
	if second.Usage.Input != 200 {
		t.Fatal("accounting snapshot aliased")
	}
	h.Do(func() {
		state := h.SessionLocked(s.uri)
		var meta struct {
			Usage *zotrpc.Accounting `json:"usage"`
		}
		if err := json.Unmarshal(state.Meta["zot"], &meta); err != nil || meta.Usage == nil || meta.Usage.Input != 200 || meta.Usage.Unknown != 1 {
			t.Fatalf("metadata %s (%v)", state.Meta["zot"], err)
		}
		if string(state.Meta["other"]) != `{"keep":true}` {
			t.Fatal("unrelated metadata lost")
		}
		if s.mapper != nil {
			t.Fatal("idle accounting started a model turn")
		}
	})
}
func TestContextWindowUsesSelectedModelAndProviderNotDraftOrNameCollision(t *testing.T) {
	b := &Bridge{}
	s := &session{model: "old", provider: "right", draftModel: "draft", models: []zotrpc.Model{{ID: "selected", Provider: "wrong", ContextWindow: 99}, {ID: "selected", Provider: "right", ContextWindow: 1000}}}
	s.mapper = newTurnMapper("turn", time.Now(), "", "selected")
	b.setContextWindowLocked(s)
	if s.mapper.contextWindow != 1000 {
		t.Fatalf("window %d", s.mapper.contextWindow)
	}
	s.mapper.model = "unknown"
	b.setContextWindowLocked(s)
	if s.mapper.contextWindow != 0 {
		t.Fatal("unknown model retained previous context window")
	}
}
