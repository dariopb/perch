package acpagent

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestZotUsageSeparatesContextConsumptionAndCost(t *testing.T) {
	u := &ahptypes.UsageInfo{Meta: map[string]json.RawMessage{
		"turnTokenTotals": json.RawMessage(`[{"model":"root","inputTokens":90,"outputTokens":10,"cachedTokens":30},{"model":"child","inputTokens":10,"outputTokens":2,"cachedTokens":5}]`),
		"zot":             json.RawMessage(`{"tokensComplete":true,"cacheReadTokens":35,"cacheWriteTokens":7,"reasoningTokens":3,"costUSD":0.25}`),
	}}
	want := object{"inputTokens": int64(100), "outputTokens": int64(12), "totalTokens": int64(112),
		"cachedReadTokens": int64(35), "cachedWriteTokens": int64(7), "thoughtTokens": int64(3)}
	if got := promptUsage(u); !reflect.DeepEqual(got, want) {
		t.Fatalf("ACP usage: %v, want %v", got, want)
	}
	st := &ahptypes.SessionState{Meta: map[string]json.RawMessage{
		"contextUsage": json.RawMessage(`{"usedTokens":60,"maxTokens":2000,"scope":"rootConversation","measurement":"lastModelRequest"}`),
		"zot":          json.RawMessage(`{"usage":{"scope":"rootConversation","knownCostUSD":0.75,"knownAttempts":3,"costComplete":true}}`),
	}}
	want = object{"sessionUpdate": "usage_update", "used": int64(60), "size": int64(2000),
		"cost": object{"amount": 0.75, "currency": "USD"}, "_meta": object{"perch.contextMeasurement": "lastModelRequest"}}
	if got := sessionUsage(st); !reflect.DeepEqual(got, want) {
		t.Fatalf("ACP context and cost: %v, want %v", got, want)
	}
	u.Meta["zot"] = json.RawMessage(`{"tokensComplete":false}`)
	if got := promptUsage(u); got != nil {
		t.Fatalf("incomplete turn reported as total: %v", got)
	}
	st.Meta["zot"] = json.RawMessage(`{"usage":{"scope":"rootConversation","knownCostUSD":0.75,"knownAttempts":3,"costComplete":false}}`)
	if got := sessionUsage(st); got == nil || got["cost"] != nil {
		t.Fatalf("context with unknown cost: %v", got)
	}
}
