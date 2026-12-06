package bridge

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func usageAction(t *testing.T, actions []ahptypes.StateAction) ahptypes.UsageInfo {
	t.Helper()
	if len(actions) != 1 {
		t.Fatalf("usage actions %+v", actions)
	}
	a, ok := actions[0].Value.(*ahptypes.ChatUsageAction)
	if !ok {
		t.Fatalf("usage type %T", actions[0].Value)
	}
	return a.Usage
}
func usageMeta(t *testing.T, u ahptypes.UsageInfo) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(u.Meta["zot"], &v); err != nil {
		t.Fatal(err)
	}
	return v
}
func TestUsageLatestContextSeparateFromWholeTurnAndDescendants(t *testing.T) {
	m := newTurnMapper("turn", time.Now(), "/tmp", "root-model")
	m.contextWindow = 1000
	r := int64(7)
	first := zotrpc.Event{Type: "usage", UsageID: "usage/c/1", UsageStatus: "known", UsageModel: "root-model", Input: 100, Output: 20, CacheRead: 50, CacheWrite: 10, CostUSD: 0.1, Reasoning: &r}
	initial := usageAction(t, m.handle(first))
	if *initial.InputTokens != 160 || *initial.OutputTokens != 20 {
		t.Fatalf("context %+v", initial)
	}
	child := zotrpc.Event{Type: "usage", UsageID: "child/owned", UsageSnapshot: true, UsageStatus: "known", UsageModel: "child-model", Input: 500, Output: 30, CacheRead: 100, CostUSD: 0.5, Reasoning: &r}
	after := usageAction(t, m.handle(child))
	if *after.InputTokens != 160 || *after.OutputTokens != 20 {
		t.Fatal("child overwrote context window")
	}
	// Replace the child's subtotal, not add its entire total a second time.
	child.Input = 700
	child.Output = 40
	child.CostUSD = 0.7
	after = usageAction(t, m.handle(child))
	compaction := zotrpc.Event{Type: "usage", UsageID: "usage/c/2", UsageStatus: "known", UsageModel: "root-model", Auxiliary: true, Input: 200, Output: 5, CostUSD: 0.2, Reasoning: &r}
	after = usageAction(t, m.handle(compaction))
	if *after.InputTokens != 160 {
		t.Fatal("compaction overwrote context")
	}
	last := zotrpc.Event{Type: "usage", UsageID: "usage/c/3", UsageStatus: "known", UsageModel: "root-model", Input: 80, CacheRead: 20, Output: 10, CostUSD: 0.3, Reasoning: &r}
	after = usageAction(t, m.handle(last))
	if *after.InputTokens != 100 || *after.OutputTokens != 10 || *after.CacheReadTokens != 20 {
		t.Fatalf("latest context %+v", after)
	}
	meta := usageMeta(t, after)
	if meta["inputTokens"] != float64(1260) || meta["outputTokens"] != float64(75) || meta["cacheWriteTokens"] != float64(10) || meta["costComplete"] != true {
		t.Fatalf("totals %v", meta)
	}
	if cost := meta["costUSD"].(float64); cost < 1.29999 || cost > 1.30001 {
		t.Fatalf("cost %v", cost)
	}
	context := meta["context"].(map[string]any)
	if context["inputTokens"] != float64(100) || context["percentage"] != float64(10) {
		t.Fatalf("context %v", context)
	}
	var all, direct []turnTokenTotal
	_ = json.Unmarshal(after.Meta["turnTokenTotals"], &all)
	_ = json.Unmarshal(after.Meta["directTurnTokenTotals"], &direct)
	if len(all) != 2 || len(direct) != 1 || direct[0].Input != 460 || direct[0].Output != 35 {
		t.Fatalf("model totals all=%+v direct=%+v", all, direct)
	}
	if got := m.handle(last); len(got) != 0 {
		t.Fatal("replayed ledger row counted twice")
	}
	if got := m.handle(child); len(got) != 0 {
		t.Fatal("duplicate child subtotal emitted")
	}
	if *initial.InputTokens != 160 || *initial.OutputTokens != 20 || usageMeta(t, initial)["inputTokens"] != float64(160) {
		t.Fatal("published action mutated")
	}
	if _, ok := after.Meta["cost"]; ok {
		t.Fatal("USD mislabeled as model multiplier")
	}
	if _, ok := after.Meta["copilotUsage"]; ok {
		t.Fatal("fabricated Copilot billing")
	}
}
func TestUnknownAndRestoredUsageNotReportedAsZeroCost(t *testing.T) {
	m := newTurnMapper("turn", time.Now(), "", "model")
	u := usageAction(t, m.handle(zotrpc.Event{Type: "usage", UsageID: "unknown", UsageStatus: "unknown", Unknown: 1}))
	meta := usageMeta(t, u)
	if meta["costComplete"] != false || meta["unknownAttempts"] != float64(1) || u.InputTokens != nil {
		t.Fatalf("unknown %v %+v", meta, u)
	}
	if _, ok := meta["costUSD"]; ok {
		t.Fatal("unknown cost presented as zero")
	}
	m = newTurnMapper("restored", time.Now(), "", "model")
	u = usageAction(t, m.handle(zotrpc.Event{Type: "usage", UsageID: "history/root", UsageIncomplete: true}))
	meta = usageMeta(t, u)
	if meta["historyIncomplete"] != true || meta["tokensComplete"] != false || meta["costComplete"] != false {
		t.Fatalf("restored %v", meta)
	}
	// Gaps can be cleared without billing them as model attempts.
	m = newTurnMapper("gap", time.Now(), "", "model")
	m.handle(zotrpc.Event{Type: "usage", UsageID: "monitor/child", UsageSnapshot: true, UsageIncomplete: true})
	u = usageAction(t, m.handle(zotrpc.Event{Type: "usage", UsageID: "monitor/child", UsageSnapshot: true}))
	if usageMeta(t, u)["costComplete"] != true {
		t.Fatal("recovered gap retained")
	}
}
func TestToolStatusUpdatesInvocationWhileRunningAndBuffersEarly(t *testing.T) {
	m := newTurnMapper("turn", time.Now(), "", "model")
	if got := m.handle(zotrpc.Event{Type: "tool_status", ID: "call", Name: "subagent", Text: "Queued — waiting for service"}); len(got) != 0 {
		t.Fatal("uncommitted tool emitted")
	}
	ready := m.handle(zotrpc.Event{Type: "tool_call", ID: "call", Name: "subagent", Args: json.RawMessage(`{"task":"Implement UI"}`)})
	var message string
	for _, a := range ready {
		if r, ok := a.Value.(*ahptypes.ChatToolCallReadyAction); ok {
			b, _ := json.Marshal(r.InvocationMessage)
			message = string(b)
		}
	}
	if !strings.Contains(message, "Queued") {
		t.Fatalf("ready label %s", message)
	}
	chat := &ahptypes.ChatState{ActiveTurn: &ahptypes.ActiveTurn{Id: "turn"}}
	for _, a := range ready {
		ahp.ApplyActionToChat(chat, a)
	}
	for _, a := range m.handle(zotrpc.Event{Type: "tool_progress", ID: "call", Text: "tests passed"}) {
		ahp.ApplyActionToChat(chat, a)
	}
	updates := m.handle(zotrpc.Event{Type: "tool_status", ID: "call", Text: "Running — lifecycle tests (turn 11)"})
	if len(updates) != 2 {
		t.Fatalf("update %+v", updates)
	}
	d, ok := updates[0].Value.(*ahptypes.ChatToolCallReadyAction)
	if !ok || d.Confirmed == nil {
		t.Fatalf("unsafe refresh %+v", updates)
	}
	for _, a := range updates {
		ahp.ApplyActionToChat(chat, a)
	}
	part := chat.ActiveTurn.ResponseParts[0].Value.(*ahptypes.ToolCallResponsePart)
	running, ok := part.ToolCall.Value.(*ahptypes.ToolCallRunningState)
	if !ok {
		t.Fatal("status refresh requested approval")
	}
	wire, _ := json.Marshal(running.InvocationMessage)
	if !strings.Contains(string(wire), "lifecycle tests") || running.Content[0].Value.(*ahptypes.ToolResultTextContent).Text != "tests passed" {
		t.Fatalf("status/content not applied: %s %+v", wire, running.Content)
	}
	m.handle(zotrpc.Event{Type: "tool_result", ID: "call"})
	if got := m.handle(zotrpc.Event{Type: "tool_status", ID: "call", Text: "late"}); len(got) != 0 {
		t.Fatal("late status reopened completed call")
	}
}
func TestBoundedProgressPreservesEveryChildStateHeader(t *testing.T) {
	m := newTurnMapper("turn", time.Now(), "", "model")
	m.handle(zotrpc.Event{Type: "tool_call", ID: "call", Name: "subagent"})
	for _, id := range []string{"child-a", "child-b", "child-c"} {
		m.handle(zotrpc.Event{Type: "tool_progress", ID: "call", ProgressSource: id, ProgressSnapshot: true, Text: "[" + id + "] Running\n" + strings.Repeat("output\n", 1800)})
	}
	text := m.tools["call"].rendered
	// The projection itself bounds each contribution and keeps its header.
	if len(text) > maxProgressBytes {
		t.Fatalf("unbounded %d", len(text))
	}
	for _, id := range []string{"child-a", "child-b", "child-c"} {
		if !strings.Contains(text, "["+id+"] Running") {
			t.Fatalf("lost %s header", id)
		}
	}
}
