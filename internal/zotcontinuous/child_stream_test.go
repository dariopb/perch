package zotcontinuous

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

func TestReadableCommittedSummariesAreForwardedWithoutOpaqueReasoning(t *testing.T) {
	e := Entry{Type: "assistant", Message: json.RawMessage(`{"content":[{"summary":"Readable reasoning","reasoning_id":"opaque-id","encrypted_content":"SECRET"},{"id":"call","name":"read","arguments":{"path":"file"}}]}`)}
	p := newProjector()
	events := p.entry(e)
	raw, _ := json.Marshal(events)
	if !strings.Contains(string(raw), "Readable reasoning") || strings.Contains(string(raw), "SECRET") || strings.Contains(string(raw), "opaque-id") {
		t.Fatalf("reasoning projection %s", raw)
	}
	p = newProjector()
	p.partial(Partial{RunID: "r", Turn: 1, Attempt: 1, Reasoning: "Readable reasoning", ReasoningBytes: 18})
	for _, ev := range p.entry(e) {
		if ev.Type == "reasoning_delta" {
			t.Fatal("committed summary duplicated live reasoning")
		}
	}
}
func TestHistoricalChildRestoreUsesExactOwnerEvenWithoutCheckpoint(t *testing.T) {
	child := ownedSnapshot("child", "c", "call/r/call", "child-run")
	child.Chain = nil
	child.Run = &Run{ID: "child-run", ConversationID: "child", Phase: "done", Outcome: "completed"}
	child.Entries = []Entry{{ID: "user", Type: "user", Content: "review"}, {Type: "assistant", Message: json.RawMessage(`{"content":[{"text":"Finished review"}]}`)}}
	task := delegation("t", "c", "r", "call", "child", "review")
	task.State = "terminal"
	task.Checkpoint = nil
	parent := Snapshot{Conversation: Conversation{ID: "c"}, Entries: []Entry{{Type: "assistant", Message: json.RawMessage(`{"content":[{"id":"call","name":"subagent","arguments":{"task":"review"}}]}`)}}}
	h := &monitorHost{snapshots: map[string]Snapshot{"child": child}, catalog: []Conversation{child.Conversation}, tasks: map[string][]Task{"c": {task}}}
	m, events := monitorFixture(t, h)
	m.restoreHistorical(parent, "", 0)
	var frame *zotrpc.ChildChat
	for _, ev := range *events {
		if ev.Type == "child_chat" {
			frame = ev.Child
		}
	}
	if frame == nil || !frame.Snapshot || frame.ParentID != "c" || frame.ParentRunID != "r" || frame.ParentCallID != "call" {
		t.Fatalf("historical link %+v", frame)
	}
	wire, _ := json.Marshal(frame.Events)
	if !strings.Contains(string(wire), "Finished review") {
		t.Fatal("completed child transcript missing")
	}
	count := len(*events)
	m.restoreHistorical(parent, "", 0)
	if len(*events) != count {
		t.Fatal("historical child published twice")
	}
	// Catalog edge is not sufficient: revalidate the snapshot independently.
	bad := child
	owner := *bad.Conversation.Owner
	owner.ConversationID = "foreign"
	bad.Conversation.Owner = &owner
	h.mu.Lock()
	h.snapshots["child"] = bad
	h.mu.Unlock()
	m.published = map[string]bool{}
	count = len(*events)
	m.restoreHistorical(parent, "", 0)
	if len(*events) != count {
		t.Fatal("forged historical owner exposed child")
	}
}
func TestChildLiveFramesKeepImmediateOwnerAndOriginalToolCalls(t *testing.T) {
	child := ownedSnapshot("child", "c", "call/r/call", "child-run")
	h := &monitorHost{snapshots: map[string]Snapshot{"child": child}}
	m, events := monitorFixture(t, h)
	root := newActivityState(activeSnapshot(Task{ID: "g", ConversationID: "c", Kind: "zot.generation", State: "waiting"}, delegation("t", "c", "r", "call", "child", "review")), "c")
	m.discover(root, "", "", 0)
	n := m.nodes["child"]
	m.frame(rawValue(map[string]any{"type": "commit", "watch_id": n.watch, "commit": commit{Revision: 11, Operations: []operation{{Key: "entry/child/1", Value: rawValue(Entry{Type: "assistant", Message: json.RawMessage(`{"content":[{"id":"read","name":"read","arguments":{"path":"README.md"}}]}`)})}}}}))
	found := false
	for _, ev := range *events {
		if ev.Type == "child_chat" && ev.Child != nil && !ev.Child.Snapshot {
			for _, inner := range ev.Child.Events {
				if inner.Type == "tool_call" {
					found = true
					if inner.ID != "read" || ev.Child.ParentID != "c" || ev.Child.ParentCallID != "call" {
						t.Fatalf("child tool route %+v", ev.Child)
					}
				}
			}
		}
	}
	if !found {
		t.Fatal("child tool call flattened without native timeline event")
	}
}
