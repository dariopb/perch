package service

import (
	"encoding/json"
	"github.com/dariopb/perch/pkg/model"
)

func commandInference(state *model.SessionModelState, patch model.InferenceConfig) error {
	if state == nil || !state.CanConfigure {
		return model.Err("unsupported", "Host does not support inference changes")
	}
	if patch.Permissions != nil {
		if patch.Model != nil || patch.Reasoning != nil {
			return commandInvalid("Permissions must be changed separately")
		}
		if state.Permissions == nil || state.Permissions.Schema.ReadOnly != nil && *state.Permissions.Schema.ReadOnly {
			return model.Err("unsupported", "No mutable permission policy is advertised")
		}
		for _, raw := range state.Permissions.Schema.Enum {
			var value string
			if json.Unmarshal(raw, &value) == nil && value == *patch.Permissions {
				return nil
			}
		}
		return commandInvalid("Permission policy is not advertised by this agent")
	}
	if state.CanSelectPerTurn && patch.Model != nil {
		return model.Err("unsupported", "Select this agent's model per message; atomic model and reasoning changes are unavailable")
	}
	if patch.Model == nil && patch.Reasoning == nil {
		return commandInvalid("Choose a model or reasoning level")
	}
	selected := state.Model
	if patch.Model != nil {
		selected = nil
		for i := range state.Models {
			if state.Models[i].ID == *patch.Model {
				selected = &state.Models[i]
				break
			}
		}
		if selected == nil {
			return commandInvalid("Model is not advertised by this provider")
		}
	}
	if patch.Reasoning != nil {
		if selected == nil || selected.ConfigSchema == nil {
			return model.Err("unsupported", "No reasoning options are advertised")
		}
		property, ok := selected.ConfigSchema.Properties["reasoning"]
		if !ok || property.ReadOnly != nil && *property.ReadOnly {
			return model.Err("unsupported", "Reasoning cannot be changed")
		}
		found := false
		for _, raw := range property.Enum {
			var value string
			if json.Unmarshal(raw, &value) == nil && (value == *patch.Reasoning || value == "off" && *patch.Reasoning == "") {
				found = true
				break
			}
		}
		if !found {
			return commandInvalid("Reasoning level is not advertised for this model")
		}
	}
	return nil
}
