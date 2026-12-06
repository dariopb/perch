package zotcontinuous

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

var ErrConversationBusy = errors.New("continuous conversation is busy")

// ConfigureInference merges a single atomic configuration commit, using the
// conversation revision (not the store cursor) to fence other clients. It never
// retries conflicts, admits a prompt, or changes child conversations.
func (c *Client) ConfigureInference(ctx context.Context, p zotrpc.InferenceConfig) (zotrpc.State, error) {
	if err := p.Validate(); err != nil {
		return zotrpc.State{}, err
	}
	s, err := c.snapshot(ctx)
	if err != nil {
		return zotrpc.State{}, err
	}
	if s.Chain != nil || len(s.Queue) > 0 {
		return zotrpc.State{}, ErrConversationBusy
	}
	config := make(map[string]any, len(s.Conversation.Config.All))
	for k, v := range s.Conversation.Config.All {
		config[k] = v
	}
	if p.Model != nil {
		config["model"] = *p.Model
	}
	if p.Provider != nil {
		config["provider"] = *p.Provider
	}
	if p.Reasoning != nil {
		level := *p.Reasoning
		if level == "off" {
			level = ""
		}
		config["reasoning"] = level
	}
	if reflect.DeepEqual(config, s.Conversation.Config.All) {
		return zotrpc.State{Provider: s.Conversation.Config.Provider, Model: s.Conversation.Config.Model, Reasoning: s.Conversation.Config.Reasoning, Revision: s.Conversation.Revision}, nil
	}
	raw, err := c.call(ctx, "conversation.configure", map[string]any{"id": c.conversation, "expected_revision": s.Conversation.Revision, "config": config})
	if err != nil {
		return zotrpc.State{}, err
	}
	var conv Conversation
	if json.Unmarshal(raw, &conv) != nil || conv.ID != c.conversation || conv.Config.All == nil {
		return zotrpc.State{}, errors.New("continuous host returned invalid configuration")
	}
	return zotrpc.State{Provider: conv.Config.Provider, Model: conv.Config.Model, Reasoning: conv.Config.Reasoning, Revision: conv.Revision}, nil
}
