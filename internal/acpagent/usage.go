package acpagent

import (
	"encoding/json"

	"github.com/dariopb/perch/internal/agentusage"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const maxTokenCount int64 = 1<<53 - 1

type tokenCounts struct {
	Input  *int64 `json:"inputTokens"`
	Output *int64 `json:"outputTokens"`
	Cached *int64 `json:"cachedTokens"`
}

func validTokenCount(n int64) bool { return n >= 0 && n <= maxTokenCount }

func promptUsage(u *ahptypes.UsageInfo) object {
	if u == nil {
		return nil
	}
	var zot struct {
		TokensComplete *bool  `json:"tokensComplete"`
		CacheRead      *int64 `json:"cacheReadTokens"`
		CacheWrite     *int64 `json:"cacheWriteTokens"`
		Reasoning      *int64 `json:"reasoningTokens"`
	}
	if raw := u.Meta["zot"]; len(raw) != 0 {
		if json.Unmarshal(raw, &zot) != nil || zot.TokensComplete != nil && !*zot.TokensComplete {
			return nil
		}
	}
	var rows []tokenCounts
	if raw := u.Meta["turnTokenTotals"]; len(raw) != 0 {
		if json.Unmarshal(raw, &rows) != nil || len(rows) == 0 {
			return nil
		}
	} else {
		rows = []tokenCounts{{Input: u.InputTokens, Output: u.OutputTokens, Cached: u.CacheReadTokens}}
	}
	var input, output, cached int64
	cacheKnown := true
	for _, row := range rows {
		if row.Input == nil || row.Output == nil || !validTokenCount(*row.Input) || !validTokenCount(*row.Output) {
			return nil
		}
		input += *row.Input
		output += *row.Output
		if input+output > maxTokenCount {
			return nil
		}
		if row.Cached == nil || *row.Cached < 0 || *row.Cached > *row.Input {
			cacheKnown = false
		} else {
			cached += *row.Cached
		}
	}
	usage := object{"inputTokens": input, "outputTokens": output, "totalTokens": input + output}
	if zot.CacheRead != nil && zot.CacheWrite != nil &&
		validTokenCount(*zot.CacheRead) && validTokenCount(*zot.CacheWrite) && *zot.CacheRead+*zot.CacheWrite <= input {
		usage["cachedReadTokens"], usage["cachedWriteTokens"] = *zot.CacheRead, *zot.CacheWrite
	} else if cacheKnown {
		usage["cachedReadTokens"] = cached
	}
	if zot.Reasoning != nil && *zot.Reasoning >= 0 && *zot.Reasoning <= output {
		usage["thoughtTokens"] = *zot.Reasoning
	}
	return usage
}

func sessionUsage(st *ahptypes.SessionState) object {
	var context struct {
		agentusage.ContextUsage
		Used *int64 `json:"usedTokens"`
	}
	if json.Unmarshal(st.Meta[agentusage.ContextKey], &context) != nil ||
		context.Scope != agentusage.RootConversation ||
		context.Measurement != agentusage.CurrentContext && context.Measurement != agentusage.LastModelRequest ||
		context.Used == nil || !validTokenCount(*context.Used) || context.MaxTokens <= 0 || !validTokenCount(context.MaxTokens) {
		return nil
	}
	update := object{"sessionUpdate": "usage_update", "used": *context.Used, "size": context.MaxTokens,
		"_meta": object{"perch.contextMeasurement": context.Measurement}}
	var zot struct {
		Usage struct {
			Scope        string   `json:"scope"`
			Cost         *float64 `json:"knownCostUSD"`
			Known        int      `json:"knownAttempts"`
			CostComplete bool     `json:"costComplete"`
		} `json:"usage"`
	}
	if json.Unmarshal(st.Meta["zot"], &zot) == nil && zot.Usage.Scope == agentusage.RootConversation &&
		zot.Usage.CostComplete && zot.Usage.Known > 0 && zot.Usage.Cost != nil && *zot.Usage.Cost >= 0 {
		update["cost"] = object{"amount": *zot.Usage.Cost, "currency": "USD"}
	}
	return update
}

func (s *server) emitSessionUsage(a *session, st *ahptypes.SessionState) {
	if update := sessionUsage(st); update != nil {
		s.update(a.id, update)
	}
}
