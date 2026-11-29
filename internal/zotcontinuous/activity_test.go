package zotcontinuous

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func rawValue(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
func activeSnapshot(tasks ...Task) Snapshot {
	ch := rawValue(chain{ConversationID: "c", RunID: "r", Task: "g", Submissions: []string{"s"}})
	return Snapshot{Revision: 1, Conversation: Conversation{ID: "c"}, Chain: &ch, Tasks: tasks}
}
func TestActivityPhases(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name string
		task Task
		want string
	}{
		{"queued", Task{Kind: "zot.generation", Phase: "request", State: "pending"}, "Queued"},
		{"model", Task{Kind: "zot.generation", Phase: "request", State: "running"}, "Thinking"},
		{"tool", Task{Kind: "zot.tool", Phase: "run", State: "running"}, "Executing tools"},
		{"approval", Task{State: "waiting", WaitApproval: "a"}, "Awaiting approval"},
		{"retry", Task{State: "waiting", RetryAt: &now}, "Waiting to retry"},
		{"model retry", Task{Kind: "zot.generation", Phase: "request", State: "waiting", WakeAt: &now, Checkpoint: rawValue(map[string]any{"attempt": 2})}, "Waiting to retry"},
		{"timer", Task{State: "waiting", WakeAt: &now}, "Waiting"},
		{"subagent", Task{Kind: "zot.tool", State: "waiting", Phase: "subagent"}, "Waiting for subagent"},
		{"reconcile", Task{Kind: "zot.tool", State: "waiting", Checkpoint: rawValue(map[string]any{"unresolved": 2})}, "Recovering tool execution"},
		{"blocked", Task{State: "aborting", Blocked: strings.Repeat("secret args", 10000)}, "Recovery needs attention"},
		{"abort", Task{State: "aborting"}, "Stopping"},
		{"compact", Task{Kind: "zot.compaction", State: "running"}, "Compacting context"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.task.ID, tc.task.ConversationID = "g", "c"
			a := newActivityState(activeSnapshot(tc.task), "c")
			events := a.events()
			if len(events) != 1 || events[0].Type != "activity" || events[0].Text != tc.want {
				t.Fatalf("activity: %+v", events)
			}
			if len(a.events()) != 0 {
				t.Fatal("duplicate status")
			}
			tc.task.State = "terminal"
			a.fold([]operation{{Key: "task/g", Value: rawValue(tc.task)}})
			if got := a.events(); len(got) != 1 || got[0].Text != "" {
				t.Fatalf("terminal stale: %+v", got)
			}
		})
	}
}
func TestActivityOwnershipAndScopedQueue(t *testing.T) {
	a := newActivityState(activeSnapshot(Task{ID: "g", ConversationID: "c", Kind: "zot.generation", State: "running", Phase: "request"}), "c")
	a.fold([]operation{
		{Key: "task/foreign", Value: rawValue(Task{ID: "foreign", ConversationID: "other", WaitApproval: "a", State: "waiting"})},
		{Key: "approval/foreign", Value: rawValue(Approval{ID: "foreign", ConversationID: "other", RunID: "r", State: "pending"})},
		{Key: "submission/foreign", Value: rawValue(submission{ID: "foreign", ConversationID: "other", State: "queued"})},
	})
	if a.status() != "Thinking" {
		t.Fatal(a.status())
	}
	a.fold([]operation{{Key: "chain/c", Delete: true}})
	a.settle()
	if a.status() != "" {
		t.Fatalf("foreign queue leaked: %s", a.status())
	}
	a.fold([]operation{{Key: "submission/next", Value: rawValue(submission{ID: "next", ConversationID: "c", State: "queued"})}})
	a.settle()
	if a.status() != "Queued" {
		t.Fatalf("lost next admission: %s", a.status())
	}
	a.fold([]operation{{Key: "submission/next", Value: rawValue(submission{ID: "next", ConversationID: "c", State: "answered"})}})
	if a.status() != "" {
		t.Fatal("answered submission still active")
	}
}
func TestSnapshotRecoveryIsNotStaleAfterLiveTaskChange(t *testing.T) {
	s := activeSnapshot(Task{ID: "g", ConversationID: "c", Kind: "zot.generation", State: "running", Phase: "request"})
	s.Recovery = &Recovery{ConversationID: "c", RunID: "r", Action: "report"}
	a := newActivityState(s, "c")
	if a.status() != "Recovery needs attention" {
		t.Fatal(a.status())
	}
	a.fold([]operation{{Key: "task/g", Value: rawValue(s.Tasks[0])}})
	if a.status() != "Thinking" {
		t.Fatal(a.status())
	}
}
