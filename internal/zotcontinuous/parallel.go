package zotcontinuous

import "context"

// Apply only while idle. Existing tool tasks carry immutable ordering edges;
// changing policy must not rewrite those tasks or interfere with active work.
func (c *Client) applyParallelTools(ctx context.Context, s Snapshot) error {
	if c.parallelTools == nil || s.Chain != nil {
		return nil
	}
	current, _ := s.Conversation.Config.All["parallel_tools"].(bool)
	if current == *c.parallelTools {
		return nil
	}
	config := make(map[string]any, len(s.Conversation.Config.All)+1)
	for k, v := range s.Conversation.Config.All {
		config[k] = v
	}
	config["parallel_tools"] = *c.parallelTools
	_, err := c.call(ctx, "conversation.configure", map[string]any{"id": c.conversation, "expected_revision": s.Conversation.Revision, "config": config})
	return err
}
func (c *Client) ensureParallelTools(ctx context.Context) error {
	if c.parallelTools == nil {
		return nil
	}
	s, err := c.snapshot(ctx)
	if err != nil {
		return err
	}
	return c.applyParallelTools(ctx, s)
}
