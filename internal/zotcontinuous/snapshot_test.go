package zotcontinuous

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestActualSnapshotWireRestoresPartialNestedProgressAndActivity(t *testing.T) {
	var s Snapshot
	err := json.Unmarshal([]byte(`{
 "revision":12,"conversation":{"id":"c"},
 "chain":{"conversation_id":"c","run_id":"r","task":"g","submissions":["s"]},
 "run":{"id":"r","conversation_id":"c","phase":"tools","attempt":1},
 "tasks":[
  {"id":"g","conversation_id":"c","kind":"zot.generation","phase":"collect","state":"waiting"},
  {"id":"t","conversation_id":"c","kind":"zot.tool","owner":"g","phase":"run","state":"running","input":{"call_id":"parent/n/child","name":"bash","args":{"secret":"never a status"}}}
 ],
 "partial":{"run_id":"r","turn":1,"attempt":1,"text":"hello","reasoning":"think","reasoning_bytes":5},
 "progress":[{"task_id":"t","call_id":"parent/n/child","parent_call_id":"parent","text":"latest","truncated":true}],
 "approvals":[],"queue":[],"entries":[],
 "recovery":{"conversation_id":"c","run_id":"r","action":"continue","automatic":true,"detail":"not a status"}
 }`), &s)
	if err != nil {
		t.Fatal(err)
	}
	events := (&Client{initial: s}).History()
	want := []string{"assistant_start", "text_delta", "reasoning_delta", "tool_progress", "activity"}
	if !reflect.DeepEqual(eventTypes(events), want) || events[3].Text != "[parent/n/child] latest" || events[3].ID != "parent" || events[3].ProgressSource != "parent/n/child" || events[4].Text != "Executing tools" {
		t.Fatalf("snapshot wire projection: %+v", events)
	}
	if got := runProjection(s); len(got) != 0 {
		t.Fatalf("history restored twice: %+v", got)
	}
}
func TestTerminalRootClearsProgressAndActivityWithoutChainDelete(t *testing.T) {
	s := activeSnapshot(Task{ID: "g", ConversationID: "c", Kind: "zot.generation", State: "running", Phase: "request"}, Task{ID: "t", ConversationID: "c", Kind: "zot.tool", State: "running"})
	s.Progress = []ToolProgress{{TaskID: "t", CallID: "call", Text: "latest"}}
	events := runProjection(s, commit{Revision: 2, Operations: []operation{{Key: "task/g", Value: rawValue(Task{ID: "g", ConversationID: "c", State: "terminal"})}}})
	if len(events) != 2 || events[0].Type != "tool_progress" || events[0].Text != "" || events[1].Type != "activity" || events[1].Text != "" {
		t.Fatalf("terminal stale state: %+v", events)
	}
}
