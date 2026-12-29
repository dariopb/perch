package copilotbridge

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/dariopb/perch/internal/agentusage"
	"github.com/dariopb/perch/internal/ahphost"
	"github.com/dariopb/perch/internal/copilotacp"
)

func TestCopilotUsageSubscriptionTotalsAndContext(t *testing.T) {
	b, h, client := setup(t, Options{ACP: copilotacp.Options{Binary: fake(t)}})
	create(t, b, h, client, "usage", t.TempDir())
	start(t, client, "usage", "turn", "show usage", nil)
	wait(t, h, func() bool { return len(h.ChatLocked(ahphost.ChatURI("usage")).Turns) == 1 })
	settled(t, b, h, "usage")
	h.Do(func() {
		chat := h.ChatLocked(ahphost.ChatURI("usage"))
		usage := chat.Turns[0].Usage
		if usage == nil || usage.InputTokens == nil || *usage.InputTokens != 120 || *usage.OutputTokens != 20 || *usage.CacheReadTokens != 80 {
			t.Errorf("latest root request: %+v", usage)
			return
		}
		var totals []tokenTotal
		if err := json.Unmarshal(usage.Meta["turnTokenTotals"], &totals); err != nil {
			t.Error(err)
		}
		var input, output int64
		for _, total := range totals {
			input += total.InputTokens
			output += total.OutputTokens
			if total.Model == "child-model" && total.CachedTokens != nil ||
				total.Model != "child-model" && (total.CachedTokens == nil || *total.CachedTokens != 140) {
				t.Errorf("invalid model cache subtotal: %+v", total)
			}
		}
		if input != 250 || output != 34 {
			t.Errorf("turn consumption includes duplicate or double-counted cache: %d / %d", input, output)
		}
		s := b.sessions[ahphost.SessionURI("usage")]
		if s.contextUsage == nil || s.contextUsage.UsedTokens != 275 || s.contextUsage.MaxTokens != 1000 {
			t.Errorf("root context: %+v", s.contextUsage)
		}
		var normalized agentusage.ContextUsage
		meta := h.SessionLocked(ahphost.SessionURI("usage")).Meta
		if err := json.Unmarshal(meta[agentusage.ContextKey], &normalized); err != nil ||
			normalized.UsedTokens != 275 || normalized.MaxTokens != 1000 ||
			normalized.Scope != agentusage.RootConversation || normalized.Measurement != agentusage.CurrentContext ||
			normalized.Model != s.model {
			t.Errorf("normalized AHP context: %s (%v)", meta[agentusage.ContextKey], err)
		}
		if len(meta["copilot.context"]) == 0 {
			t.Error("legacy context alias removed")
		}
	})
	for _, test := range []struct {
		kind, agent, data string
		used, limit       int64
	}{
		{"session.usage_info", "", `{"currentTokens":300,"tokenLimit":4000}`, 300, 4000},
		{"session.usage_info", "", `{"currentTokens":-1,"tokenLimit":1000}`, 300, 4000},
		{"session.usage_info", "", `{"currentTokens":10}`, 300, 4000},
		{"session.usage_info", "child", `{"currentTokens":999,"tokenLimit":2000}`, 300, 4000},
	} {
		s := b.sessions[ahphost.SessionURI("usage")]
		raw, _ := json.Marshal(map[string]any{"sessionId": s.record.SessionID, "type": test.kind, "agentId": test.agent, "data": json.RawMessage(test.data)})
		if err := b.usageEvent(s, raw); err != nil {
			t.Fatal(err)
		}
		h.Do(func() {
			if s.contextUsage.UsedTokens != test.used || s.contextUsage.MaxTokens != test.limit {
				t.Errorf("context after %s: %+v", test.data, s.contextUsage)
			}
			var normalized agentusage.ContextUsage
			raw := h.SessionLocked(ahphost.SessionURI("usage")).Meta[agentusage.ContextKey]
			if err := json.Unmarshal(raw, &normalized); err != nil || normalized.UsedTokens != test.used || normalized.MaxTokens != test.limit {
				t.Errorf("idle normalized context: %s (%v)", raw, err)
			}
		})
	}
	start(t, client, "usage", "next", "show usage again", nil)
	wait(t, h, func() bool { return len(h.ChatLocked(ahphost.ChatURI("usage")).Turns) == 2 })
	settled(t, b, h, "usage")
	if !strings.Contains(chatJSON(h, "usage"), `"inputTokens":120`) {
		t.Fatal("usage missing after the next turn")
	}
	h.Do(func() {
		s := b.sessions[ahphost.SessionURI("usage")]
		var input int64
		for _, total := range s.usageTotals {
			input += total.InputTokens
		}
		if input != 250 {
			t.Errorf("turn consumption was not reset: %d", input)
		}
		b.update(s, update{SessionUpdate: "current_model_update", CurrentModelID: "different"}, nil)
		if s.contextUsage != nil {
			t.Error("old model context remained after switching models")
		}
		if meta := h.SessionLocked(s.uri).Meta; len(meta[agentusage.ContextKey]) != 0 || len(meta["copilot.context"]) != 0 {
			t.Error("old AHP context metadata remained after switching models")
		}
	})
}
