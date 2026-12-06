package zotcontinuous

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

func taskLabel(t Task) string {
	var in toolMetadata
	_ = json.Unmarshal(t.Input, &in)
	label := strings.TrimSpace(strings.SplitN(in.Args.Key, "\n", 2)[0])
	if label == "" {
		label = in.Name
	}
	if label == "" {
		label = "task"
	}
	return shortLabel(label)
}
func terminalStatus(outcome string) string {
	switch outcome {
	case "", "completed":
		return "Completed"
	case "failed", "error":
		return "Failed"
	case "aborted", "cancelled":
		return "Cancelled"
	case "blocked":
		return "Blocked"
	default:
		return "Finished"
	}
}
func (a *activityState) toolStatus(t Task) string {
	if t.State == "terminal" {
		return terminalStatus(t.Outcome)
	}
	if t.WaitApproval != "" {
		return "Awaiting approval"
	}
	if t.Blocked != "" {
		return "Recovery needs attention"
	}
	if t.AbortRequested || t.State == "aborting" {
		return "Stopping"
	}
	if t.RetryAt != nil {
		return "Waiting to retry"
	}
	if t.WakeAt != nil {
		return "Waiting"
	}
	var cp taskCheckpoint
	_ = json.Unmarshal(t.Checkpoint, &cp)
	if cp.Subagent != "" || t.Phase == "subagent" {
		return "Running — waiting for subagent"
	}
	if len(t.WaitOn) > 0 {
		var labels []string
		for _, id := range t.WaitOn {
			dep, ok := a.tasks[id]
			if ok && dep.State == "terminal" {
				continue
			}
			if ok {
				labels = append(labels, taskLabel(dep))
			} else {
				labels = append(labels, "dependency")
			}
		}
		if len(labels) > 0 {
			return "Queued — waiting for " + strings.Join(labels, ", ")
		}
	}
	if t.State == "running" {
		return "Running"
	}
	return "Queued"
}
func (a *activityState) toolEvents() []zotrpc.Event {
	if !a.active() {
		return nil
	}
	ids := make([]string, 0, len(a.tasks))
	for id := range a.tasks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []zotrpc.Event
	for _, id := range ids {
		t := a.tasks[id]
		var in toolMetadata
		if json.Unmarshal(t.Input, &in) != nil || in.Name != "subagent" || in.CallID == "" {
			continue
		}
		text := a.toolStatus(t)
		if a.toolStates[id] == text {
			continue
		}
		a.toolStates[id] = text
		out = append(out, zotrpc.Event{Type: "tool_status", ID: in.CallID, Name: in.Name, Text: text})
	}
	return out
}
