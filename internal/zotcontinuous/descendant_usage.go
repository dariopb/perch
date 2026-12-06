package zotcontinuous

import (
	"context"
	"encoding/json"
	"time"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

// Parent and child watches can deliver the final commit in either order. Read
// the child's final subtotal before closing its watch so a fast parent result
// cannot discard the last attempt's usage. This never submits or cancels work.
func (m *descendantMonitor) refreshFinalUsage(n *descendant) {
	if n.closed && !n.state.active() || m.client.conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	raw, err := m.client.call(ctx, "conversation.snapshot", map[string]any{"id": n.id, "limit": 1000})
	var s Snapshot
	if err == nil {
		err = json.Unmarshal(raw, &s)
	}
	if err == nil && s.Conversation.ID == n.id && s.Conversation.Owner != nil && s.Conversation.Owner.ConversationID == n.ownerConversation && s.Conversation.Owner.ID == n.ownerCall && s.Usage != nil {
		n.totals = *s.Usage
		n.state = newActivityState(s, n.id)
		m.publishChildSnapshot(n, s)
		m.restoreHistorical(s, n.label, n.depth+1)
		m.monitoringGap(n.id, "", "", false)
	} else {
		m.monitoringGap(n.id, n.rootCall, "Usage incomplete — final child snapshot unavailable", true)
	}
	m.emit([]zotrpc.Event{n.totals.event("child/"+n.id, "unknown")})
}
