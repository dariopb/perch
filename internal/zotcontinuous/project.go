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
	ID, Title string
	Revision  uint64
	Config    Config
}
type Entry struct {
	ID, Type, Content string
	SubmissionID      string `json:"submission_id"`
	Message           json.RawMessage
	Time              time.Time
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
	Revision     uint64
	Conversation Conversation
	Entries      []Entry
	Queue        []json.RawMessage
	Chain        *json.RawMessage
	Partial      *Partial
	Run          *Run
	Tasks        []Task
	Approvals    []Approval
	Recovery     *Recovery
	Progress     []ToolProgress
	More         bool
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
		out = append(out, zotrpc.Event{Type: "user_message", Message: e.Content})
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

// History projects the latest bounded history page, without resubmitting it.
func (c *Client) History() []zotrpc.Event {
	p := newProjector()
	var out []zotrpc.Event
	active := false
	entries := c.initial.Entries
	for i, e := range entries {
		if e.Type == "reset" {
			entries = c.initial.Entries[i+1:]
		}
	}
	for _, e := range entries {
		if e.Type == "user" && active {
			out = append(out, zotrpc.Event{Type: "done"})
			active = false
		}
		if e.Type == "reset" {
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
	out = append(out, newProgressState().snapshot(c.initial, a)...)
	out = append(out, a.events()...)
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
	// History() rendered this prefix before live events are applied.
	if snap.Partial != nil && snap.Chain != nil {
		_ = p.partial(*snap.Partial)
	}
	last := snap.Revision
	own := map[string]bool{}
	emit := func(events []zotrpc.Event) {
		for _, ev := range events {
			select {
			case c.events <- ev:
			case <-c.done:
				return
			}
		}
	}
	for raw := range c.frames {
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
						Provider: conversation.Config.Provider, Model: conversation.Config.Model, Reasoning: conversation.Config.Reasoning,
					}}})
				}
			case op.Key == "chain/"+c.conversation && op.Delete:
				settled = true
			case strings.HasPrefix(op.Key, "entry/"+c.conversation+"/") && !op.Delete:
				var e Entry
				if json.Unmarshal(op.Value, &e) == nil {
					entries = append(entries, e)
				}
			case op.Key == "partial/"+c.conversation && !op.Delete:
				var part Partial
				if json.Unmarshal(op.Value, &part) == nil {
					partials = append(partials, part)
				}
			case strings.HasPrefix(op.Key, "usage/"+c.conversation+"/") && !op.Delete:
				var usage struct {
					Usage struct {
						Input     int64 `json:"input_tokens"`
						Output    int64 `json:"output_tokens"`
						CacheRead int64 `json:"cache_read_tokens"`
					}
					Source string
				}
				if json.Unmarshal(op.Value, &usage) == nil && usage.Source != "tool" {
					emit([]zotrpc.Event{{Type: "usage", Input: usage.Usage.Input, Output: usage.Usage.Output, CacheRead: usage.Usage.CacheRead}})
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
		emit(progress.prune(a))
		if settled || reset {
			emit(progress.clear())
			a.settle()
			own = map[string]bool{}
		}
		// Derive once from the final atomic state, never transient key order.
		emit(a.events())
		if settled {
			emit([]zotrpc.Event{{Type: "turn_end", Stop: stop}, {Type: "done"}})
			p = newProjector()
		}
		last = cm.Revision
	}
}
