package zotcontinuous

import (
	"context"
	"encoding/json"
	"time"
)

// Terminal tasks intentionally discard checkpoints. Recover child identities
// by joining their immutable call input with the conversation catalog's exact
// owner edge, never by deriving a child ID from a tool call ID.
func (m *descendantMonitor) restoreHistorical(parent Snapshot, label string, depth int) {
	if m.client.conn == nil || depth >= maxDescendantDepth || len(m.published) >= 128 {
		return
	}
	calls := map[string]bool{}
	for _, entry := range parent.Entries {
		for _, b := range decodeBlocks(entry.Message) {
			if b.Type == "tool_call" && b.Name == "subagent" {
				calls[b.ID] = true
			}
		}
	}
	if len(calls) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !m.catalogLoaded {
		after := ""
		for page := 0; page < 10; page++ {
			raw, err := m.client.call(ctx, "conversation.list", map[string]any{"after": after, "limit": 100})
			var list struct {
				Conversations []Conversation
				After         string
			}
			if err != nil || json.Unmarshal(raw, &list) != nil {
				return
			}
			m.catalog = append(m.catalog, list.Conversations...)
			if len(list.Conversations) < 100 || list.After == "" || list.After == after {
				break
			}
			after = list.After
		}
		m.catalogLoaded = true
	}
	raw, err := m.client.call(ctx, "task.list", map[string]any{"conversation": parent.Conversation.ID})
	var list struct{ Tasks []Task }
	if err != nil || json.Unmarshal(raw, &list) != nil {
		return
	}
	for _, task := range list.Tasks {
		if len(m.published) >= 128 {
			break
		}
		if task.State != "terminal" || task.ConversationID != parent.Conversation.ID {
			continue
		}
		if parent.More {
			var result struct {
				Entry uint64 `json:"entry"`
			}
			if json.Unmarshal(task.Result, &result) != nil || result.Entry == 0 || result.Entry > parent.Conversation.EntrySequence || parent.Conversation.EntrySequence-result.Entry >= uint64(len(parent.Entries)) {
				continue
			}
		}
		var in toolMetadata
		if json.Unmarshal(task.Input, &in) != nil || in.Name != "subagent" || in.RunID == "" || !calls[in.CallID] {
			continue
		}
		owner := "call/" + in.RunID + "/" + in.CallID
		for _, candidate := range m.catalog {
			if candidate.Owner == nil || candidate.Owner.ConversationID != parent.Conversation.ID || candidate.Owner.ID != owner || m.published[candidate.ID] {
				continue
			}
			raw, err := m.client.call(ctx, "conversation.snapshot", map[string]any{"id": candidate.ID, "limit": 1000})
			var child Snapshot
			if err != nil || json.Unmarshal(raw, &child) != nil || child.Conversation.ID != candidate.ID || child.Conversation.Owner == nil || child.Conversation.Owner.ConversationID != parent.Conversation.ID || child.Conversation.Owner.ID != owner {
				continue
			}
			title := taskLabel(task)
			if label != "" {
				title = label + " / " + title
			}
			n := &descendant{id: candidate.ID, label: shortLabel(title), model: child.Conversation.Config.Model, state: newActivityState(child, candidate.ID), ownerConversation: parent.Conversation.ID, ownerCall: owner, parentRun: in.RunID, parentCall: in.CallID}
			m.publishChildSnapshot(n, child)
			m.restoreHistorical(child, n.label, depth+1)
		}
	}
}
