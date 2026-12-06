package zotcontinuous

import (
	"context"
	"encoding/json"
	"time"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

// A child cursor can expire independently of its parent's. Restore the child
// only, revalidate ownership, and replace its usage contribution at a fresh
// barrier. No prompt is ever replayed and no other conversation is subscribed.
func (m *descendantMonitor) resnapshot(n *descendant) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raw, err := m.client.call(ctx, "conversation.snapshot", map[string]any{"id": n.id, "limit": 1000})
	var s Snapshot
	if err == nil {
		err = json.Unmarshal(raw, &s)
	}
	if err != nil || s.Conversation.ID != n.id || s.Conversation.Owner == nil || s.Conversation.Owner.ConversationID != n.ownerConversation || s.Conversation.Owner.ID != n.ownerCall {
		return false
	}
	state := newActivityState(s, n.id)
	watch := ""
	if state.active() {
		_, watch, err = m.client.request(ctx, "conversation.watch", map[string]any{"id": n.id, "after": s.Revision, "live_partials": true})
		if err != nil {
			return false
		}
	}
	if n.watch != "" && n.watch != watch {
		_, _ = m.client.call(ctx, "watch.cancel", map[string]any{"watch_id": n.watch})
	}
	delete(m.watches, n.watch)
	n.watch = watch
	n.last = s.Revision
	n.state = state
	n.projector = newProjector()
	n.progress = newProgressState()
	n.log = ""
	n.live = false
	n.closed = !state.active()
	if watch != "" {
		m.watches[watch] = n
	}
	if s.Usage != nil {
		n.totals = *s.Usage
		m.monitoringGap(n.id, "", "", false)
	} else {
		m.monitoringGap(n.id, n.rootCall, "Usage incomplete — child snapshot omitted usage", true)
	}
	for _, e := range s.Entries {
		m.record(n, n.projector.entry(e))
	}
	if s.Partial != nil && state.active() {
		m.record(n, n.projector.partial(*s.Partial))
	}
	m.record(n, n.progress.snapshot(s, state))
	m.publishChildSnapshot(n, s)
	n.live = true
	m.emit([]zotrpc.Event{n.totals.event("child/"+n.id, "unknown")})
	m.hydrateTasks(state)
	m.discover(state, n.id, n.rootCall, n.depth+1)
	return true
}
