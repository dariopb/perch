package service

import (
	"encoding/json"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func modelInfo(v ahptypes.SessionModelInfo) model.SessionModelInfo {
	return publicProjection(model.SessionModelInfo{ID: v.Id, Provider: v.Provider, Name: v.Name, ConfigSchema: v.ConfigSchema})
}

func modelCatalog(root *ahptypes.RootState) map[string][]model.SessionModelInfo {
	catalog := map[string][]model.SessionModelInfo{}
	if root != nil {
		for _, agent := range root.Agents {
			for _, entry := range agent.Models {
				// Catalogs are provider-scoped; never borrow a same-named model
				// or its reasoning options from another agent.
				if entry.Provider == agent.Provider {
					catalog[agent.Provider] = append(catalog[agent.Provider], modelInfo(entry))
				}
			}
		}
	}
	return catalog
}

// Perch publishes RUNNING state in session _meta.zot, not session.config or
// chat.draft.model. Decode only these documented fields into a new public DTO;
// never forward the metadata object, capabilities, usage, or unknown members.
func runningModelState(session *ahptypes.SessionState, catalogs map[string][]model.SessionModelInfo) *model.SessionModelState {
	if session.Provider == "copilot" {
		out := &model.SessionModelState{CanSelectPerTurn: true, Models: append([]model.SessionModelInfo{}, catalogs[session.Provider]...)}
		var id string
		if raw := session.Meta["copilot.model"]; len(raw) > 0 && len(raw) < 4096 && json.Unmarshal(raw, &id) == nil && id != "" {
			out.Model = &model.SessionModelInfo{ID: id, Provider: session.Provider, Name: id}
			for _, m := range out.Models {
				if m.ID == id {
					copy := m
					out.Model = &copy
					break
				}
			}
		}
		var reasoning struct {
			Value  *string                       `json:"value"`
			Schema ahptypes.ConfigPropertySchema `json:"schema"`
		}
		var permissions model.SessionSetting
		if raw := session.Meta["copilot.permissions"]; len(raw) > 0 && len(raw) < 16<<10 && json.Unmarshal(raw, &permissions) == nil && permissions.Schema.Type == "string" && len(permissions.Schema.Enum) > 0 {
			out.Permissions = &permissions
		}
		if raw := session.Meta["copilot.reasoning"]; len(raw) > 0 && len(raw) < 16<<10 && json.Unmarshal(raw, &reasoning) == nil && reasoning.Value != nil && reasoning.Schema.Type == "string" && out.Model != nil {
			out.Reasoning = reasoning.Value
			// These choices belong to this session's selected model, not to
			// every Copilot model or another session's CLI configuration.
			out.Model.ConfigSchema = &ahptypes.ConfigSchema{Type: "object", Properties: map[string]ahptypes.ConfigPropertySchema{"reasoning": reasoning.Schema}}
		}
		return publicProjection(out)
	}

	raw := session.Meta["zot"]
	if len(raw) == 0 || len(raw) > 1<<20 {
		return nil
	}
	var state struct {
		Model     *ahptypes.SessionModelInfo `json:"model"`
		Reasoning *string                    `json:"reasoning"`
	}
	if json.Unmarshal(raw, &state) != nil || state.Model == nil && state.Reasoning == nil {
		return nil
	}
	out := &model.SessionModelState{Reasoning: state.Reasoning, Models: []model.SessionModelInfo{}}
	provider := session.Provider
	if state.Model != nil && state.Model.Id != "" {
		info := modelInfo(*state.Model)
		out.Model = &info
		if provider == "" {
			provider = info.Provider
		}
	}
	out.Models = append(out.Models, catalogs[provider]...)
	return publicProjection(out)
}

func canConfigureInference(state *model.SessionModelState, supported bool) bool {
	return state != nil && supported && (!state.CanSelectPerTurn || state.Reasoning != nil && state.Model != nil && state.Model.ConfigSchema != nil || state.Permissions != nil)
}
