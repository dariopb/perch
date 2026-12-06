package zotcontinuous

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestChildExpiredCursorResnapshotsAndReplacesUsage(t *testing.T) {
	child := ownedSnapshot("child", "c", "call/r/call", "child-run")
	h := &monitorHost{snapshots: map[string]Snapshot{"child": child}}
	m, events := monitorFixture(t, h)
	root := newActivityState(activeSnapshot(Task{ID: "g", ConversationID: "c", Kind: "zot.generation", State: "waiting"}, delegation("t", "c", "r", "call", "child", "service")), "c")
	m.discover(root, "", "", 0)
	n := m.nodes["child"]
	old := n.watch
	fresh := child
	fresh.Revision = 20
	totals := *child.Usage
	totals.Usage.Input = 80
	fresh.Usage = &totals
	fresh.Partial = &Partial{RunID: "child-run", Turn: 4, Attempt: 1, Text: "recovered output"}
	h.mu.Lock()
	h.failWatch = true
	h.snapshots["child"] = fresh
	h.mu.Unlock()
	m.frame(rawValue(map[string]any{"type": "watch_end", "watch_id": old}))
	if n.closed || n.watch == old || n.last != 20 || n.totals.Usage.Input != 80 {
		t.Fatalf("recovery %+v", n)
	}
	var found bool
	for _, ev := range *events {
		if ev.Type == "tool_progress" && strings.Contains(ev.Text, "recovered output") {
			found = true
		}
	}
	if !found {
		t.Fatal("fresh child output not exposed")
	}
	// Unknown old-watch frames are ignored by the outer root filter as well.
	if m.frame(rawValue(map[string]any{"type": "partial", "watch_id": old, "partial": Partial{PreviewAfter: 99, Text: "stale watch"}})) {
		t.Fatal("old child watch still registered")
	}
}
func TestChildMonitoringLimitsAndUTF8HeadersAreExplicit(t *testing.T) {
	child := ownedSnapshot("child", "c", "call/r/call", "child-run")
	h := &monitorHost{snapshots: map[string]Snapshot{"child": child}}
	m, events := monitorFixture(t, h)
	root := newActivityState(activeSnapshot(Task{ID: "g", ConversationID: "c", Kind: "zot.generation", State: "waiting"}, delegation("t", "c", "r", "call", "child", "service")), "c")
	m.root = root
	m.discover(root, "", "", maxDescendantDepth)
	if len(m.nodes) != 0 {
		t.Fatal("depth limit bypassed")
	}
	gap := false
	for _, ev := range *events {
		if ev.Type == "usage" && ev.UsageIncomplete {
			gap = true
		}
	}
	if !gap {
		t.Fatal("limit silently discarded usage")
	}
	m.discover(root, "", "", 0)
	n := m.nodes["child"]
	n.log = strings.Repeat("界", 20000)
	m.update(n)
	if len(n.rendered) > maxProgressBytes || !utf8.ValidString(n.rendered) || !strings.HasPrefix(n.rendered, "[service]") {
		t.Fatal("oversized progress lost UTF8/header")
	}
	if label := shortLabel(strings.Repeat("界", 100)); !utf8.ValidString(label) || len(label) > 200 {
		t.Fatal("invalid bounded label")
	}
}
