package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/dariopb/zot-ahp/internal/agentusage"
	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// ModelCapabilities describes advertised metadata, not guessed capabilities.
// A nil SupportsVision means unknown; explicit false means no image input.
type ModelCapabilities struct {
	Input             []string `json:"input,omitempty"`
	SupportsVision    *bool    `json:"supportsVision,omitempty"`
	SupportsReasoning bool     `json:"supportsReasoning"`
}

func modelCapabilities(m zotrpc.Model) ModelCapabilities {
	c := ModelCapabilities{Input: append([]string(nil), m.Input...), SupportsReasoning: m.Reasoning}
	if m.SupportsVision != nil {
		v := *m.SupportsVision
		c.SupportsVision = &v
	} else if len(m.Input) > 0 {
		v := false
		for _, input := range m.Input {
			if strings.EqualFold(input, "image") {
				v = true
			}
		}
		c.SupportsVision = &v
	}
	return c
}

func modelInfo(m zotrpc.Model, reasoning string) ahptypes.SessionModelInfo {
	info := ahptypes.SessionModelInfo{Id: m.ID, Provider: Provider, Name: m.DisplayName}
	if info.Name == "" {
		info.Name = m.ID
	}
	if m.ContextWindow > 0 {
		v := m.ContextWindow
		info.MaxContextWindow = &v
	}
	if m.MaxOutput > 0 {
		v := m.MaxOutput
		info.MaxOutputTokens = &v
	}
	if m.Reasoning {
		info.ConfigSchema = reasoningSchema(reasoning)
	}
	if m.Provider != "" {
		v := m.Provider
		info.Vendor = &v
	}
	caps := modelCapabilities(m)
	info.SupportsVision = caps.SupportsVision
	if len(caps.Input) > 0 {
		input, _ := json.Marshal(caps.Input)
		info.Meta = map[string]json.RawMessage{"input": input}
	}
	return info
}

// currentModelLocked reports the running configuration, never the unsent draft.
func (b *Bridge) currentModelLocked(s *session) (*ahptypes.SessionModelInfo, *ModelCapabilities) {
	if s.model == "" {
		return nil, nil
	}
	for _, m := range s.models {
		if m.ID == s.model && (s.provider == "" || m.Provider == s.provider) {
			info, caps := modelInfo(m, s.reasoning), modelCapabilities(m)
			return &info, &caps
		}
	}
	info := modelInfo(zotrpc.Model{ID: s.model, Provider: s.provider}, s.reasoning)
	return &info, nil
}

func (b *Bridge) publishModelStateLocked(s *session) {
	model, caps := b.currentModelLocked(s)
	value, _ := json.Marshal(struct {
		Model        *ahptypes.SessionModelInfo `json:"model,omitempty"`
		Capabilities *ModelCapabilities         `json:"capabilities,omitempty"`
		Reasoning    string                     `json:"reasoning"`
		Usage        *zotrpc.Accounting         `json:"usage,omitempty"`
	}{model, caps, s.reasoning, s.accounting})
	st := b.host.SessionLocked(s.uri)
	if s.contextUsage != nil && s.contextUsage.Model != "" && s.contextUsage.Model != s.model {
		s.contextUsage = nil
	}
	var contextValue json.RawMessage
	if s.contextUsage != nil {
		contextValue, _ = json.Marshal(s.contextUsage)
	}
	if bytes.Equal(st.Meta["zot"], value) && bytes.Equal(st.Meta[agentusage.ContextKey], contextValue) {
		return
	}
	meta := make(map[string]json.RawMessage, len(st.Meta)+1)
	for k, v := range st.Meta {
		meta[k] = v
	}
	meta["zot"] = value
	if contextValue != nil {
		meta[agentusage.ContextKey] = contextValue
	} else {
		delete(meta, agentusage.ContextKey)
	}
	b.host.DispatchLocked(s.uri, ahptypes.StateAction{Value: &ahptypes.SessionMetaChangedAction{
		Type: ahptypes.ActionTypeSessionMetaChanged, Meta: meta,
	}})
}

func (b *Bridge) refreshModelsLocked(s *session) {
	c, gen, provider := s.zot, s.gen, s.provider
	if c == nil {
		return
	}
	s.cmds <- func() {
		ctx, cancel := context.WithTimeout(b.ctx, 30*time.Second)
		defer cancel()
		models, err := c.GetModels(ctx)
		b.host.Do(func() {
			if b.closing || s.disposed || s.gen != gen || s.zot != c || s.provider != provider {
				return
			}
			if err != nil {
				b.logf("session %s: could not refresh model capabilities: %v", s.uri, err)
				return
			}
			s.models = models
			b.setContextWindowLocked(s)
			b.publishModelsLocked(s)
			b.publishModelStateLocked(s)
		})
	}
}

func (b *Bridge) publishModelsLocked(s *session) {
	if len(s.models) == 0 {
		return
	}
	root := b.host.RootLocked()
	agents := append([]ahptypes.AgentInfo(nil), root.Agents...)
	updated := AgentInfo(zotrpc.State{Provider: s.provider, Model: s.model, Reasoning: s.reasoning}, s.models)
	if b.opts.AgentName != "" {
		updated.DisplayName = b.opts.AgentName
	}
	for i, agent := range agents {
		if agent.Provider != Provider {
			continue
		}
		seen := map[string]bool{}
		for _, m := range updated.Models {
			seen[m.Id] = true
		}
		for _, m := range agent.Models {
			if !seen[m.Id] {
				updated.Models = append(updated.Models, m)
			}
		}
		agents[i] = updated
		b.host.DispatchLocked(ahphost.RootURI, ahptypes.StateAction{Value: &ahptypes.RootAgentsChangedAction{Type: ahptypes.ActionTypeRootAgentsChanged, Agents: agents}})
		return
	}
	agents = append(agents, updated)
	b.host.DispatchLocked(ahphost.RootURI, ahptypes.StateAction{Value: &ahptypes.RootAgentsChangedAction{Type: ahptypes.ActionTypeRootAgentsChanged, Agents: agents}})
}
