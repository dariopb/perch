package zotcontinuous

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

func deltaText(events []zotrpc.Event, kind string) string {
	var out strings.Builder
	for _, ev := range events {
		if ev.Type == kind {
			out.WriteString(ev.Delta)
		}
	}
	return out.String()
}
func TestPartialAndFinalDoNotDuplicate(t *testing.T) {
	p := newProjector()
	var events []zotrpc.Event
	events = append(events, p.partial(Partial{RunID: "r", Turn: 1, Attempt: 1, Text: "hel", Reasoning: "think", ReasoningBytes: 5})...)
	events = append(events, p.partial(Partial{RunID: "r", Turn: 1, Attempt: 1, Text: "hello", Reasoning: "thinking", ReasoningBytes: 8})...)
	// A persisted checkpoint may arrive after a newer RAM preview.
	events = append(events, p.partial(Partial{RunID: "r", Turn: 1, Attempt: 1, Text: "hel", Reasoning: "think", ReasoningBytes: 5})...)
	events = append(events, p.entry(Entry{Type: "assistant", Message: json.RawMessage(`{"content":[{"text":"hello world"}]}`)})...)
	if got := deltaText(events, "text_delta"); got != "hello world" {
		t.Fatalf("answer duplicated or rewound: %q", got)
	}
	if got := deltaText(events, "reasoning_delta"); got != "thinking" {
		t.Fatalf("reasoning duplicated or rewound: %q", got)
	}
}
func TestStoredToolBlocks(t *testing.T) {
	p := newProjector()
	calls := p.entry(Entry{Type: "assistant", Message: json.RawMessage(`{"content":[{"id":"t1","name":"read","arguments":{"path":"a.txt"}}]}`)})
	if len(calls) != 1 || calls[0].Type != "tool_call" || string(calls[0].Args) != `{"path":"a.txt"}` {
		t.Fatalf("tool call: %+v", calls)
	}
	results := p.entry(Entry{Type: "tool_result", Message: json.RawMessage(`{"content":[{"call_id":"t1","is_error":true,"content":[{"text":"not found"}]}]}`)})
	if len(results) != 1 || results[0].ID != "t1" || !results[0].IsError || results[0].Content[0].Type != "text" {
		t.Fatalf("tool result: %+v", results)
	}
}
func TestConfigurationPreservesUnknownFields(t *testing.T) {
	var cfg Config
	if err := json.Unmarshal([]byte(`{"provider":"openai","model":"m","reasoning":"high","instructions":"keep","tools":["read"],"future":true}`), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.All["model"] = "other"
	if cfg.Provider != "openai" || cfg.Reasoning != "high" || cfg.All["instructions"] != "keep" || cfg.All["future"] != true {
		t.Fatalf("configuration lost: %+v", cfg)
	}
}
func TestHistoryAfterReset(t *testing.T) {
	c := &Client{initial: Snapshot{Entries: []Entry{{Type: "user", Content: "old"}, {Type: "reset"}, {Type: "user", Content: "new"}, {Type: "assistant", Message: json.RawMessage(`{"content":[{"text":"answer"}]}`)}}}}
	events := c.History()
	if len(events) != 3 || events[0].Message != "new" || events[len(events)-1].Type != "done" {
		t.Fatalf("history projection: %+v", events)
	}
}
