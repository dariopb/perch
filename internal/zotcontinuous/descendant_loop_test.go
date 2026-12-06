package zotcontinuous

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

func TestProjectLoopIncludesChildFinalUsageBeforeParentDone(t *testing.T) {
	child := ownedSnapshot("child", "c", "call/r/call", "child-run")
	child.Partial = &Partial{RunID: "child-run", Turn: 1, Attempt: 1, Text: "child is testing"}
	h := &monitorHost{snapshots: map[string]Snapshot{"child": child}}
	fixture, _ := monitorFixture(t, h)
	c := fixture.client
	c.watch = "root"
	s := activeSnapshot(Task{ID: "g", ConversationID: "c", Kind: "zot.generation", State: "waiting"}, delegation("t", "c", "r", "call", "child", "service"))
	c.initial = s
	go c.projectLoop(s)
	t.Cleanup(func() {
		c.Close()
		for range c.events {
		}
	})
	next := func() zotrpc.Event {
		t.Helper()
		select {
		case ev, ok := <-c.events:
			if !ok {
				t.Fatal("projection ended early")
			}
			return ev
		case <-time.After(3 * time.Second):
			t.Fatal("projection stalled")
			return zotrpc.Event{}
		}
	}
	for {
		ev := next()
		if ev.Type == "tool_progress" && ev.ID == "call" {
			break
		}
	}
	// Deliver a genuine child-watch frame into the same frame stream.
	h.mu.Lock()
	watch := h.watches["child"]
	h.mu.Unlock()
	c.frames <- rawValue(map[string]any{"type": "partial", "watch_id": watch, "partial": Partial{PreviewAfter: 10, RunID: "child-run", Turn: 2, Attempt: 1, Text: "new child activity"}})
	found := false
	for !found {
		ev := next()
		if ev.Type == "tool_progress" && ev.ID == "call" {
			found = true
		}
	}
	final := child
	totals := *child.Usage
	totals.Usage.Input = 99
	final.Usage = &totals
	final.Chain = nil
	h.mu.Lock()
	h.snapshots["child"] = final
	h.mu.Unlock()
	rootEnd := commit{Revision: 12, Operations: []operation{
		{Key: "entry/c/1", Value: rawValue(Entry{Type: "tool_result", Message: json.RawMessage(`{"content":[{"call_id":"call","content":[{"text":"implemented"}]}]}`)})},
		{Key: "task/t", Value: rawValue(Task{ID: "t", ConversationID: "c", State: "terminal"})},
		{Key: "chain/c", Delete: true},
	}}
	c.frames <- rawValue(map[string]any{"type": "commit", "watch_id": "root", "commit": rootEnd})
	finalUsage := false
	for {
		ev := next()
		if ev.Type == "usage" && ev.UsageID == "child/child" && ev.Input == 99 {
			finalUsage = true
		}
		if ev.Type == "done" {
			if !finalUsage {
				t.Fatal("parent completed before child final accounting")
			}
			break
		}
	}
}
