package bridge

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/dariopb/zot-ahp/internal/agentusage"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func (m *turnMapper) toolStatus(ev zotrpc.Event) []ahptypes.StateAction {
	if ev.ID == "" {
		return nil
	}
	t := m.tool(ev.ID, ev.Name)
	if t == nil || t.done {
		return nil
	}
	updates := ev.ToolMeta
	if t.childURI != "" {
		updates = make(map[string]json.RawMessage, len(ev.ToolMeta)+1)
		for k, v := range ev.ToolMeta {
			updates[k] = v
		}
		updates["progressMessage"], _ = json.Marshal(ev.Text)
	}
	meta, changed := mergeToolMeta(t.meta, updates)
	if t.status == ev.Text && !changed {
		return nil
	}
	t.meta = meta
	t.status = tail(ev.Text, 1024)
	if !t.ready {
		return nil
	}
	// The pinned reducer ignores toolCallDelta for running calls. A confirmed
	// ready refresh updates the invocation without requesting approval. It
	// replaces running state, so immediately restore the current content.
	confirmed := ahptypes.ToolCallConfirmationReasonSetting
	out := []ahptypes.StateAction{act(&ahptypes.ChatToolCallReadyAction{TurnId: m.turnID, ToolCallId: ev.ID, InvocationMessage: ahptypes.NewStringOrMarkdownPlain(t.status), Confirmed: &confirmed, Meta: t.meta})}
	t.rendered = ""
	t.linkRendered = false
	return append(out, m.flushProgress(ev.ID, t)...)
}

type turnTokenTotal struct {
	Model  string `json:"model"`
	Input  int64  `json:"inputTokens"`
	Cached int64  `json:"cachedTokens"`
	Output int64  `json:"outputTokens"`
}

func addTokenTotal(totals map[string]turnTokenTotal, model string, u zotrpc.Event) {
	t := totals[model]
	t.Model = model
	t.Input += u.Input + u.CacheRead + u.CacheWrite
	t.Cached += u.CacheRead
	t.Output += u.Output
	totals[model] = t
}
func sortedTokenTotals(totals map[string]turnTokenTotal) []turnTokenTotal {
	out := make([]turnTokenTotal, 0, len(totals))
	for _, v := range totals {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	return out
}

// Native usage fields describe the latest root model request (context-window
// occupancy). VS Code reads _meta.turnTokenTotals for whole-turn consumption.
// Ledger row IDs dedupe replay; child subtotal snapshots replace contributions.
// USD cost is NOT VS Code's "cost" model multiplier or Copilot's nano-AIU.
func (m *turnMapper) reportUsage(ev zotrpc.Event) []ahptypes.StateAction {
	id := ev.UsageID
	if id == "" {
		m.usageSeq++
		id = fmt.Sprintf("rpc/%d", m.usageSeq)
	}
	if previous, ok := m.usageReports[id]; ok {
		if !ev.UsageSnapshot || reflect.DeepEqual(previous, ev) {
			return nil
		}
	}
	m.usageReports[id] = ev
	if !ev.Auxiliary && !ev.UsageSnapshot && !ev.UsageIncomplete {
		if ev.UsageStatus == "" || ev.UsageStatus == "known" {
			copy := ev
			m.latestRoot = &copy
			n := ev.Input + ev.CacheRead + ev.CacheWrite
			m.contextTokens = &n
		} else {
			m.latestRoot = nil
			m.contextTokens = nil
		}
	}
	var input, output, read, write, reasoning, uncached int64
	var cost float64
	unknown := 0
	incomplete := false
	reasoningKnown := true
	totals := map[string]turnTokenTotal{}
	direct := map[string]turnTokenTotal{}
	ids := make([]string, 0, len(m.usageReports))
	for id := range m.usageReports {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		u := m.usageReports[id]
		if u.UsageIncomplete {
			incomplete = true
			continue
		}
		if strings.HasPrefix(id, "monitor/") {
			continue
		}
		unknown += u.Unknown
		if u.UsageStatus != "" && u.UsageStatus != "known" {
			if u.Unknown == 0 {
				unknown++
			}
			reasoningKnown = false
			continue
		}
		uncached += u.Input
		input += u.Input + u.CacheRead + u.CacheWrite
		output += u.Output
		read += u.CacheRead
		write += u.CacheWrite
		cost += u.CostUSD
		if u.Reasoning == nil {
			reasoningKnown = false
		} else {
			reasoning += *u.Reasoning
		}
		model := u.UsageModel
		if model == "" {
			if u.UsageSnapshot {
				model = "unknown"
			} else {
				model = m.model
			}
		}
		if model == "" {
			model = "unknown"
		}
		addTokenTotal(totals, model, u)
		if !u.UsageSnapshot {
			addTokenTotal(direct, model, u)
		}
	}
	complete := unknown == 0 && !incomplete
	meta := map[string]any{"scope": "turnWithDescendants", "inputTokens": input, "outputTokens": output, "cacheReadTokens": read, "uncachedInputTokens": uncached, "cacheWriteTokens": write, "knownCostUSD": cost, "unknownAttempts": unknown, "costComplete": complete, "tokensComplete": complete, "historyIncomplete": incomplete}
	if complete {
		meta["costUSD"] = cost
	}
	if reasoningKnown && complete {
		meta["reasoningTokens"] = reasoning
	}
	if m.contextTokens != nil {
		context := map[string]any{"inputTokens": *m.contextTokens, "scope": "rootConversation", "measurement": "lastModelRequest"}
		if m.contextWindow > 0 {
			context["maxTokens"] = m.contextWindow
			context["percentage"] = float64(*m.contextTokens) * 100 / float64(m.contextWindow)
		}
		meta["context"] = context
	}
	raw, _ := json.Marshal(meta)
	allRaw, _ := json.Marshal(sortedTokenTotals(totals))
	directRaw, _ := json.Marshal(sortedTokenTotals(direct))
	// Fresh pointers and maps keep previously published actions immutable.
	m.usage = ahptypes.UsageInfo{Meta: map[string]json.RawMessage{"zot": raw, "turnTokenTotals": allRaw, "directTurnTokenTotals": directRaw}}
	if u := m.latestRoot; u != nil {
		prompt := u.Input + u.CacheRead + u.CacheWrite
		out := u.Output
		cached := u.CacheRead
		m.usage.InputTokens = &prompt
		m.usage.OutputTokens = &out
		m.usage.CacheReadTokens = &cached
		model := u.UsageModel
		if model == "" {
			model = m.model
		}
		if model != "" {
			m.usage.Model = &model
		}
	}
	m.hasUsage = true
	return []ahptypes.StateAction{act(&ahptypes.ChatUsageAction{TurnId: m.turnID, Usage: m.usage})}
}

func (b *Bridge) setContextWindowLocked(s *session) {
	if s.mapper == nil {
		return
	}
	s.mapper.contextWindow = 0
	for _, model := range s.models {
		if model.ID == s.mapper.model && (s.provider == "" || model.Provider == s.provider) {
			s.mapper.contextWindow = model.ContextWindow
			return
		}
	}
}

func (b *Bridge) captureContextUsageLocked(s *session) {
	m := s.mapper
	if m == nil || !m.hasUsage {
		return
	}
	s.contextUsage = nil
	if m.contextTokens == nil {
		return
	}
	const maxTokens = 1<<53 - 1
	if *m.contextTokens < 0 || *m.contextTokens > maxTokens || m.contextWindow < 0 || m.contextWindow > maxTokens {
		b.logf("session %s: invalid context usage measurement", s.uri)
		return
	}
	s.contextUsage = &agentusage.ContextUsage{
		UsedTokens: *m.contextTokens, MaxTokens: m.contextWindow,
		Scope: agentusage.RootConversation, Measurement: agentusage.LastModelRequest, Model: m.model,
	}
}
