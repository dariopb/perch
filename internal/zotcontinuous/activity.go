package zotcontinuous

import (
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

// These are deliberately small, compatible read-only projections of the
// continuous wire records. Never render raw input, checkpoint, args or errors.
type Task struct {
	ID             string          `json:"id"`
	ConversationID string          `json:"conversation_id"`
	Kind           string          `json:"kind"`
	Owner          string          `json:"owner"`
	Background     bool            `json:"background"`
	State          string          `json:"state"`
	Outcome        string          `json:"outcome"`
	Phase          string          `json:"phase"`
	Input          json.RawMessage `json:"input"`
	Result         json.RawMessage `json:"result"`
	Checkpoint     json.RawMessage `json:"checkpoint"`
	WaitOn         []string        `json:"wait_on"`
	WaitApproval   string          `json:"wait_approval"`
	WakeAt         *time.Time      `json:"wake_at"`
	RetryAt        *time.Time      `json:"retry_at"`
	AbortRequested bool            `json:"abort_requested"`
	Blocked        string          `json:"blocked"`
}
type Run struct {
	ID             string `json:"id"`
	ConversationID string `json:"conversation_id"`
	Phase          string `json:"phase"`
	Outcome        string `json:"outcome"`
	Attempt        int    `json:"attempt"`
}
type Approval struct {
	ID             string `json:"id"`
	ConversationID string `json:"conversation_id"`
	RunID          string `json:"run_id"`
	State          string `json:"state"`
	Tool           string `json:"tool"`
}
type Recovery struct {
	ConversationID string `json:"conversation_id"`
	RunID          string `json:"run_id"`
	Action         string `json:"action"`
	Automatic      bool   `json:"automatic"`
}
type submission struct {
	ID             string `json:"id"`
	ConversationID string `json:"conversation_id"`
	RequestID      string `json:"request_id"`
	State          string `json:"state"`
	Kind           string `json:"kind"`
}
type chain struct {
	ConversationID string   `json:"conversation_id"`
	RunID          string   `json:"run_id"`
	Task           string   `json:"task"`
	Submissions    []string `json:"submissions"`
}
type toolMetadata struct {
	CallID string `json:"call_id"`
	RunID  string `json:"run_id"`
	Name   string `json:"name"`
	Args   struct {
		Key string `json:"key"`
	} `json:"args"`
}
type taskCheckpoint struct {
	Subagent   string `json:"subagent"`
	Unresolved int    `json:"unresolved"`
	Attempt    int    `json:"attempt"`
}
type activityState struct {
	conversation string
	chain        *chain
	run          *Run
	recovery     *Recovery
	tasks        map[string]Task
	approvals    map[string]Approval
	submissions  map[string]submission
	text         string
	toolStates   map[string]string
}

func newActivityState(s Snapshot, conversation string) *activityState {
	a := &activityState{conversation: conversation, tasks: map[string]Task{}, approvals: map[string]Approval{}, submissions: map[string]submission{}, toolStates: map[string]string{}}
	if s.Chain != nil {
		var ch chain
		if json.Unmarshal(*s.Chain, &ch) == nil {
			a.chain = &ch
		}
	}
	if s.Run != nil && s.Run.ConversationID == conversation {
		a.run = s.Run
	}
	if s.Recovery != nil && s.Recovery.ConversationID == conversation {
		a.recovery = s.Recovery
	}
	for _, t := range s.Tasks {
		if t.ConversationID == conversation {
			a.tasks[t.ID] = t
		}
	}
	for _, ap := range s.Approvals {
		if ap.ConversationID == conversation {
			a.approvals[ap.ID] = ap
		}
	}
	for _, raw := range s.Queue {
		var sub submission
		if json.Unmarshal(raw, &sub) == nil && sub.ConversationID == conversation {
			a.submissions[sub.ID] = sub
		}
	}
	return a
}

// Fold all state before deriving activity or checking progress ownership. A
// progress key may precede its task key in the same atomic commit.
func (a *activityState) fold(ops []operation) {
	for _, op := range ops {
		switch {
		case op.Key == "chain/"+a.conversation:
			a.recovery = nil // snapshot recovery is a preview, not durable live state
			if op.Delete {
				a.chain = nil
				a.run = nil
				continue
			}
			var ch chain
			if json.Unmarshal(op.Value, &ch) == nil {
				a.chain = &ch
			}
		case op.Key == "run/"+a.conversation:
			if op.Delete {
				a.run = nil
				continue
			}
			var r Run
			if json.Unmarshal(op.Value, &r) == nil && r.ConversationID == a.conversation {
				a.run = &r
			}
		case strings.HasPrefix(op.Key, "task/"):
			id := strings.TrimPrefix(op.Key, "task/")
			if op.Delete {
				delete(a.tasks, id)
				continue
			}
			var t Task
			if json.Unmarshal(op.Value, &t) == nil {
				if t.ConversationID == a.conversation {
					a.recovery = nil
					a.tasks[id] = t
				} else {
					delete(a.tasks, id)
				}
			}
		case strings.HasPrefix(op.Key, "approval/"):
			id := strings.TrimPrefix(op.Key, "approval/")
			if op.Delete {
				delete(a.approvals, id)
				continue
			}
			var ap Approval
			if json.Unmarshal(op.Value, &ap) == nil && ap.ConversationID == a.conversation {
				a.recovery = nil
				a.approvals[id] = ap
			}
		case strings.HasPrefix(op.Key, "submission/"):
			id := strings.TrimPrefix(op.Key, "submission/")
			if op.Delete {
				delete(a.submissions, id)
				continue
			}
			var sub submission
			if json.Unmarshal(op.Value, &sub) == nil && sub.ConversationID == a.conversation {
				a.submissions[id] = sub
			}
		}
	}
}
func (a *activityState) active() bool {
	if a.chain != nil {
		if root, ok := a.tasks[a.chain.Task]; ok && root.State == "terminal" {
			return false
		}
		return true
	}
	return a.run != nil && a.run.Phase != "done" && a.run.Outcome == ""
}
func (a *activityState) status() string {
	active := a.active()
	// Pending submissions, not unrelated background/terminal tasks, keep queued
	// work visible after a scoped chain settlement.
	if !active {
		for _, s := range a.submissions {
			if s.Kind != "write" && (s.State == "queued" || s.State == "running") {
				return "Queued"
			}
		}
		return ""
	}
	status, priority := "Queued", 0
	choose := func(text string, rank int) {
		if rank > priority {
			status, priority = text, rank
		}
	}
	ids := make([]string, 0, len(a.tasks))
	for id := range a.tasks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		t := a.tasks[id]
		if t.Background || t.State == "terminal" {
			continue
		}
		if t.Blocked != "" {
			choose("Recovery needs attention", 100)
			continue
		}
		if t.AbortRequested || t.State == "aborting" {
			choose("Stopping", 90)
			continue
		}
		if t.WaitApproval != "" {
			choose("Awaiting approval", 80)
			continue
		}
		if t.RetryAt != nil {
			choose("Waiting to retry", 70)
			continue
		}
		var cp taskCheckpoint
		_ = json.Unmarshal(t.Checkpoint, &cp)
		if cp.Unresolved > 0 {
			choose("Recovering tool execution", 75)
			continue
		}
		if t.Phase == "subagent" || cp.Subagent != "" {
			choose("Waiting for subagent", 60)
			continue
		}
		if t.WakeAt != nil {
			if t.Kind == "zot.generation" && t.Phase == "request" && cp.Attempt > 1 {
				choose("Waiting to retry", 70)
			} else {
				choose("Waiting", 50)
			}
			continue
		}
		switch t.Kind {
		case "zot.tool":
			if t.State == "running" {
				choose("Executing tools", 40)
			} else if t.State == "waiting" || len(t.WaitOn) > 0 {
				choose("Waiting for tools", 20)
			} else {
				choose("Queued tools", 20)
			}
		case "zot.compaction":
			choose("Compacting context", 45)
		case "zot.generation":
			if t.Phase == "request" && t.State == "running" {
				choose("Thinking", 30)
			} else if t.Phase == "collect" {
				choose("Waiting for tools", 20)
			} else if t.State == "waiting" {
				choose("Waiting", 10)
			}
		default:
			if t.State == "waiting" || len(t.WaitOn) > 0 {
				choose("Waiting for tasks", 10)
			} else if t.State == "running" {
				choose("Working", 5)
			}
		}
	}
	for _, ap := range a.approvals {
		if ap.State == "pending" && (a.chain == nil || ap.RunID == a.chain.RunID) {
			choose("Awaiting approval", 80)
		}
	}
	if a.recovery != nil && !a.recovery.Automatic && (a.chain == nil || a.recovery.RunID == a.chain.RunID) {
		if a.recovery.Action == "approve" {
			choose("Awaiting approval", 80)
		} else {
			choose("Recovery needs attention", 100)
		}
	}
	if priority == 0 && a.run != nil && (a.chain == nil || a.tasks[a.chain.Task].ID == "") {
		switch a.run.Phase {
		case "request":
			status = "Thinking"
		case "tools":
			status = "Executing tools"
		}
	}
	return status
}
func (a *activityState) events() []zotrpc.Event {
	text := a.status()
	if text == a.text {
		return nil
	}
	a.text = text
	return []zotrpc.Event{{Type: "activity", Text: text}}
}

// Settlement clears execution ephemera but preserves the scoped submission
// queue, which can already contain the next admitted turn.
func (a *activityState) settle() {
	a.chain, a.run, a.recovery = nil, nil, nil
	a.tasks = map[string]Task{}
	a.approvals = map[string]Approval{}
	for id, s := range a.submissions {
		if s.State != "queued" {
			delete(a.submissions, id)
		}
	}
}
