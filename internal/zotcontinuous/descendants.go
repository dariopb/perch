package zotcontinuous

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

// Descendants use separate, read-only watches on the existing connection. A
// checkpoint is only a candidate: the snapshot must prove the exact parent
// conversation and call owner before any output or usage is exposed.
const maxDescendantWatches = 64
const maxDescendantDepth = 16

type descendant struct {
	id, watch, rootCall, rootTask, parent, label string
	depth                                        int
	last                                         uint64
	state                                        *activityState
	projector                                    *projector
	progress                                     *progressState
	totals                                       usageTotals
	model, log, status, rendered                 string
	ownerConversation, ownerCall                 string
	parentRun, parentCall                        string
	live, childSettled                           bool
	childActivity                                string
	historyBefore, historyFloor                  uint64
	historyMore                                  bool
	closed                                       bool
}
type descendantMonitor struct {
	client        *Client
	emit          func([]zotrpc.Event)
	nodes         map[string]*descendant
	watches       map[string]*descendant
	root          *activityState
	activityText  string
	seen          map[string]bool
	rootRun       string
	retryAfter    map[string]time.Time
	published     map[string]bool
	catalog       []Conversation
	catalogLoaded bool
}

func newDescendantMonitor(c *Client, emit func([]zotrpc.Event)) *descendantMonitor {
	return &descendantMonitor{client: c, emit: emit, nodes: map[string]*descendant{}, watches: map[string]*descendant{}, seen: map[string]bool{}, retryAfter: map[string]time.Time{}, published: map[string]bool{}}
}
func (m *descendantMonitor) discover(a *activityState, parent, rootCall string, depth int) {
	if parent == "" {
		m.root = a
		if a.chain != nil && m.rootRun != a.chain.RunID {
			m.rootRun = a.chain.RunID
			m.seen = map[string]bool{}
			m.retryAfter = map[string]time.Time{}
		}
	}
	// Unit projectors without a transport never make network calls.
	if m.client.conn == nil || (parent == "" && !a.active()) {
		return
	}
	ids := make([]string, 0, len(a.tasks))
	for id := range a.tasks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		t := a.tasks[id]
		var in toolMetadata
		var cp taskCheckpoint
		if t.Background || json.Unmarshal(t.Input, &in) != nil || in.Name != "subagent" || in.CallID == "" || in.RunID == "" || json.Unmarshal(t.Checkpoint, &cp) != nil || cp.Subagent == "" {
			continue
		}
		runID := ""
		if a.chain != nil {
			runID = a.chain.RunID
		} else if a.run != nil {
			runID = a.run.ID
		}
		if in.RunID != runID || m.seen[cp.Subagent] || time.Now().Before(m.retryAfter[cp.Subagent]) {
			continue
		}
		call := rootCall
		rootTask := id
		label := taskLabel(t)
		if parent != "" {
			p := m.nodes[parent]
			call = p.rootCall
			rootTask = p.rootTask
			label = p.label + " / " + label
		} else {
			call = in.CallID
		}
		label = shortLabel(label)
		if depth >= maxDescendantDepth || len(m.seen) >= maxDescendantWatches {
			m.monitoringGap(cp.Subagent, call, "Progress monitoring limit reached", true)
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		raw, err := m.client.call(ctx, "conversation.snapshot", map[string]any{"id": cp.Subagent, "limit": 1000})
		var snap Snapshot
		if err == nil {
			err = json.Unmarshal(raw, &snap)
		}
		if err == nil && (snap.Conversation.ID != cp.Subagent || snap.Conversation.Owner == nil || snap.Conversation.Owner.ConversationID != a.conversation || snap.Conversation.Owner.ID != "call/"+in.RunID+"/"+in.CallID) {
			err = fmt.Errorf("child ownership not verified")
		}
		if err != nil {
			cancel()
			m.monitoringGap(cp.Subagent, call, "Progress unavailable — could not verify child snapshot", true)
			m.retryAfter[cp.Subagent] = time.Now().Add(5 * time.Second)
			continue
		}
		n := &descendant{id: cp.Subagent, rootCall: call, rootTask: rootTask, parent: parent, label: label, depth: depth, last: snap.Revision, state: newActivityState(snap, cp.Subagent), projector: newProjector(), progress: newProgressState(), model: snap.Conversation.Config.Model, ownerConversation: a.conversation, ownerCall: "call/" + in.RunID + "/" + in.CallID, parentRun: in.RunID, parentCall: in.CallID}
		if snap.Usage != nil {
			n.totals = *snap.Usage
		}
		// Store before watching so buffered frames have a registered owner.
		m.nodes[n.id] = n
		m.seen[n.id] = true
		m.monitoringGap(n.id, "", "", snap.Usage == nil)
		if n.state.active() {
			_, n.watch, err = m.client.request(ctx, "conversation.watch", map[string]any{"id": n.id, "after": snap.Revision, "live_partials": true})
			if err == nil {
				m.watches[n.watch] = n
			} else {
				n.closed = true
				n.status = "Progress unavailable — child watch failed"
				m.monitoringGap(n.id, n.rootCall, n.status, true)
			}
		} else {
			n.closed = true
		}
		cancel()
		m.hydrateTasks(n.state)
		m.publishChildSnapshot(n, snap)
		m.restoreHistorical(snap, n.label, depth+1)
		for _, e := range snap.Entries {
			m.record(n, n.projector.entry(e))
		}
		if snap.Partial != nil && n.state.active() {
			m.record(n, n.projector.partial(*snap.Partial))
		}
		m.record(n, n.progress.snapshot(snap, n.state))
		n.live = true
		m.update(n)
		m.emit([]zotrpc.Event{n.totals.event("child/"+n.id, "unknown")})
		m.discover(n.state, n.id, n.rootCall, depth+1)
	}
	if parent == "" {
		m.emit(m.activity(a))
	}
}
func shortLabel(s string) string {
	s = strings.TrimSpace(strings.SplitN(s, "\n", 2)[0])
	if len(s) > 200 {
		s = s[:200]
		for !utf8.ValidString(s) && len(s) > 0 {
			s = s[:len(s)-1]
		}
	}
	return s
}
func (m *descendantMonitor) record(n *descendant, events []zotrpc.Event) {
	if n.live {
		m.childEvents(n, events)
	}
	for _, ev := range events {
		var text string
		switch ev.Type {
		case "text_delta":
			text = ev.Delta
		case "reasoning_delta":
			text = "\nReasoning: " + ev.Delta
		case "tool_call":
			text = "\nTool: " + ev.Name + "\n"
		case "tool_result":
			text = "\nTool result: "
			if ev.IsError {
				text += "failed\n"
			}
			for _, b := range ev.Content {
				text += b.Text
			}
			text += "\n"
		case "tool_progress":
			// Replaceable progress is rendered separately, not appended repeatedly.
			continue
		default:
			continue
		}
		n.log = boundedProgress(n.log + text)
	}
}
func (m *descendantMonitor) update(n *descendant) {
	status := n.state.status()
	if !n.state.active() {
		status = "Completed"
		if n.state.run != nil {
			status = terminalStatus(n.state.run.Outcome)
		}
		for _, t := range n.state.tasks {
			if t.Kind == "zot.generation" && t.State == "terminal" && t.Outcome != "" && t.Outcome != "completed" {
				status = terminalStatus(t.Outcome)
			}
		}
	}
	if n.closed && n.state.active() {
		status = n.status
	}
	if status == "" {
		status = "Completed"
	}
	if !n.closed && n.state.chain != nil {
		if t, ok := n.state.tasks[n.state.chain.Task]; ok {
			var cp struct {
				Turn int `json:"turn"`
			}
			_ = json.Unmarshal(t.Checkpoint, &cp)
			if cp.Turn > 0 {
				status += fmt.Sprintf(" (turn %d)", cp.Turn)
			}
		}
	}
	n.status = status
	if n.live {
		events := n.state.toolEvents()
		if n.childActivity != status {
			events = append(events, zotrpc.Event{Type: "activity", Text: status})
			n.childActivity = status
		}
		m.childEvents(n, events)
		if !n.state.active() && !n.childSettled {
			stop := "end_turn"
			if status == "Cancelled" {
				stop = "aborted"
			}
			if status == "Failed" {
				stop = "error"
			}
			m.childEvents(n, []zotrpc.Event{{Type: "turn_end", Stop: stop}, {Type: "done"}})
			n.childSettled = true
		}
	}
	var pending []string
	ids := make([]string, 0, len(n.state.tasks))
	for id := range n.state.tasks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		t := n.state.tasks[id]
		if t.Kind == "zot.tool" && t.State != "terminal" {
			pending = append(pending, taskLabel(t)+": "+n.state.toolStatus(t))
		}
	}
	var progress []string
	for _, ev := range n.progress.latest {
		if ev.Text != "" {
			progress = append(progress, ev.Text)
		}
	}
	sort.Strings(progress)
	header := "[" + n.label + "] " + status + "\n" + strings.Join(pending, "\n") + "\n"
	header = boundedProgress(header)
	body := boundedProgress(n.log + "\n" + strings.Join(progress, "\n"))
	if len(header)+len(body) > maxProgressBytes {
		body = body[len(body)-(maxProgressBytes-len(header)):]
		for len(body) > 0 && !utf8.RuneStart(body[0]) {
			body = body[1:]
		}
	}
	text := header + body
	if text == n.rendered {
		return
	}
	n.rendered = text
	m.emit([]zotrpc.Event{{Type: "tool_progress", ID: n.rootCall, Name: "subagent", ProgressSource: "conversation/" + n.id, ProgressSnapshot: true, Text: text}})
	// The invocation message is visible even when the tool's details are collapsed.
	m.emit([]zotrpc.Event{{Type: "tool_status", ID: n.rootCall, Text: n.label + ": " + status}})
}
func (m *descendantMonitor) frame(raw json.RawMessage) bool {
	var f struct {
		Type, ID string
		WatchID  string `json:"watch_id"`
		Commit   commit
		Partial  *Partial
	}
	if json.Unmarshal(raw, &f) != nil {
		return false
	}
	id := f.WatchID
	if id == "" {
		id = f.ID
	}
	n, ok := m.watches[id]
	if !ok {
		return false
	}
	if n.closed {
		return true
	}
	switch f.Type {
	case "watch_end", "response":
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, watch, err := m.client.request(ctx, "conversation.watch", map[string]any{"id": n.id, "after": n.last, "live_partials": true})
		cancel()
		if err != nil && m.resnapshot(n) {
			// Fresh snapshot/watch replaces only this child's observation.
		} else if err != nil {
			n.closed = true
			n.status = "Progress unavailable — child watch interrupted"
			m.monitoringGap(n.id, n.rootCall, n.status, true)
		} else {
			delete(m.watches, n.watch)
			n.watch = watch
			m.watches[watch] = n
		}
	case "partial":
		if f.Partial != nil && f.Partial.PreviewAfter >= n.last {
			m.record(n, n.projector.partial(*f.Partial))
		}
	case "commit":
		if f.Commit.Revision <= n.last {
			return true
		}
		// A configuration commit must not silently change the observed owner.
		for _, op := range f.Commit.Operations {
			if op.Key == "conversation/"+n.id && !op.Delete {
				var cv Conversation
				if json.Unmarshal(op.Value, &cv) != nil || cv.Owner == nil || cv.Owner.ConversationID != n.ownerConversation || cv.Owner.ID != n.ownerCall {
					m.cancel(n)
					n.status = "Progress unavailable — child ownership changed"
					m.monitoringGap(n.id, n.rootCall, n.status, true)
					return true
				}
				n.model = cv.Config.Model
				m.childEvents(n, []zotrpc.Event{{Type: "state_changed", State: &zotrpc.State{Model: cv.Config.Model, Provider: cv.Config.Provider, Reasoning: cv.Config.Reasoning}}})
			}
		}
		n.last = f.Commit.Revision
		n.state.fold(f.Commit.Operations)
		sort.SliceStable(f.Commit.Operations, func(i, j int) bool { return f.Commit.Operations[i].Key < f.Commit.Operations[j].Key })
		var entries []Entry
		var partial *Partial
		for _, op := range f.Commit.Operations {
			if op.Delete {
				continue
			}
			if strings.HasPrefix(op.Key, "entry/"+n.id+"/") {
				var e Entry
				if json.Unmarshal(op.Value, &e) == nil {
					entries = append(entries, e)
				}
			}
			if op.Key == "partial/"+n.id {
				var p Partial
				if json.Unmarshal(op.Value, &p) == nil {
					partial = &p
				}
			}
		}
		resetObserved := false
		for _, e := range entries {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := m.client.hydrateEntry(ctx, n.id, &e)
			cancel()
			if err != nil {
				m.monitoringGap(n.id, n.rootCall, "Could not recover child message attachments", true)
				continue
			}
			if e.Type == "reset" {
				resetObserved = true
				if n.live {
					m.childEvents(n, []zotrpc.Event{{Type: "history_reset"}})
				}
				n.log = ""
				n.projector = newProjector()
				partial = nil
				continue
			}
			if e.Type == "assistant" && partial != nil {
				m.record(n, n.projector.partial(*partial))
				partial = nil
			}
			m.record(n, n.projector.entry(e))
		}
		if partial != nil {
			m.record(n, n.projector.partial(*partial))
		}
		m.record(n, n.progress.operations(f.Commit.Operations, n.state))
		m.record(n, n.progress.prune(n.state))
		before := n.totals
		var childUsage usageTotals
		m.childEvents(n, usageOperations(f.Commit.Operations, n.id, &childUsage, true))
		usageOperations(f.Commit.Operations, n.id, &n.totals, false)
		if before != n.totals {
			m.emit([]zotrpc.Event{n.totals.event("child/"+n.id, "unknown")})
		}
		if resetObserved {
			if !m.resnapshot(n) {
				m.monitoringGap(n.id, n.rootCall, "Could not refresh child archived history after reset", true)
			}
		}
		m.discover(n.state, n.id, n.rootCall, n.depth+1)
		if !n.state.active() {
			m.cancel(n)
		}
	}
	m.update(n)
	if m.root != nil {
		m.emit(m.activity(m.root))
	}
	return true
}
func (m *descendantMonitor) activity(a *activityState) []zotrpc.Event {
	if m.client.conn == nil {
		return a.events()
	}
	text := a.status()
	if a.active() {
		var details []string
		for _, n := range m.nodes {
			if !n.closed {
				details = append(details, shortLabel(n.label+": "+n.status))
			}
		}
		sort.Strings(details)
		if len(details) > 0 {
			text += " — " + strings.Join(details, "; ")
		}
	}
	text = boundedProgress(text)
	if text == m.activityText {
		return nil
	}
	m.activityText = text
	a.text = text
	return []zotrpc.Event{{Type: "activity", Text: text}}
}
func (m *descendantMonitor) cancel(n *descendant) {
	if n.closed {
		return
	}
	n.closed = true
	if n.watch != "" && m.client.conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, _ = m.client.call(ctx, "watch.cancel", map[string]any{"watch_id": n.watch})
		cancel()
	}
}
func (m *descendantMonitor) prune(root *activityState) {
	for _, n := range m.nodes {
		t, ok := root.tasks[n.rootTask]
		if !root.active() || !ok || t.State == "terminal" {
			m.refreshFinalUsage(n)
			m.cancel(n)
			delete(m.watches, n.watch)
			delete(m.nodes, n.id)
		}
	}
}
func (m *descendantMonitor) close() {
	for _, n := range m.nodes {
		m.cancel(n)
	}
}
