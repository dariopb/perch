package zotcontinuous

import (
	"encoding/json"
	"testing"
)

func TestUsageWireIncludesCacheWritesReasoningCostsAndUnknownAttempts(t *testing.T) {
	ops := []operation{
		{Key: "usage/c/1", Value: json.RawMessage(`{"conversation_id":"c","run_id":"r","status":"known","source":"model","model":"model","usage":{"input_tokens":100,"output_tokens":20,"cache_read_tokens":50,"cache_write_tokens":10,"reasoning_tokens":7,"reasoning_tokens_known":true,"cost_usd":0.25}}`)},
		{Key: "usage/c/2", Value: json.RawMessage(`{"conversation_id":"c","run_id":"r","status":"unknown","source":"model","usage":{"input_tokens":999,"cost_usd":99}}`)},
		{Key: "usage/c/3", Value: json.RawMessage(`{"conversation_id":"c","run_id":"r","status":"known","source":"tool","usage":{"input_tokens":5,"output_tokens":2,"cost_usd":0.1}}`)},
		{Key: "usage/foreign/1", Value: json.RawMessage(`{"conversation_id":"foreign","status":"known","usage":{"input_tokens":999999}}`)},
	}
	var totals usageTotals
	events := usageOperations(ops, "c", &totals, true)
	if len(events) != 3 {
		t.Fatalf("events %+v", events)
	}
	first := events[0]
	if first.CacheWrite != 10 || first.Reasoning == nil || *first.Reasoning != 7 || first.CostUSD != 0.25 || first.ContextTokens == nil || *first.ContextTokens != 160 || first.UsageID != "usage/c/1" {
		t.Fatalf("wire %+v", first)
	}
	if events[1].Unknown != 1 || events[1].Input != 0 || events[1].CostUSD != 0 || events[1].ContextTokens != nil {
		t.Fatalf("unknown %+v", events[1])
	}
	if !events[2].Auxiliary {
		t.Fatal("tool usage changed context")
	}
	a := totals.accounting()
	if a.Input != 165 || a.Output != 22 || a.Known != 2 || a.Unknown != 1 || a.CostComplete || a.Scope != "rootConversation" {
		t.Fatalf("accounting %+v", a)
	}
}
func TestRootUsageSnapshotIsNotMisattributedToRestoredTurn(t *testing.T) {
	s := activeSnapshot(Task{ID: "g", ConversationID: "c", Kind: "zot.generation", State: "running", Phase: "request"})
	s.Usage = &usageTotals{Usage: tokenUsage{Input: 9999, CostUSD: 10}, Known: 100}
	history := (&Client{initial: s}).History()
	accounting, incomplete := false, false
	for _, ev := range history {
		if ev.Type == "accounting" {
			accounting = true
			if ev.Accounting.Input != 9999 {
				t.Fatalf("snapshot %+v", ev)
			}
		}
		if ev.Type == "usage" {
			incomplete = true
			if !ev.UsageIncomplete || ev.Input != 0 {
				t.Fatalf("lifetime assigned to turn %+v", ev)
			}
		}
	}
	if !accounting || !incomplete {
		t.Fatalf("history %+v", history)
	}
}
func TestQueuedSubagentsNameTheirActualDependencies(t *testing.T) {
	service := delegation("service", "c", "r", "s", "child", "implement-service")
	http := delegation("http", "c", "r", "h", "", "implement-http-ui")
	http.Phase = "run"
	http.Checkpoint = json.RawMessage(`{}`)
	http.WaitOn = []string{"service"}
	cli := delegation("cli", "c", "r", "k", "", "implement-cli")
	cli.Phase = "run"
	cli.Checkpoint = json.RawMessage(`{}`)
	cli.WaitOn = []string{"http"}
	a := newActivityState(activeSnapshot(Task{ID: "g", ConversationID: "c", Kind: "zot.generation", State: "waiting"}, service, http, cli), "c")
	if got := a.toolStatus(http); got != "Queued — waiting for implement-service" {
		t.Fatalf("http %s", got)
	}
	if got := a.toolStatus(cli); got != "Queued — waiting for implement-http-ui" {
		t.Fatalf("cli %s", got)
	}
	if len(a.toolEvents()) != 3 || len(a.toolEvents()) != 0 {
		t.Fatal("tool states not deduped")
	}
}
