package zotcontinuous

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

func runProjection(s Snapshot, commits ...commit) []zotrpc.Event {
	c := &Client{conversation: "c", watch: "w", initial: s, events: make(chan zotrpc.Event, 256), frames: make(chan json.RawMessage, len(commits)), done: make(chan struct{}), ownRequests: map[string]bool{}}
	for _, cm := range commits {
		c.frames <- rawValue(map[string]any{"type": "commit", "watch_id": "w", "commit": cm})
	}
	close(c.frames)
	c.projectLoop(s)
	var out []zotrpc.Event
	for ev := range c.events {
		out = append(out, ev)
	}
	return out
}
func eventTypes(events []zotrpc.Event) []string {
	var out []string
	for _, ev := range events {
		out = append(out, ev.Type)
	}
	return out
}
func TestProjectLoopOrdersAdmissionCallsProgressResultsActivity(t *testing.T) {
	s := Snapshot{Revision: 1, Conversation: Conversation{ID: "c"}}
	ch := chain{ConversationID: "c", RunID: "r", Task: "g", Submissions: []string{"s"}}
	cm := commit{Revision: 2, Operations: []operation{
		{Key: "progress/t", Value: rawValue(ToolProgress{TaskID: "t", CallID: "call", Text: "latest"})},
		{Key: "task/t", Value: rawValue(Task{ID: "t", ConversationID: "c", Owner: "g", Kind: "zot.tool", State: "running", Phase: "run"})},
		{Key: "entry/c/0003", Value: rawValue(Entry{Type: "tool_result", Message: json.RawMessage(`{"content":[{"call_id":"call","content":[{"text":"ok"}]}]}`)})},
		{Key: "entry/c/0001", Value: rawValue(Entry{Type: "user", Content: "go", SubmissionID: "s"})},
		{Key: "entry/c/0002", Value: rawValue(Entry{Type: "assistant", Message: json.RawMessage(`{"content":[{"id":"call","name":"bash","arguments":{}}]}`)})},
		{Key: "submission/s", Value: rawValue(submission{ID: "s", ConversationID: "c", State: "running"})},
		{Key: "chain/c", Value: rawValue(ch)},
	}}
	events := runProjection(s, cm)
	want := []string{"user_message", "tool_call", "tool_progress", "tool_result", "activity"}
	if got := eventTypes(events); !reflect.DeepEqual(got, want) {
		t.Fatalf("order %v, want %v; events %+v", got, want, events)
	}
	if events[4].Text != "Executing tools" {
		t.Fatalf("activity not folded: %+v", events[4])
	}
}
func TestProjectLoopInitialActiveHistoryAndDedupe(t *testing.T) {
	s := activeSnapshot(Task{ID: "g", ConversationID: "c", Kind: "zot.generation", Phase: "collect", State: "waiting"}, Task{ID: "t", ConversationID: "c", Kind: "zot.tool", State: "running"})
	s.Entries = []Entry{{Type: "user", Content: "go"}, {Type: "assistant", Message: json.RawMessage(`{"content":[{"id":"call","name":"bash","arguments":{}}]}`)}}
	s.Progress = []ToolProgress{{TaskID: "t", CallID: "call", Text: "already"}, {TaskID: "foreign", CallID: "secret", Text: "hidden"}}
	history := (&Client{initial: s}).History()
	if got := eventTypes(history); !reflect.DeepEqual(got, []string{"user_message", "tool_call", "tool_progress", "activity"}) {
		t.Fatalf("active history: %+v", history)
	}
	if history[2].Text != "already" || !history[2].ProgressSnapshot {
		t.Fatalf("snapshot: %+v", history[2])
	}
	live := runProjection(s, commit{Revision: 2, Operations: []operation{{Key: "progress/t", Value: rawValue(s.Progress[0])}, {Key: "task/t", Value: rawValue(s.Tasks[1])}}})
	if len(live) != 0 {
		t.Fatalf("snapshot duplicated in live loop: %+v", live)
	}
	s.Tasks[0].State = "terminal"
	s.Tasks[1].State = "terminal"
	s.Chain = nil
	s.Run = &Run{ID: "r", ConversationID: "c", Phase: "done", Outcome: "completed"}
	settled := (&Client{initial: s}).History()
	for _, ev := range settled {
		if ev.Type == "activity" || ev.Type == "tool_progress" {
			t.Fatalf("settled snapshot ephemera: %+v", settled)
		}
	}
}
func TestProjectLoopScopesSettlementAndClearsEphemera(t *testing.T) {
	s := activeSnapshot(Task{ID: "g", ConversationID: "c", Kind: "zot.generation", State: "running", Phase: "request"}, Task{ID: "t", ConversationID: "c", Kind: "zot.tool", State: "running"})
	s.Progress = []ToolProgress{{TaskID: "t", CallID: "call", Text: "working"}}
	foreign := commit{Revision: 2, Operations: []operation{
		{Key: "chain/other", Delete: true},
		{Key: "submission/foreign", Value: rawValue(submission{ID: "foreign", ConversationID: "other", State: "failed"})},
		{Key: "task/foreign", Value: rawValue(Task{ID: "foreign", ConversationID: "other", Kind: "zot.tool", State: "running"})},
		{Key: "progress/foreign", Value: rawValue(ToolProgress{TaskID: "foreign", CallID: "call", Text: "secret"})},
	}}
	if got := runProjection(s, foreign); len(got) != 0 {
		t.Fatalf("foreign leaked: %+v", got)
	}
	own := commit{Revision: 3, Operations: []operation{{Key: "chain/c", Delete: true}, {Key: "submission/s", Value: rawValue(submission{ID: "s", ConversationID: "c", State: "answered"})}}}
	events := runProjection(s, foreign, own, commit{Revision: 4, Operations: []operation{{Key: "progress/t", Value: rawValue(ToolProgress{TaskID: "t", CallID: "call", Text: "stale"})}}})
	if got := eventTypes(events); !reflect.DeepEqual(got, []string{"tool_progress", "activity", "turn_end", "done"}) {
		t.Fatalf("settlement: %+v", events)
	}
	if events[0].Text != "" || events[1].Text != "" || events[2].Stop != "end_turn" {
		t.Fatalf("stale ephemera or foreign stop: %+v", events)
	}
}
func TestProjectLoopScopedStopAndQueuedNextSubmission(t *testing.T) {
	s := activeSnapshot(Task{ID: "g", ConversationID: "c", Kind: "zot.generation", State: "running", Phase: "request"})
	cm := commit{Revision: 2, Operations: []operation{
		{Key: "chain/c", Delete: true},
		{Key: "submission/s", Value: rawValue(submission{ID: "s", ConversationID: "c", State: "aborted"})},
		{Key: "submission/unrelated", Value: rawValue(submission{ID: "unrelated", ConversationID: "c", State: "failed"})},
		{Key: "submission/next", Value: rawValue(submission{ID: "next", ConversationID: "c", State: "queued"})},
	}}
	events := runProjection(s, cm)
	if len(events) != 3 || events[0].Type != "activity" || events[0].Text != "Queued" || events[1].Stop != "aborted" {
		t.Fatalf("queue/stop scope: %+v", events)
	}
}
func TestProjectLoopProgressDeletionAndTerminalCleanup(t *testing.T) {
	s := activeSnapshot(Task{ID: "g", ConversationID: "c", Kind: "zot.generation", State: "running", Phase: "request"}, Task{ID: "t", ConversationID: "c", State: "running"})
	s.Progress = []ToolProgress{{TaskID: "t", CallID: "child", ParentCallID: "parent", Text: "running"}}
	for _, op := range []operation{{Key: "progress/t", Delete: true}, {Key: "task/t", Value: rawValue(Task{ID: "t", ConversationID: "c", State: "terminal"})}} {
		got := runProjection(s, commit{Revision: 2, Operations: []operation{op}})
		if len(got) != 1 || got[0].Type != "tool_progress" || got[0].ID != "parent" || got[0].Text != "" || got[0].ProgressSource != "child" {
			t.Fatalf("clear source: %+v", got)
		}
	}
}
func TestProjectLoopPartialBeforeFinalButAfterUser(t *testing.T) {
	events := runProjection(Snapshot{Revision: 1}, commit{Revision: 2, Operations: []operation{
		{Key: "entry/c/1", Value: rawValue(Entry{Type: "user", Content: "go"})},
		{Key: "partial/c", Value: rawValue(Partial{RunID: "r", Turn: 1, Attempt: 1, Text: "hel"})},
		{Key: "entry/c/2", Value: rawValue(Entry{Type: "assistant", Message: json.RawMessage(`{"content":[{"text":"hello"}]}`)})},
	}})
	if len(events) == 0 || events[0].Type != "user_message" || deltaText(events, "text_delta") != "hello" {
		t.Fatalf("partial/final order: %+v", events)
	}
}
