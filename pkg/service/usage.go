package service

import (
	"encoding/json"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const maxPublicTokens int64 = 1<<53 - 1

func publicContextUsage(session *ahptypes.SessionState) *model.ContextUsage {
	raw := session.Meta["contextUsage"]
	var data struct {
		UsedTokens  *int64 `json:"usedTokens"`
		MaxTokens   *int64 `json:"maxTokens"`
		Scope       string `json:"scope"`
		Measurement string `json:"measurement"`
	}
	if len(raw) == 0 || len(raw) > 4096 || json.Unmarshal(raw, &data) != nil ||
		data.Scope != "rootConversation" || (data.Measurement != "currentContext" && data.Measurement != "lastModelRequest") ||
		!publicTokenCount(data.UsedTokens) || !publicTokenCount(data.MaxTokens) || *data.MaxTokens == 0 {
		return nil
	}
	return &model.ContextUsage{UsedTokens: *data.UsedTokens, MaxTokens: *data.MaxTokens, Measurement: data.Measurement}
}

func publicTokenCount(n *int64) bool {
	return n != nil && *n >= 0 && *n <= maxPublicTokens
}

func publicTokenUsage(usage *ahptypes.UsageInfo) *model.TokenUsage {
	if usage == nil {
		return nil
	}
	var totals []struct {
		Input  *int64 `json:"inputTokens"`
		Output *int64 `json:"outputTokens"`
	}
	raw := usage.Meta["turnTokenTotals"]
	if len(raw) > 0 && len(raw) <= 64<<10 && json.Unmarshal(raw, &totals) == nil && len(totals) > 0 {
		out := &model.TokenUsage{Scope: "turn"}
		valid := true
		for _, total := range totals {
			if !publicTokenCount(total.Input) || !publicTokenCount(total.Output) ||
				out.InputTokens > maxPublicTokens-*total.Input || out.OutputTokens > maxPublicTokens-*total.Output {
				valid = false
				break
			}
			out.InputTokens += *total.Input
			out.OutputTokens += *total.Output
		}
		if valid {
			return out
		}
	}
	if publicTokenCount(usage.InputTokens) && publicTokenCount(usage.OutputTokens) {
		return &model.TokenUsage{InputTokens: *usage.InputTokens, OutputTokens: *usage.OutputTokens, Scope: "lastRequest"}
	}
	return nil
}

func chatTokenUsage(chat *ahptypes.ChatState) map[string]model.TokenUsage {
	out := map[string]model.TokenUsage{}
	for _, turn := range chat.Turns {
		if usage := publicTokenUsage(turn.Usage); usage != nil {
			out[turn.Id] = *usage
		}
	}
	if turn := chat.ActiveTurn; turn != nil {
		delete(out, turn.Id)
		if usage := publicTokenUsage(turn.Usage); usage != nil {
			out[turn.Id] = *usage
		}
	}
	return out
}
