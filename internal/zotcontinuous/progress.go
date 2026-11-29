package zotcontinuous

import (
	"encoding/json"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

// ToolProgress matches the actual continuous snapshot/commit record.
type ToolProgress struct {
	TaskID       string `json:"task_id"`
	CallID       string `json:"call_id"`
	ParentCallID string `json:"parent_call_id,omitempty"`
	Text         string `json:"text"`
	Truncated    bool   `json:"truncated,omitempty"`
}

const maxProgressBytes = 16 << 10

func boundedProgress(text string) string {
	if len(text) <= maxProgressBytes {
		return text
	}
	text = text[len(text)-maxProgressBytes:]
	for len(text) > 0 && !utf8.RuneStart(text[0]) {
		text = text[1:]
	}
	return text
}

type progressState struct{ latest map[string]zotrpc.Event }

func newProgressState() *progressState { return &progressState{latest: map[string]zotrpc.Event{}} }
func (p *progressState) put(rec ToolProgress, a *activityState) []zotrpc.Event {
	// Progress has no conversation field: only an actual owning task grants
	// visibility. A parent call ID alone is not proof of ownership.
	t, ok := a.tasks[rec.TaskID]
	if !ok || t.ConversationID != a.conversation || rec.CallID == "" {
		return nil
	}
	id := rec.CallID
	if rec.ParentCallID != "" {
		id = rec.ParentCallID
	}
	text := boundedProgress(rec.Text)
	if id != rec.CallID && text != "" {
		text = "[" + rec.CallID + "] " + text
	}
	var in toolMetadata
	_ = json.Unmarshal(t.Input, &in)
	name := in.Name
	if id != rec.CallID {
		name = ""
	} // the child's name is not the parent's name
	ev := zotrpc.Event{Type: "tool_progress", ID: id, Name: name, Text: text, ProgressSnapshot: true, ProgressSource: rec.CallID}
	if prev, exists := p.latest[rec.TaskID]; exists && prev.ID == ev.ID && prev.Text == ev.Text && prev.ProgressSource == ev.ProgressSource {
		return nil
	}
	p.latest[rec.TaskID] = ev
	return []zotrpc.Event{ev}
}
func (p *progressState) remove(task string) []zotrpc.Event {
	prev, ok := p.latest[task]
	if !ok {
		return nil
	}
	delete(p.latest, task)
	if prev.Text == "" {
		return nil
	}
	prev.Text = ""
	return []zotrpc.Event{prev}
}
func (p *progressState) clear() []zotrpc.Event {
	ids := make([]string, 0, len(p.latest))
	for id := range p.latest {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []zotrpc.Event
	for _, id := range ids {
		out = append(out, p.remove(id)...)
	}
	return out
}
func (p *progressState) prune(a *activityState) []zotrpc.Event {
	if !a.active() {
		return p.clear()
	}
	ids := make([]string, 0, len(p.latest))
	for id := range p.latest {
		if t, ok := a.tasks[id]; !ok || t.State == "terminal" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	var out []zotrpc.Event
	for _, id := range ids {
		out = append(out, p.remove(id)...)
	}
	return out
}
func (p *progressState) snapshot(s Snapshot, a *activityState) []zotrpc.Event {
	if !a.active() {
		return nil
	}
	var out []zotrpc.Event
	for _, rec := range s.Progress {
		if t, ok := a.tasks[rec.TaskID]; ok && t.State != "terminal" {
			out = append(out, p.put(rec, a)...)
		}
	}
	return out
}
func (p *progressState) operations(ops []operation, a *activityState) []zotrpc.Event {
	var out []zotrpc.Event
	for _, op := range ops {
		if !strings.HasPrefix(op.Key, "progress/") {
			continue
		}
		task := strings.TrimPrefix(op.Key, "progress/")
		if op.Delete {
			out = append(out, p.remove(task)...)
			continue
		}
		var rec ToolProgress
		if json.Unmarshal(op.Value, &rec) == nil && rec.TaskID == task {
			out = append(out, p.put(rec, a)...)
		}
	}
	return out
}
