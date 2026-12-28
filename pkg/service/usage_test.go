package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestPublicContextAndConsumptionStaySeparate(t *testing.T) {
	session := &ahptypes.SessionState{Provider: "copilot", Meta: map[string]json.RawMessage{
		"contextUsage": json.RawMessage(`{"usedTokens":275,"maxTokens":1000,"scope":"rootConversation","measurement":"currentContext","secret":"PRIVATE"}`),
	}}
	projected := sessionProjection("host", "ahp-session:/s", session, 1)
	if projected.ContextUsage == nil || projected.ContextUsage.UsedTokens != 275 || projected.ContextUsage.MaxTokens != 1000 {
		t.Fatalf("context: %+v", projected.ContextUsage)
	}

	for _, raw := range []string{`{"usedTokens":-1,"maxTokens":1000}`, `{"usedTokens":1,"maxTokens":0}`, `{"maxTokens":1000}`, `{"usedTokens":1,"maxTokens":9007199254740992}`} {
		session.Meta["contextUsage"] = json.RawMessage(raw)
		if publicContextUsage(session) != nil {
			t.Errorf("invalid context admitted: %s", raw)
		}
	}
	input, output := int64(120), int64(20)
	usage := &ahptypes.UsageInfo{InputTokens: &input, OutputTokens: &output, Meta: map[string]json.RawMessage{
		"turnTokenTotals": json.RawMessage(`[{"inputTokens":220,"outputTokens":30,"private":"PRIVATE"},{"inputTokens":30,"outputTokens":4}]`),
		"private":         json.RawMessage(`"PRIVATE"`),
	}}
	chat := &ahptypes.ChatState{ActiveTurn: &ahptypes.ActiveTurn{Id: "turn", Usage: usage}}
	out := chatProjection("host", "session", "ahp-chat:/chat", chat, 1)
	if out.UsageByTurn["turn"].InputTokens != 250 || out.UsageByTurn["turn"].OutputTokens != 34 || out.UsageByTurn["turn"].Scope != "turn" {
		t.Fatalf("whole-turn totals: %+v", out.UsageByTurn)
	}
	encoded, _ := json.Marshal(out)
	if strings.Contains(string(encoded), "PRIVATE") || strings.Contains(string(encoded), "_meta") {
		t.Fatal("raw usage metadata leaked into public projection")
	}
	usage.Meta["turnTokenTotals"] = json.RawMessage(`[{"inputTokens":-1,"outputTokens":5}]`)
	fallback := publicTokenUsage(usage)
	if fallback == nil || fallback.Scope != "lastRequest" || fallback.InputTokens != 120 {
		t.Fatalf("last-request fallback mislabeled: %+v", fallback)
	}
	usage.InputTokens = nil
	if publicTokenUsage(usage) != nil {
		t.Fatal("unknown consumption reported as zero")
	}
}

func TestContextContractIsBackendIndependentAndDoesNotFallBackToLegacy(t *testing.T) {
	root := `{"usedTokens":100,"maxTokens":1000,"scope":"rootConversation","measurement":"lastModelRequest","secret":"PRIVATE"}`
	for _, provider := range []string{"zot", "copilot", "another-agent"} {
		session := &ahptypes.SessionState{Provider: provider, Meta: map[string]json.RawMessage{
			"contextUsage":    json.RawMessage(root),
			"copilot.context": json.RawMessage(`{"usedTokens":999,"maxTokens":1000}`),
		}}
		out := sessionProjection("host", "ahp-session:/s", session, 1)
		if out.ContextUsage == nil || out.ContextUsage.UsedTokens != 100 || out.ContextUsage.MaxTokens != 1000 ||
			out.ContextUsage.Measurement != "lastModelRequest" {
			t.Fatalf("%s context: %+v", provider, out.ContextUsage)
		}
		encoded, err := json.Marshal(out)
		if err != nil || strings.Contains(string(encoded), "PRIVATE") || strings.Contains(string(encoded), "_meta") {
			t.Fatalf("unsafe public context: %s (%v)", encoded, err)
		}
		for _, invalid := range []string{
			`{}`, `null`,
			strings.Replace(root, `"maxTokens":1000`, `"maxTokens":0`, 1),
			strings.Replace(root, `"usedTokens":100`, `"usedTokens":-1`, 1),
			strings.Replace(root, `"usedTokens":100`, `"usedTokens":9007199254740992`, 1),
			strings.Replace(root, `"rootConversation"`, `"descendants"`, 1),
			strings.Replace(root, `"lastModelRequest"`, `"turnTotal"`, 1),
			strings.Replace(root, `"maxTokens":1000,`, "", 1),
		} {
			session.Meta["contextUsage"] = json.RawMessage(invalid)
			if got := publicContextUsage(session); got != nil {
				t.Fatalf("%s invalid context fell back to legacy data: %s: %+v", provider, invalid, got)
			}
		}
		delete(session.Meta, "contextUsage")
		if publicContextUsage(session) != nil {
			t.Fatal("legacy context bypassed the normalized contract")
		}
	}
}
