package copilotbridge

import (
	"encoding/json"
	"reflect"
	"sort"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const maxUsageTokens int64 = 1<<53 - 1

type contextUsage struct {
	UsedTokens int64 `json:"usedTokens"`
	MaxTokens  int64 `json:"maxTokens"`
}

type tokenTotal struct {
	Model        string `json:"model"`
	InputTokens  int64  `json:"inputTokens"`
	OutputTokens int64  `json:"outputTokens"`
	CachedTokens *int64 `json:"cachedTokens,omitempty"`
}

type usageCounts struct {
	Model           string `json:"model"`
	InputTokens     *int64 `json:"inputTokens"`
	OutputTokens    *int64 `json:"outputTokens"`
	CacheReadTokens *int64 `json:"cacheReadTokens"`
	Accounting      struct {
		SourceSessionID string `json:"sourceSessionId"`
		UsageID         string `json:"usageId"`
	} `json:"accounting"`
}

func validUsageCount(n *int64) bool {
	return n == nil || *n >= 0 && *n <= maxUsageTokens
}

func (b *Bridge) usageEvent(s *session, raw json.RawMessage) error {
	var event struct {
		SessionID string          `json:"sessionId"`
		Type      string          `json:"type"`
		ID        string          `json:"id"`
		AgentID   string          `json:"agentId"`
		Data      json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		b.opts.Logf("copilot usage notification contained an invalid event")
		return err
	}
	b.host.Do(func() {
		if s.disposed || b.closing || event.SessionID == "" || s.record.SessionID != "" && event.SessionID != s.record.SessionID {
			return
		}
		switch event.Type {
		case "session.usage_info":
			if event.AgentID != "" {
				return
			}
			var data struct {
				CurrentTokens *int64 `json:"currentTokens"`
				TokenLimit    *int64 `json:"tokenLimit"`
			}
			if json.Unmarshal(event.Data, &data) != nil || data.CurrentTokens == nil || data.TokenLimit == nil ||
				!validUsageCount(data.CurrentTokens) || !validUsageCount(data.TokenLimit) || *data.TokenLimit == 0 {
				b.opts.Logf("copilot context usage update contained invalid token counts")
				return
			}
			current := &contextUsage{UsedTokens: *data.CurrentTokens, MaxTokens: *data.TokenLimit}
			if !reflect.DeepEqual(s.contextUsage, current) {
				s.contextUsage = current
				b.publishMetadata(s)
			}
		case "assistant.usage":
			if s.turn == "" {
				return
			}
			var data usageCounts
			if json.Unmarshal(event.Data, &data) != nil || data.InputTokens == nil || data.OutputTokens == nil ||
				!validUsageCount(data.InputTokens) || !validUsageCount(data.OutputTokens) || !validUsageCount(data.CacheReadTokens) ||
				data.CacheReadTokens != nil && *data.CacheReadTokens > *data.InputTokens {
				b.opts.Logf("copilot model usage update contained invalid token counts")
				return
			}
			key := event.ID
			if data.Accounting.UsageID != "" {
				key = data.Accounting.SourceSessionID + "/" + data.Accounting.UsageID
			}
			if s.usageSeen == nil {
				s.usageSeen = map[string]bool{}
				s.usageTotals = map[string]tokenTotal{}
			}
			if key != "" && s.usageSeen[key] {
				return
			}
			total, seenModel := s.usageTotals[data.Model]
			if total.InputTokens > maxUsageTokens-*data.InputTokens || total.OutputTokens > maxUsageTokens-*data.OutputTokens {
				b.opts.Logf("copilot model usage totals exceeded the supported range")
				return
			}
			if key != "" {
				s.usageSeen[key] = true
			}
			total.Model = data.Model
			// Copilot inputTokens already includes cache reads and writes.
			total.InputTokens += *data.InputTokens
			total.OutputTokens += *data.OutputTokens
			if data.CacheReadTokens == nil {
				total.CachedTokens = nil
			} else if !seenModel {
				total.CachedTokens = data.CacheReadTokens
			} else if total.CachedTokens != nil {
				cached := *total.CachedTokens + *data.CacheReadTokens
				total.CachedTokens = &cached
			}
			s.usageTotals[data.Model] = total
			if event.AgentID == "" {
				s.latestUsage = &data
			}
			usage := ahptypes.UsageInfo{}
			if latest := s.latestUsage; latest != nil {
				usage.InputTokens = latest.InputTokens
				usage.OutputTokens = latest.OutputTokens
				usage.CacheReadTokens = latest.CacheReadTokens
				usage.Model = &latest.Model
			}
			totals := make([]tokenTotal, 0, len(s.usageTotals))
			for _, total := range s.usageTotals {
				totals = append(totals, total)
			}
			sort.Slice(totals, func(i, j int) bool { return totals[i].Model < totals[j].Model })
			encoded, _ := json.Marshal(totals)
			usage.Meta = map[string]json.RawMessage{"turnTokenTotals": encoded}
			b.emit(s, "chat/usage", map[string]any{"turnId": s.turn, "usage": usage})
		}
	})
	return nil
}
