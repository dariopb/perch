package zotcontinuous

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestProjectLoopMixedMultiRoundCommitKeepsEntryOrder(t *testing.T) {
	s := activeSnapshot(
		Task{ID: "t1", ConversationID: "c", Kind: "zot.tool", State: "running"},
		Task{ID: "t2", ConversationID: "c", Kind: "zot.tool", State: "running"},
	)
	// Deliberately shuffled operations: entry keys, not wire order, define history.
	events := runProjection(s, commit{Revision: 2, Operations: []operation{
		{Key: "entry/c/0006", Value: rawValue(Entry{Type: "assistant", Message: json.RawMessage(`{"content":[{"text":"finished"}]}`)})},
		{Key: "progress/t2", Value: rawValue(ToolProgress{TaskID: "t2", CallID: "call2", Text: "second progress"})},
		{Key: "entry/c/0004", Value: rawValue(Entry{Type: "assistant", Message: json.RawMessage(`{"content":[{"text":"next round"},{"id":"call2","name":"bash","arguments":{}}]}`)})},
		{Key: "entry/c/0003", Value: rawValue(Entry{Type: "tool_result", Message: json.RawMessage(`{"content":[{"call_id":"call1","content":[{"text":"first result"}]}]}`)})},
		{Key: "entry/c/0001", Value: rawValue(Entry{Type: "user", Content: "go"})},
		{Key: "progress/t1", Value: rawValue(ToolProgress{TaskID: "t1", CallID: "call1", Text: "first progress"})},
		{Key: "entry/c/0005", Value: rawValue(Entry{Type: "tool_result", Message: json.RawMessage(`{"content":[{"call_id":"call2","content":[{"text":"second result"}]}]}`)})},
		{Key: "entry/c/0002", Value: rawValue(Entry{Type: "assistant", Message: json.RawMessage(`{"content":[{"id":"call1","name":"bash","arguments":{}}]}`)})},
	}})
	want := []string{"user_message", "tool_call", "tool_progress", "tool_progress", "tool_result", "text_delta", "tool_call", "tool_result", "text_delta"}
	if got := eventTypes(events); !reflect.DeepEqual(got, want) {
		t.Fatalf("order %v, want %v; events %+v", got, want, events)
	}
	if events[1].ID != "call1" || events[2].ID != "call1" || events[3].ID != "call2" || events[4].ID != "call1" || events[6].ID != "call2" || events[7].ID != "call2" {
		t.Fatalf("calls/progress/results mismatched: %+v", events)
	}
	if events[5].Delta != "next round" || events[8].Delta != "finished" {
		t.Fatalf("assistant text reordered: %+v", events)
	}
}

func TestProjectLoopSameCommitResetDoesNotReplayEarlierResults(t *testing.T) {
	events := runProjection(Snapshot{Revision: 1}, commit{Revision: 2, Operations: []operation{
		{Key: "entry/c/0005", Value: rawValue(Entry{Type: "tool_result", Message: json.RawMessage(`{"content":[{"call_id":"new","content":[{"text":"new result"}]}]}`)})},
		{Key: "entry/c/0002", Value: rawValue(Entry{Type: "tool_result", Message: json.RawMessage(`{"content":[{"call_id":"old","content":[{"text":"old result"}]}]}`)})},
		{Key: "entry/c/0003", Value: rawValue(Entry{Type: "reset"})},
		{Key: "entry/c/0001", Value: rawValue(Entry{Type: "assistant", Message: json.RawMessage(`{"content":[{"id":"old","name":"bash","arguments":{}}]}`)})},
		{Key: "entry/c/0004", Value: rawValue(Entry{Type: "assistant", Message: json.RawMessage(`{"content":[{"text":"fresh"},{"id":"new","name":"bash","arguments":{}}]}`)})},
	}})
	want := []string{"tool_call", "tool_result", "history_reset", "text_delta", "tool_call", "tool_result"}
	if got := eventTypes(events); !reflect.DeepEqual(got, want) {
		t.Fatalf("reset order %v, want %v; events %+v", got, want, events)
	}
	if events[1].ID != "old" || events[3].Delta != "fresh" || events[5].ID != "new" {
		t.Fatalf("stale result after reset: %+v", events)
	}
}
