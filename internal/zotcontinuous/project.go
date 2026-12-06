package zotcontinuous

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

type Config struct {
	Provider, Model, Reasoning string
	All                        map[string]any
}

func (c *Config) UnmarshalJSON(raw []byte) error {
	if err := json.Unmarshal(raw, &c.All); err != nil {
		return err
	}
	c.Provider, _ = c.All["provider"].(string)
	c.Model, _ = c.All["model"].(string)
	c.Reasoning, _ = c.All["reasoning"].(string)
	return nil
}

type Conversation struct {
	ID, Title     string
	Revision      uint64
	EntrySequence uint64 `json:"entry_sequence"`
	Config        Config
	Owner         *struct {
		ConversationID string `json:"conversation_id"`
		ID             string `json:"id"`
	} `json:"owner,omitempty"`
}
type Entry struct {
	ID, Type, Content  string
	SubmissionID       string `json:"submission_id"`
	ConversationID     string `json:"conversation_id"`
	Message            json.RawMessage
	Images             []zotrpc.Image                    `json:"images,omitempty"`
	RecoveredMessage   json.RawMessage                   `json:"-"`
	RecoveredResources map[string]zotrpc.MessageResource `json:"-"`
	RecoveredTurnID    string                            `json:"-"`
	Sequence           uint64                            `json:"-"`
	Archived           bool                              `json:"-"`
	ArchiveReset       uint64                            `json:"-"`
	Time               time.Time
}
type Partial struct {
	RunID           string `json:"run_id"`
	Turn, Attempt   int
	Text, Reasoning string
	ReasoningBytes  int64  `json:"reasoning_bytes"`
	PreviewAfter    uint64 `json:"preview_after"`
	Final           bool
}
type Snapshot struct {
	Revision        uint64
	Conversation    Conversation
	Entries         []Entry
	Queue           []json.RawMessage
	Chain           *json.RawMessage
	Partial         *Partial
	Run             *Run
	Tasks           []Task
	Approvals       []Approval
	Recovery        *Recovery
	Progress        []ToolProgress
	Usage           *usageTotals
	More            bool
	HistoryBefore   uint64 `json:"-"`
	HistoryFloor    uint64 `json:"-"`
	IncludeArchived bool   `json:"-"`
}
type operation struct {
	Key    string
	Value  json.RawMessage
	Delete bool
}
type commit struct {
	Revision   uint64
	Operations []operation
}

type projector struct {
	text, identity string
	reasoningBytes int64
}

func newProjector() *projector { return &projector{} }
func (p *projector) partial(part Partial) []zotrpc.Event {
	if part.Final {
		return nil
	}
	var out []zotrpc.Event
	identity := fmt.Sprintf("%s/%d/%d", part.RunID, part.Turn, part.Attempt)
	if p.identity != identity {
		p.identity, p.text, p.reasoningBytes = identity, "", 0
		out = append(out, zotrpc.Event{Type: "assistant_start"})
	}
	if strings.HasPrefix(part.Text, p.text) && len(part.Text) > len(p.text) {
		out = append(out, zotrpc.Event{Type: "text_delta", Delta: part.Text[len(p.text):]})
		p.text = part.Text
	}
	if part.ReasoningBytes > p.reasoningBytes {
		start := int64(len(part.Reasoning)) - (part.ReasoningBytes - p.reasoningBytes)
		if start < 0 {
			start = 0
		}
		if start > int64(len(part.Reasoning)) {
			start = int64(len(part.Reasoning))
		}
		out = append(out, zotrpc.Event{Type: "reasoning_delta", Delta: part.Reasoning[start:]})
		p.reasoningBytes = part.ReasoningBytes
	}
	return out
}

func decodeBlocks(raw json.RawMessage) []zotrpc.ContentBlock {
	var msg struct{ Content []json.RawMessage }
	_ = json.Unmarshal(raw, &msg)
	var blocks []zotrpc.ContentBlock
	for _, b := range msg.Content {
		var v struct {
			Type, Text, ID, Name, CallID, MimeType string
			Summary                                string
			Args, Arguments                        json.RawMessage
			IsError                                bool   `json:"is_error"`
			Call                                   string `json:"call_id"`
			Mime                                   string `json:"mime_type"`
			Content                                []zotrpc.ContentBlock
		}
		_ = json.Unmarshal(b, &v)
		block := zotrpc.ContentBlock{Type: "text", Text: v.Text}
		switch {
		case v.Name != "" && v.ID != "":
			args := v.Arguments
			if len(args) == 0 {
				args = v.Args
			}
			block = zotrpc.ContentBlock{Type: "tool_call", ID: v.ID, Name: v.Name, Args: args}
		case v.Call != "":
			// Zot's stored blocks omit type tags. Normalize nested text/image blocks.
			for i := range v.Content {
				if v.Content[i].Type == "" {
					v.Content[i].Type = "text"
				}
			}
			block = zotrpc.ContentBlock{Type: "tool_result", CallID: v.Call, IsError: v.IsError, Content: v.Content}
		case v.Summary != "":
			block = zotrpc.ContentBlock{Type: "reasoning", Text: v.Summary}
		case v.Mime != "":
			block = zotrpc.ContentBlock{Type: "image", MimeType: v.Mime}
		}
		blocks = append(blocks, block)
	}
	return blocks
}
func (p *projector) entry(e Entry) []zotrpc.Event {
	var out []zotrpc.Event
	switch e.Type {
	case "user", "steer", "continue":
		out = append(out, userEntryEvent(e))
	case "assistant":
		blocks := decodeBlocks(e.Message)
		var text strings.Builder
		for _, block := range blocks {
			if block.Type == "text" {
				text.WriteString(block.Text)
			}
		}
		final := text.String()
		if strings.HasPrefix(final, p.text) {
			if len(final) > len(p.text) {
				out = append(out, zotrpc.Event{Type: "text_delta", Delta: final[len(p.text):]})
			}
		} else {
			out = append(out, zotrpc.Event{Type: "assistant_start"}, zotrpc.Event{Type: "text_delta", Delta: final})
		}
		for _, block := range blocks {
			if block.Type == "reasoning" && p.reasoningBytes == 0 {
				out = append(out, zotrpc.Event{Type: "reasoning_delta", Delta: block.Text})
			}
			if block.Type == "tool_call" {
				out = append(out, zotrpc.Event{Type: "tool_call", ID: block.ID, Name: block.Name, Args: block.Args})
			}
		}
		p.identity, p.text, p.reasoningBytes = "", "", 0
	case "tool_result":
		for _, block := range decodeBlocks(e.Message) {
			if block.Type == "tool_result" {
				out = append(out, zotrpc.Event{Type: "tool_result", ID: block.CallID, IsError: block.IsError, Content: block.Content})
			}
		}
	}
	return out
}

// ProjectHistory projects a fetched page without opening a host or admitting work.
func ProjectHistory(s Snapshot) []zotrpc.Event { return (&Client{initial: s}).History() }

// History projects the latest bounded history page, without resubmitting it.
func (c *Client) History() []zotrpc.Event {
	p := newProjector()
	var out []zotrpc.Event
	active := false
	entries := c.initial.Entries
	for i, e := range entries {
		if e.Type == "reset" && !c.initial.IncludeArchived {
			entries = c.initial.Entries[i+1:]
		}
	}
	for _, e := range entries {
		if e.ConversationID == "" {
			e.ConversationID = c.initial.Conversation.ID
		}
		if e.Type == "user" && active {
			out = append(out, zotrpc.Event{Type: "done"})
			active = false
		}
		if e.Type == "reset" {
			if c.initial.IncludeArchived {
				if active {
					out = append(out, zotrpc.Event{Type: "done"})
				}
				active = false
				p = newProjector()
				continue
			}
			out = append(out, zotrpc.Event{Type: "history_reset"})
			active = false
			p = newProjector()
			continue
		}
		if e.Type == "user" || e.Type == "steer" || e.Type == "continue" {
			active = true
		}
		out = append(out, p.entry(e)...)
	}
	if c.initial.Chain == nil {
		if active {
			out = append(out, zotrpc.Event{Type: "done"})
		}
	} else if c.initial.Partial != nil {
		out = append(out, p.partial(*c.initial.Partial)...)
	}
	a := newActivityState(c.initial, c.initial.Conversation.ID)
	suffixStart := len(out)
	// The snapshot exposes lifetime root totals, not per-run ledger rows. Do
	// not misattribute past turns' tokens to the restored active turn.
	if a.active() && c.initial.Usage != nil {
		out = append(out, zotrpc.Event{Type: "usage", UsageID: "history/root", UsageIncomplete: true})
	}
	out = append(out, newProgressState().snapshot(c.initial, a)...)
	out = append(out, a.toolEvents()...)
	out = append(out, a.events()...)
	if a.chain != nil {
		for i := suffixStart; i < len(out); i++ {
			out[i].RunID = a.chain.RunID
		}
	}
	if c.initial.Usage != nil {
		out = append(out, zotrpc.Event{Type: "accounting", Accounting: c.initial.Usage.accounting()})
	}
	return out
}

func (c *Client) projectLoop(snap Snapshot) {
	defer close(c.events)
	p := newProjector()
	a := newActivityState(snap, c.conversation)
	progress := newProgressState()
	// History() rendered activity and progress too. Seed dedupe, don't emit.
	_ = progress.snapshot(snap, a)
	_ = a.events()
	_ = a.toolEvents()
	totals := usageTotals{}
	if snap.Usage != nil {
		totals = *snap.Usage
	}
	// History() rendered this prefix before live events are applied.
	if snap.Partial != nil && snap.Chain != nil {
		_ = p.partial(*snap.Partial)
	}
	last := snap.Revision
	own := map[string]bool{}
	emit := func(events []zotrpc.Event) {
		for _, ev := range events {
			if ev.RunID == "" && a.chain != nil {
				ev.RunID = a.chain.RunID
			}
			select {
			case c.events <- ev:
			case <-c.done:
				return
			}
		}
	}
	descendants := newDescendantMonitor(c, emit)
	defer descendants.close()
	descendants.restoreHistorical(snap, "", 0)
	if a.active() {
		descendants.hydrateTasks(a)
	}
	descendants.discover(a, "", "", 0)
	for {
		var raw json.RawMessage
		select {
		case page := <-c.historyRequests:
			if page.Conversation.ID == c.conversation || descendants.published[page.Conversation.ID] {
				descendants.restoreHistorical(page, "", 0)
			}
			continue
		case frame, ok := <-c.frames:
			if !ok {
				return
			}
			raw = frame
		}
		if descendants.frame(raw) {
			continue
		}
		var frame struct {
			Type, ID string
			WatchID  string `json:"watch_id"`
			Commit   commit
			Partial  *Partial
			Error    string
			Code     string
		}
		if json.Unmarshal(raw, &frame) != nil {
			continue
		}
		if frame.WatchID != "" && frame.WatchID != c.watch {
			continue
		}
		if frame.Type == "response" && frame.ID != c.watch {
			continue
		}
		switch frame.Type {
		case "watch_end", "response":
			// A dropped watch is resumed from the last durable barrier. No prompt is
			// retried. Expired cursors or disconnections are surfaced, not guessed.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := c.startWatch(ctx, last)
			cancel()
			if err != nil {
				emit([]zotrpc.Event{{Type: "error", Message: err.Error()}})
				c.Close()
				return
			}
			continue
		case "partial":
			if frame.Partial != nil && frame.Partial.PreviewAfter >= last {
				emit(p.partial(*frame.Partial))
			}
			continue
		case "commit":
		default:
			continue
		}
		cm := frame.Commit
		if cm.Revision <= last {
			continue
		}
		sort.SliceStable(cm.Operations, func(i, j int) bool { return cm.Operations[i].Key < cm.Operations[j].Key })
		// Admission and its user entry can arrive before the submit response.
		for _, op := range cm.Operations {
			if op.Delete || !strings.HasPrefix(op.Key, "submission/") {
				continue
			}
			var sub submission
			if json.Unmarshal(op.Value, &sub) != nil || sub.ConversationID != c.conversation {
				continue
			}
			c.mu.Lock()
			ours := c.ownRequests[sub.RequestID]
			if ours {
				delete(c.ownRequests, sub.RequestID)
			}
			c.mu.Unlock()
			if err := c.messages.bind(c.conversation, sub.RequestID, sub.ID); err != nil {
				emit([]zotrpc.Event{{Type: "warning", Message: "attachment metadata admission binding failed; recovery will use the stable request identity"}})
			}
			if ours {
				own[sub.ID] = true
			}
		}
		previousChain := a.chain
		a.fold(cm.Operations)
		var entries []Entry
		var partials []Partial
		settled := false
		stop := "end_turn"
		for _, op := range cm.Operations {
			switch {
			case op.Key == "conversation/"+c.conversation && !op.Delete:
				var conversation Conversation
				if json.Unmarshal(op.Value, &conversation) == nil {
					emit([]zotrpc.Event{{Type: "state_changed", State: &zotrpc.State{
						Provider: conversation.Config.Provider, Model: conversation.Config.Model, Reasoning: conversation.Config.Reasoning, Revision: conversation.Revision,
					}}})
				}
			case op.Key == "chain/"+c.conversation && op.Delete:
				settled = true
			case strings.HasPrefix(op.Key, "entry/"+c.conversation+"/") && !op.Delete:
				var e Entry
				if json.Unmarshal(op.Value, &e) == nil {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					err := c.hydrateEntry(ctx, c.conversation, &e)
					cancel()
					if err != nil {
						emit([]zotrpc.Event{{Type: "error", Message: "could not recover structured user message"}})
						c.Close()
						return
					}
					entries = append(entries, e)
				}
			case op.Key == "partial/"+c.conversation && !op.Delete:
				var part Partial
				if json.Unmarshal(op.Value, &part) == nil {
					partials = append(partials, part)
				}
			case strings.HasPrefix(op.Key, "submission/") && !op.Delete:
				var sub submission
				if json.Unmarshal(op.Value, &sub) != nil || sub.ConversationID != c.conversation {
					continue
				}
				// Only submissions answered by this chain determine its stop.
				belongs := false
				if previousChain != nil {
					for _, id := range previousChain.Submissions {
						if id == sub.ID {
							belongs = true
						}
					}
				}
				if !belongs {
					continue
				}
				if sub.State == "aborted" {
					stop = "aborted"
				}
				if sub.State == "failed" {
					stop = "error"
				}
			}
		}
		// Keep entries in sorted chronological order. Inject progress once before
		// the first result; progress for later calls is buffered by the mapper
		// until those calls are committed. Reset commits suppress progress.
		hasReset := false
		for _, e := range entries {
			if e.Type == "reset" {
				hasReset = true
			}
		}
		progressEmitted := false
		emitProgress := func() {
			if !hasReset && !progressEmitted {
				emit(progress.operations(cm.Operations, a))
				progressEmitted = true
			}
		}
		reset := false
		for _, e := range entries {
			if e.Type == "tool_result" {
				emitProgress()
			}
			if e.Type == "user" && own[e.SubmissionID] {
				delete(own, e.SubmissionID)
				continue
			}
			if e.Type == "reset" {
				emit([]zotrpc.Event{{Type: "history_reset"}})
				p = newProjector()
				reset = true
				continue
			}
			if e.Type == "assistant" && !reset {
				for _, part := range partials {
					emit(p.partial(part))
				}
				partials = nil
			}
			emit(p.entry(e))
		}
		if !reset {
			for _, part := range partials {
				emit(p.partial(part))
			}
		}
		emitProgress()
		usageEvents := usageOperations(cm.Operations, c.conversation, &totals, true)
		emit(usageEvents)
		if len(usageEvents) > 0 {
			emit([]zotrpc.Event{{Type: "accounting", Accounting: totals.accounting()}})
		}
		emit(a.toolEvents())
		descendants.discover(a, "", "", 0)
		descendants.prune(a)
		emit(progress.prune(a))
		if settled || reset {
			emit(progress.clear())
			a.settle()
			own = map[string]bool{}
		}
		if reset && c.conn != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			current, err := c.snapshot(ctx)
			if err == nil {
				err = c.prepareHistory(ctx, &current)
			}
			cancel()
			if err == nil {
				emit([]zotrpc.Event{{Type: "history_window", HistoryBefore: current.HistoryBefore, HistoryFloor: current.HistoryFloor, HistoryMore: current.More}})
			} else {
				emit([]zotrpc.Event{{Type: "warning", Message: "Could not refresh archived history cursor after reset"}})
			}
		}
		// Derive once from the final atomic state, never transient key order.
		emit(descendants.activity(a))
		if settled {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := c.ensureParallelTools(ctx); err != nil {
				emit([]zotrpc.Event{{Type: "warning", Message: "could not update tool scheduling after turn; the next bridge prompt will retry"}})
			}
			cancel()
			emit([]zotrpc.Event{{Type: "turn_end", Stop: stop}, {Type: "done"}})
			p = newProjector()
		}
		last = cm.Revision
	}
}
