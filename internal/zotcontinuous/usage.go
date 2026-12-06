package zotcontinuous

import (
	"encoding/json"
	"strings"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

type tokenUsage struct {
	Input          int64   `json:"input_tokens"`
	Output         int64   `json:"output_tokens"`
	CacheRead      int64   `json:"cache_read_tokens"`
	CacheWrite     int64   `json:"cache_write_tokens"`
	Reasoning      int64   `json:"reasoning_tokens"`
	ReasoningKnown bool    `json:"reasoning_tokens_known"`
	CostUSD        float64 `json:"cost_usd"`
}
type usageTotals struct {
	Usage   tokenUsage `json:"usage"`
	Known   int        `json:"known"`
	Unknown int        `json:"unknown"`
}
type usageRecord struct {
	ConversationID string     `json:"conversation_id"`
	RunID          string     `json:"run_id"`
	Model          string     `json:"model"`
	Status         string     `json:"status"`
	Source         string     `json:"source"`
	Tool           string     `json:"tool"`
	Usage          tokenUsage `json:"usage"`
}

func (u usageTotals) accounting() *zotrpc.Accounting {
	return &zotrpc.Accounting{Scope: "rootConversation", Input: u.Usage.Input + u.Usage.CacheRead + u.Usage.CacheWrite, UncachedInput: u.Usage.Input, Output: u.Usage.Output, CacheRead: u.Usage.CacheRead, CacheWrite: u.Usage.CacheWrite, CostUSD: u.Usage.CostUSD, Known: u.Known, Unknown: u.Unknown, CostComplete: u.Unknown == 0}
}
func (u usageTotals) event(id, model string) zotrpc.Event {
	ev := zotrpc.Event{Type: "usage", UsageID: id, UsageSnapshot: true, UsageModel: model, UsageStatus: "known", Unknown: u.Unknown, Input: u.Usage.Input, Output: u.Usage.Output, CacheRead: u.Usage.CacheRead, CacheWrite: u.Usage.CacheWrite, CostUSD: u.Usage.CostUSD}
	if u.Usage.ReasoningKnown {
		n := u.Usage.Reasoning
		ev.Reasoning = &n
	}
	return ev
}
func (u *usageTotals) add(r usageRecord) {
	if r.Status != "known" {
		u.Unknown++
		return
	}
	u.Known++
	u.Usage.Input += r.Usage.Input
	u.Usage.Output += r.Usage.Output
	u.Usage.CacheRead += r.Usage.CacheRead
	u.Usage.CacheWrite += r.Usage.CacheWrite
	u.Usage.CostUSD += r.Usage.CostUSD
	if u.Known == 1 {
		u.Usage.ReasoningKnown = r.Usage.ReasoningKnown
	} else {
		u.Usage.ReasoningKnown = u.Usage.ReasoningKnown && r.Usage.ReasoningKnown
	}
	u.Usage.Reasoning += r.Usage.Reasoning
}

// usageOperations is scoped and applied after the same commit's task/chain
// updates. Cursor deduplication is performed by the owning watch projector.
func usageOperations(ops []operation, conversation string, totals *usageTotals, root bool) []zotrpc.Event {
	var out []zotrpc.Event
	for _, op := range ops {
		if op.Delete || !strings.HasPrefix(op.Key, "usage/"+conversation+"/") {
			continue
		}
		var r usageRecord
		if json.Unmarshal(op.Value, &r) != nil || r.ConversationID != conversation {
			continue
		}
		totals.add(r)
		if !root {
			continue
		}
		ev := zotrpc.Event{Type: "usage", UsageID: op.Key, UsageStatus: r.Status, UsageModel: r.Model, Input: r.Usage.Input, Output: r.Usage.Output, CacheRead: r.Usage.CacheRead, CacheWrite: r.Usage.CacheWrite, CostUSD: r.Usage.CostUSD, Auxiliary: r.Source == "tool" || r.Tool == "compaction"}
		if r.Status != "known" {
			ev.Input = 0
			ev.Output = 0
			ev.CacheRead = 0
			ev.CacheWrite = 0
			ev.CostUSD = 0
			ev.Unknown = 1
		} else {
			if r.Usage.ReasoningKnown {
				n := r.Usage.Reasoning
				ev.Reasoning = &n
			}
			if !ev.Auxiliary {
				n := r.Usage.Input + r.Usage.CacheRead + r.Usage.CacheWrite
				ev.ContextTokens = &n
			}
		}
		out = append(out, ev)
	}
	return out
}
