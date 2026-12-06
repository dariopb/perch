package zotcontinuous

import "github.com/dariopb/zot-ahp/internal/zotrpc"

// Monitoring gaps are not failed model attempts. Flag incomplete accounting
// separately, and clear the replaceable marker when observation is restored.
func (m *descendantMonitor) monitoringGap(id, call, message string, gap bool) {
	events := []zotrpc.Event{{Type: "usage", UsageID: "monitor/" + id, UsageSnapshot: true, UsageIncomplete: gap}}
	if call != "" && message != "" {
		events = append(events, zotrpc.Event{Type: "tool_status", ID: call, Text: message})
	}
	m.emit(events)
}
