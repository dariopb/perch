package zotrpc

import (
	"errors"
	"strings"
)

// InferenceConfig changes only explicitly supplied fields. Empty reasoning
// disables reasoning; an omitted field preserves the current host setting.
type InferenceConfig struct {
	Provider  *string `json:"provider,omitempty"`
	Model     *string `json:"model,omitempty"`
	Reasoning *string `json:"reasoning,omitempty"`
}

func (p InferenceConfig) Validate() error {
	if p.Provider == nil && p.Model == nil && p.Reasoning == nil {
		return errors.New("supply model, provider with model, or reasoning")
	}
	for _, v := range []*string{p.Provider, p.Model} {
		if v != nil && (strings.TrimSpace(*v) == "" || strings.TrimSpace(*v) != *v || len(*v) > 512 || strings.ContainsAny(*v, "\x00\r\n")) {
			return errors.New("model and provider must be nonempty identifiers")
		}
	}
	if p.Provider != nil && p.Model == nil {
		return errors.New("provider requires model in the same update")
	}
	if p.Reasoning != nil {
		switch *p.Reasoning {
		case "", "off", "none", "minimum", "minimal", "low", "medium", "high", "xhigh", "max":
		default:
			return errors.New("invalid reasoning level")
		}
	}
	return nil
}
