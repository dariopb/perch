package bridge

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/agentusage"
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

func TestNormalizedContextIsPublishedAtSessionScope(t *testing.T) {
	h := ahphost.New(ahphost.Options{}, nil)
	b := New(h, Options{})
	s := &session{uri: ahphost.SessionURI("context"), chat: ahphost.ChatURI("context"), model: "model", provider: "provider",
		models: []zotrpc.Model{{ID: "model", Provider: "provider", ContextWindow: 1000}}}
	h.Do(func() {
		h.CreateSessionLocked(s.uri, &ahptypes.SessionState{Meta: map[string]json.RawMessage{"other": json.RawMessage(`true`)}})
		h.CreateChatLocked(s.chat, &ahptypes.ChatState{})
		b.sessions[s.uri] = s
		b.remoteTurnLocked(s, "test")
		check := func(used, limit int64) {
			t.Helper()
			meta := h.SessionLocked(s.uri).Meta
			var normalized agentusage.ContextUsage
			if err := json.Unmarshal(meta[agentusage.ContextKey], &normalized); err != nil ||
				normalized.UsedTokens != used || normalized.MaxTokens != limit ||
				normalized.Scope != agentusage.RootConversation || normalized.Measurement != agentusage.LastModelRequest ||
				normalized.Model != "model" {
				t.Fatalf("normalized AHP context: %s (%v)", meta[agentusage.ContextKey], err)
			}
			if string(meta["other"]) != "true" || len(meta["zot"]) == 0 {
				t.Fatal("unrelated or legacy metadata removed")
			}
		}
		b.onEventLocked(s, zotrpc.Event{Type: "usage", UsageID: "empty-root"})
		check(0, 1000)
		b.onEventLocked(s, zotrpc.Event{Type: "usage", UsageID: "root", Input: 100, CacheRead: 50, CacheWrite: 10, Output: 20})
		check(160, 1000)
		b.onEventLocked(s, zotrpc.Event{Type: "usage", UsageID: "child", UsageSnapshot: true, Input: 700, Output: 40})
		b.onEventLocked(s, zotrpc.Event{Type: "usage", UsageID: "compaction", Auxiliary: true, Input: 200, Output: 10})
		check(160, 1000)
		b.onEventLocked(s, zotrpc.Event{Type: "done"})
		check(160, 1000)
		b.onEventLocked(s, zotrpc.Event{Type: "state_changed", State: &zotrpc.State{Provider: "provider", Model: "other"}})
		if len(h.SessionLocked(s.uri).Meta[agentusage.ContextKey]) != 0 {
			t.Fatal("old model context survived model change")
		}
		b.remoteTurnLocked(s, "unknown limit")
		b.onEventLocked(s, zotrpc.Event{Type: "usage", UsageID: "new", Input: 25, Output: 1})
		raw := h.SessionLocked(s.uri).Meta[agentusage.ContextKey]
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil || len(fields["usedTokens"]) == 0 || fields["maxTokens"] != nil {
			t.Fatalf("unknown limit fabricated: %s (%v)", raw, err)
		}
		b.onEventLocked(s, zotrpc.Event{Type: "usage", UsageID: "unknown", UsageStatus: "unknown"})
		if len(h.SessionLocked(s.uri).Meta[agentusage.ContextKey]) != 0 {
			t.Fatal("unknown usage retained previous context")
		}
		b.onEventLocked(s, zotrpc.Event{Type: "usage", UsageID: "fresh", Input: 30, Output: 1})
		b.onEventLocked(s, zotrpc.Event{Type: "history_reset"})
		if len(h.SessionLocked(s.uri).Meta[agentusage.ContextKey]) != 0 {
			t.Fatal("context survived history reset")
		}
	})
}
