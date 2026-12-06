package zotcontinuous

import (
	"context"
	"encoding/json"
	"time"
)

// Snapshots omit terminal tasks. Restore completed delegations belonging to
// this run as well, so joining mid-turn includes their usage (and recursively
// their children's usage), without mixing in prior runs or unrelated roots.
func (m *descendantMonitor) hydrateTasks(a *activityState) {
	if m.client.conn == nil {
		return
	}
	runID := ""
	if a.chain != nil {
		runID = a.chain.RunID
	} else if a.run != nil {
		runID = a.run.ID
	}
	if runID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	raw, err := m.client.call(ctx, "task.list", map[string]any{"conversation": a.conversation})
	var list struct {
		Tasks []Task `json:"tasks"`
	}
	if err != nil || json.Unmarshal(raw, &list) != nil {
		m.monitoringGap("tasks/"+a.conversation, "", "", true)
		return
	}
	m.monitoringGap("tasks/"+a.conversation, "", "", false)
	for _, t := range list.Tasks {
		if t.ConversationID != a.conversation {
			continue
		}
		var in toolMetadata
		if json.Unmarshal(t.Input, &in) != nil || in.Name != "subagent" || in.RunID != runID {
			continue
		}
		if _, exists := a.tasks[t.ID]; !exists {
			a.tasks[t.ID] = t
		}
	}
}
