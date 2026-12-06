package zotcontinuous

import (
	"context"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"time"
)

func (m *descendantMonitor) childFrame(n *descendant, snapshot bool, events []zotrpc.Event) {
	if len(events) == 0 && !snapshot {
		return
	}
	run := ""
	if n.state.chain != nil {
		run = n.state.chain.RunID
	} else if n.state.run != nil {
		run = n.state.run.ID
	}
	// Inner events retain their own run; the outer root watch must not assign
	// the parent's run identity to a child's mapper.
	for i := range events {
		if events[i].RunID == "" {
			events[i].RunID = run
		}
	}
	child := &zotrpc.ChildChat{ID: n.id, ParentID: n.ownerConversation, ParentRunID: n.parentRun, ParentCallID: n.parentCall, RunID: run, Title: n.label, Model: n.model, Snapshot: snapshot, Events: events}
	if snapshot {
		child.HistoryBefore = n.historyBefore
		child.HistoryFloor = n.historyFloor
		child.HistoryMore = n.historyMore
	}
	m.emit([]zotrpc.Event{{Type: "child_chat", Child: child}})
}
func (m *descendantMonitor) childEvents(n *descendant, events []zotrpc.Event) {
	m.childFrame(n, false, events)
}
func (m *descendantMonitor) publishChildSnapshot(n *descendant, s Snapshot) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := m.client.prepareHistory(ctx, &s)
	if err == nil {
		err = m.client.hydrateMessages(ctx, &s)
	}
	cancel()
	if err != nil {
		m.monitoringGap(n.id, n.rootCall, "Could not recover child message attachments", true)
		return
	}
	n.historyBefore, n.historyFloor, n.historyMore = s.HistoryBefore, s.HistoryFloor, s.More
	events := (&Client{initial: s}).History()
	m.childFrame(n, true, events)
	m.published[n.id] = true
	n.childSettled = !n.state.active()
}
