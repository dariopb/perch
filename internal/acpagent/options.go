package acpagent

import (
	"context"
	"encoding/json"
	"time"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type choice struct {
	Value string `json:"value"`
	Name  string `json:"name"`
}

type configOption struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Category string   `json:"category"`
	Type     string   `json:"type"`
	Current  string   `json:"currentValue"`
	Options  []choice `json:"options"`
}

func (s *server) options(ctx context.Context, st *ahptypes.SessionState) ([]configOption, error) {
	root, err := s.backend.Root(ctx, hostID)
	if err != nil {
		return nil, err
	}
	var catalog []ahptypes.SessionModelInfo
	for _, agent := range root.Agents {
		if agent.Provider == s.provider {
			catalog = agent.Models
			break
		}
	}
	type selection struct {
		Value  string
		Schema ahptypes.ConfigPropertySchema
	}
	var current, reasoning, permissions selection
	if s.provider == "copilot" {
		_ = json.Unmarshal(st.Meta["copilot.model"], &current.Value)
		_ = json.Unmarshal(st.Meta["copilot.reasoning"], &reasoning)
		_ = json.Unmarshal(st.Meta["copilot.permissions"], &permissions)
	} else {
		var zot struct {
			Model     *ahptypes.SessionModelInfo
			Reasoning string
		}
		_ = json.Unmarshal(st.Meta["zot"], &zot)
		if zot.Model != nil {
			current.Value = zot.Model.Id
			reasoning.Value = zot.Reasoning
			if reasoning.Value == "" {
				reasoning.Value = "off"
			}
			if zot.Model.ConfigSchema != nil {
				reasoning.Schema = zot.Model.ConfigSchema.Properties["reasoning"]
			}
		}
	}
	options := []configOption{}
	if current.Value != "" {
		m := configOption{"model", "Model", "model", "select", current.Value, nil}
		seen := map[string]bool{}
		for _, entry := range catalog {
			if entry.Id == "" || seen[entry.Id] {
				continue
			}
			name := entry.Name
			if name == "" {
				name = entry.Id
			}
			seen[entry.Id] = true
			m.Options = append(m.Options, choice{entry.Id, name})
		}
		if !seen[m.Current] {
			m.Options = append(m.Options, choice{m.Current, m.Current})
		}
		options = append(options, m)
	}
	add := func(id, name, category string, state selection) {
		if state.Schema.ReadOnly != nil && *state.Schema.ReadOnly {
			return
		}
		o := configOption{id, name, category, "select", state.Value, nil}
		seen := false
		for i, raw := range state.Schema.Enum {
			var value string
			if json.Unmarshal(raw, &value) != nil {
				continue
			}
			if value == "" && id == "reasoning" {
				value = "off"
			}
			label := value
			if i < len(state.Schema.EnumLabels) && state.Schema.EnumLabels[i] != "" {
				label = state.Schema.EnumLabels[i]
			}
			o.Options = append(o.Options, choice{value, label})
			seen = seen || value == o.Current
		}
		if seen {
			options = append(options, o)
		}
	}
	add("reasoning", "Reasoning", "thought_level", reasoning)
	add("permissions", "Permissions", "mode", permissions)
	return options, nil
}

func (s *server) configure(p packet) (any, error) {
	var in struct{ SessionID, ConfigID, Value, ModelID, ModeID string }
	if json.Unmarshal(p.Params, &in) != nil {
		return nil, invalid("Invalid configuration")
	}
	switch p.Method {
	case "session/set_model":
		in.ConfigID, in.Value = "model", in.ModelID
	case "session/set_mode":
		in.ConfigID, in.Value = "permissions", in.ModeID
	}
	s.mu.Lock()
	a := s.sessions[in.SessionID]
	busy := a != nil && a.turn != nil
	s.mu.Unlock()
	if a == nil || busy {
		return nil, invalid("Session must be open and idle to change options")
	}
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	read := func() ([]configOption, error) {
		st, err := s.backend.Session(ctx, hostID, a.uri)
		if err != nil {
			return nil, err
		}
		return s.options(ctx, st)
	}
	opts, err := read()
	if err != nil {
		return nil, err
	}
	for _, o := range opts {
		if o.ID != in.ConfigID {
			continue
		}
		if o.Current == in.Value {
			return object{"configOptions": opts}, nil
		}
		for _, v := range o.Options {
			if v.Value != in.Value {
				continue
			}
			var patch model.InferenceConfig
			switch o.ID {
			case "model":
				patch.Model = &v.Value
			case "reasoning":
				patch.Reasoning = &v.Value
			case "permissions":
				patch.Permissions = &v.Value
			}
			if err := s.backend.ConfigureInference(ctx, hostID, a.uri, patch); err != nil {
				return nil, err
			}
			for range 20 {
				opts, err = read()
				if err != nil {
					return nil, err
				}
				for _, updated := range opts {
					if updated.ID == o.ID && updated.Current == v.Value {
						s.update(a.id, object{"sessionUpdate": "config_option_update", "configOptions": opts})
						return object{"configOptions": opts}, nil
					}
				}
				if err := wait(ctx, s.changed); err != nil {
					return nil, err
				}
			}
			return nil, &rpcError{-32000, "Perch did not publish the confirmed configuration"}
		}
	}
	return nil, invalid("Option or value is not advertised for this session")
}
