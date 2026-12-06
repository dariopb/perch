package zotcontinuous

import (
	"bufio"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

type monitorHost struct {
	mu        sync.Mutex
	snapshots map[string]Snapshot
	tasks     map[string][]Task
	methods   []string
	failWatch bool
	watches   map[string]string
	catalog   []Conversation
}

func monitorFixture(t *testing.T, h *monitorHost) (*descendantMonitor, *[]zotrpc.Event) {
	t.Helper()
	local, remote := net.Pipe()
	c := &Client{conn: local, conversation: "c", pending: map[string]chan response{}, events: make(chan zotrpc.Event, 4096), frames: make(chan json.RawMessage, 1024), done: make(chan struct{})}
	go c.readLoop()
	go func() {
		defer remote.Close()
		sc := bufio.NewScanner(remote)
		sc.Buffer(make([]byte, 4096), 1<<20)
		for sc.Scan() {
			var req struct {
				ID, Method string
				Params     struct{ ID, Conversation string }
			}
			if json.Unmarshal(sc.Bytes(), &req) != nil {
				return
			}
			h.mu.Lock()
			h.methods = append(h.methods, req.Method)
			var data any = map[string]any{}
			success := true
			switch req.Method {
			case "conversation.snapshot":
				data = h.snapshots[req.Params.ID]
			case "conversation.list":
				data = map[string]any{"conversations": h.catalog}
			case "task.list":
				data = map[string]any{"tasks": h.tasks[req.Params.Conversation]}
			case "conversation.watch":
				if h.failWatch {
					success = false
					h.failWatch = false
				} else {
					if h.watches == nil {
						h.watches = map[string]string{}
					}
					h.watches[req.Params.ID] = req.ID
				}
			}
			raw := rawValue(map[string]any{"type": "response", "id": req.ID, "success": success, "data": data, "code": "cursor_expired"})
			h.mu.Unlock()
			if _, err := remote.Write(append(raw, '\n')); err != nil {
				return
			}
		}
	}()
	var events []zotrpc.Event
	m := newDescendantMonitor(c, func(es []zotrpc.Event) { events = append(events, es...) })
	t.Cleanup(func() { m.close(); c.Close(); <-c.done })
	return m, &events
}
func delegation(id, conversation, run, call, child, key string) Task {
	return Task{ID: id, ConversationID: conversation, Kind: "zot.tool", State: "waiting", Phase: "subagent", Input: rawValue(map[string]any{"run_id": run, "call_id": call, "name": "subagent", "args": map[string]any{"key": key}}), Checkpoint: rawValue(map[string]any{"subagent": child})}
}
func ownedSnapshot(id, parent, owner, run string, tasks ...Task) Snapshot {
	var s Snapshot
	_ = json.Unmarshal(rawValue(map[string]any{"revision": 10, "conversation": map[string]any{"id": id, "config": map[string]any{"model": "model"}, "owner": map[string]any{"conversation_id": parent, "id": owner}}, "chain": chain{ConversationID: id, RunID: run, Task: "g-" + id}, "tasks": append([]Task{{ID: "g-" + id, ConversationID: id, Kind: "zot.generation", State: "running", Phase: "request", Checkpoint: rawValue(map[string]any{"turn": 3})}}, tasks...), "usage": usageTotals{Usage: tokenUsage{Input: 10, Output: 2, CostUSD: 0.1}, Known: 1}}), &s)
	return s
}
func TestDescendantsRestoreRecursivelyRouteAndDedupe(t *testing.T) {
	service := delegation("service", "c", "r", "parent-call", "child", "implement-service")
	nested := delegation("nested", "child", "child-run", "nested-call", "grandchild", "lifecycle-tests")
	child := ownedSnapshot("child", "c", "call/r/parent-call", "child-run", nested)
	grand := ownedSnapshot("grandchild", "child", "call/child-run/nested-call", "grand-run")
	grand.Partial = &Partial{RunID: "grand-run", Turn: 3, Attempt: 1, Text: "testing lifecycle", Reasoning: "readable reasoning", ReasoningBytes: 18}
	grand.Tasks = append(grand.Tasks, Task{ID: "bash-task", ConversationID: "grandchild", Kind: "zot.tool", State: "running", Input: rawValue(map[string]any{"call_id": "bash-call", "name": "bash"})})
	grand.Progress = []ToolProgress{{TaskID: "bash-task", CallID: "bash-call", Text: "go test passed"}}
	h := &monitorHost{snapshots: map[string]Snapshot{"child": child, "grandchild": grand}}
	m, events := monitorFixture(t, h)
	root := newActivityState(activeSnapshot(Task{ID: "g", ConversationID: "c", Kind: "zot.generation", State: "waiting", Phase: "collect"}, service), "c")
	m.discover(root, "", "", 0)
	if len(m.nodes) != 2 {
		t.Fatalf("nodes %d events %+v", len(m.nodes), *events)
	}
	var text string
	for _, ev := range *events {
		if ev.Type == "text_delta" || ev.Type == "user_message" || ev.Type == "tool_call" {
			t.Fatalf("child polluted parent: %+v", ev)
		}
		if ev.Type == "tool_progress" {
			if ev.ID != "parent-call" {
				t.Fatalf("wrong card: %+v", ev)
			}
			text += ev.Text
		}
	}
	for _, want := range []string{"implement-service / lifecycle-tests", "testing lifecycle", "readable reasoning", "go test passed", "turn 3"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in %s", want, text)
		}
	}
	n := m.nodes["grandchild"]
	cm := commit{Revision: 11, Operations: []operation{{Key: "usage/grandchild/2", Value: rawValue(usageRecord{ConversationID: "grandchild", RunID: "grand-run", Status: "known", Source: "model", Usage: tokenUsage{Input: 20, Output: 4, CostUSD: 0.2}})}, {Key: "entry/foreign/1", Value: rawValue(Entry{Type: "assistant", Content: "must not leak"})}}}
	raw := rawValue(map[string]any{"type": "commit", "watch_id": n.watch, "commit": cm})
	if !m.frame(raw) {
		t.Fatal("child frame unhandled")
	}
	count := len(*events)
	m.frame(raw)
	if len(*events) != count {
		t.Fatal("duplicate replay emitted")
	}
	if n.totals.Usage.Input != 30 || n.totals.Usage.Output != 6 {
		t.Fatalf("totals %+v", n.totals)
	}
	count = len(*events)
	m.frame(rawValue(map[string]any{"type": "partial", "watch_id": n.watch, "partial": Partial{PreviewAfter: 9, Text: "stale"}}))
	if len(*events) != count {
		t.Fatal("stale preview emitted")
	}
	// Re-watch resumes this child's cursor, without touching the parent watch.
	old := n.watch
	m.frame(rawValue(map[string]any{"type": "watch_end", "watch_id": old}))
	if n.watch == old || n.closed {
		t.Fatal("child watch not resumed")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, method := range h.methods {
		switch method {
		case "conversation.snapshot", "conversation.watch", "conversation.list", "task.list", "watch.cancel":
		default:
			t.Fatalf("effectful method %s", method)
		}
	}
}
func TestDescendantOwnershipCannotBeForgedByCheckpoint(t *testing.T) {
	bad := ownedSnapshot("secret", "unrelated", "call/r/call", "other-run")
	bad.Entries = []Entry{{Type: "assistant", Message: rawValue(map[string]any{"content": []any{map[string]any{"text": "secret output"}}})}}
	h := &monitorHost{snapshots: map[string]Snapshot{"secret": bad}}
	m, events := monitorFixture(t, h)
	root := newActivityState(activeSnapshot(Task{ID: "g", ConversationID: "c", Kind: "zot.generation", State: "running"}, delegation("t", "c", "r", "call", "secret", "test")), "c")
	m.discover(root, "", "", 0)
	if len(m.nodes) != 0 {
		t.Fatal("unrelated child admitted")
	}
	for _, ev := range *events {
		if (ev.Type == "usage" && (!ev.UsageIncomplete || ev.Input != 0 || ev.CostUSD != 0)) || strings.Contains(ev.Text, "secret output") {
			t.Fatalf("ownership leak %+v", ev)
		}
	}
}
func TestDescendantFinalUsageReadBeforeParentCleanup(t *testing.T) {
	child := ownedSnapshot("child", "c", "call/r/call", "child-run")
	h := &monitorHost{snapshots: map[string]Snapshot{"child": child}}
	m, events := monitorFixture(t, h)
	root := newActivityState(activeSnapshot(Task{ID: "g", ConversationID: "c", Kind: "zot.generation", State: "waiting"}, delegation("t", "c", "r", "call", "child", "test")), "c")
	m.discover(root, "", "", 0)
	// Final usage is committed, but the child's frame has not arrived yet.
	final := child
	u := *child.Usage
	u.Usage.Input = 99
	u.Usage.CostUSD = 0.9
	final.Usage = &u
	final.Chain = nil
	h.mu.Lock()
	h.snapshots["child"] = final
	h.mu.Unlock()
	tsk := root.tasks["t"]
	tsk.State = "terminal"
	root.tasks["t"] = tsk
	m.prune(root)
	if len(m.nodes) != 0 || len(m.watches) != 0 {
		t.Fatal("child watches retained")
	}
	var last zotrpc.Event
	for _, ev := range *events {
		if ev.Type == "usage" {
			last = ev
		}
	}
	if last.Input != 99 || last.CostUSD != 0.9 || !last.UsageSnapshot {
		t.Fatalf("lost final usage %+v", last)
	}
}
func TestCompletedDelegationsRestoredOnlyForCurrentRun(t *testing.T) {
	complete := delegation("completed", "c", "r", "call", "child", "completed-task")
	complete.State = "terminal"
	stale := delegation("stale", "c", "old-run", "old", "unrelated", "stale")
	child := ownedSnapshot("child", "c", "call/r/call", "child-run")
	child.Chain = nil
	child.Run = &Run{ID: "child-run", ConversationID: "child", Phase: "done", Outcome: "completed"}
	h := &monitorHost{snapshots: map[string]Snapshot{"child": child}, tasks: map[string][]Task{"c": {complete, stale}}}
	m, events := monitorFixture(t, h)
	root := newActivityState(activeSnapshot(Task{ID: "g", ConversationID: "c", Kind: "zot.generation", State: "waiting"}), "c")
	m.hydrateTasks(root)
	m.discover(root, "", "", 0)
	if len(m.nodes) != 1 || m.nodes["child"] == nil {
		t.Fatalf("completed current-run child not restored %+v", m.nodes)
	}
	count := len(*events)
	m.prune(root)
	m.discover(root, "", "", 0)
	for _, ev := range (*events)[count:] {
		if ev.Type == "usage" {
			t.Fatal("completed child billed twice")
		}
	}
}
