package bridge

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func testMapper() *turnMapper { return newTurnMapper("turn", time.Now(), "/repo", "model") }
func progressText(t *testing.T, actions []ahptypes.StateAction) string {
	t.Helper()
	for _, a := range actions {
		if v, ok := a.Value.(*ahptypes.ChatToolCallContentChangedAction); ok {
			return v.Content[0].Value.(*ahptypes.ToolResultTextContent).Text
		}
	}
	t.Fatal("no progress action")
	return ""
}
func callTool(m *turnMapper, id, name, args string) []ahptypes.StateAction {
	return m.handle(zotrpc.Event{Type: "tool_call", ID: id, Name: name, Args: json.RawMessage(args)})
}
func activityActions(actions []ahptypes.StateAction) []*ahptypes.ChatActivityChangedAction {
	var out []*ahptypes.ChatActivityChangedAction
	for _, a := range actions {
		if v, ok := a.Value.(*ahptypes.ChatActivityChangedAction); ok {
			out = append(out, v)
		}
	}
	return out
}

func TestMapperEarlyProgress(t *testing.T) {
	for _, start := range []bool{false, true} {
		t.Run(fmt.Sprint(start), func(t *testing.T) {
			m := testMapper()
			if start {
				m.handle(zotrpc.Event{Type: "tool_use_start", ID: "a", Name: "bash"})
			}
			for _, chunk := range []string{"hello", " ", "world\n"} {
				if got := m.handle(zotrpc.Event{Type: "tool_progress", ID: "a", Text: chunk}); len(got) != 0 {
					t.Fatalf("early actions: %v", got)
				}
			}
			got := callTool(m, "a", "bash", `{"command":"pwd"}`)
			if text := progressText(t, got); text != "hello world\n" {
				t.Fatalf("%q", text)
			}
			if got := callTool(m, "a", "bash", `{}`); len(got) != 0 {
				t.Fatal("duplicate ready")
			}
		})
	}
}

func TestMapperSnapshotSources(t *testing.T) {
	m := testMapper()
	snapshot := func(source, text string) []ahptypes.StateAction {
		return m.handle(zotrpc.Event{Type: "tool_progress", ID: "parent", ProgressSource: source, ProgressSnapshot: true, Text: text})
	}
	snapshot("z", "[child] old")
	snapshot("a", "[child] sibling")
	m.handle(zotrpc.Event{Type: "tool_progress", ID: "parent", Text: "direct"})
	if got := progressText(t, callTool(m, "parent", "subagent", `{"task":"Review"}`)); got != "[child] sibling\ndirect\n[child] old" {
		t.Fatalf("%q", got)
	}
	if got := progressText(t, snapshot("z", "[child] new")); got != "[child] sibling\ndirect\n[child] new" {
		t.Fatalf("%q", got)
	}
	if got := snapshot("z", "[child] new"); len(got) != 0 {
		t.Fatal("duplicate snapshot")
	}
	if got := progressText(t, snapshot("a", "")); got != "direct\n[child] new" {
		t.Fatalf("%q", got)
	}
	snapshot("z", "")
	if got := progressText(t, snapshot("parent", "")); got != "" {
		t.Fatalf("clear: %q", got)
	}
	if got := snapshot("parent", ""); len(got) != 0 {
		t.Fatal("duplicate clear")
	}
}

func TestMapperEarlyClearDoesNotRetainTools(t *testing.T) {
	m := testMapper()
	for i := 0; i < maxTurnTools+1; i++ {
		id := fmt.Sprint(i)
		m.handle(zotrpc.Event{Type: "tool_progress", ID: id, ProgressSnapshot: true})
		m.handle(zotrpc.Event{Type: "tool_progress", ID: id, ProgressSnapshot: true, Text: "early"})
		m.handle(zotrpc.Event{Type: "tool_progress", ID: id, ProgressSnapshot: true})
	}
	if len(m.tools) != 0 {
		t.Fatal("empty pre-call sources consumed tool capacity")
	}
	for _, a := range callTool(m, "real", "read", `{"path":"a"}`) {
		if _, ok := a.Value.(*ahptypes.ChatToolCallContentChangedAction); ok {
			t.Fatal("cleared early progress was flushed")
		}
	}
}

func TestMapperExactDeltaBoundaries(t *testing.T) {
	m := testMapper()
	callTool(m, "a", "bash", `{}`)
	want := ""
	for _, chunk := range []string{"a", "b\n", "\n", "c", "", " d"} {
		want += chunk
		got := m.handle(zotrpc.Event{Type: "tool_progress", ID: "a", Text: chunk})
		if chunk == "" {
			if len(got) != 0 {
				t.Fatal("empty delta emitted")
			}
			continue
		}
		if text := progressText(t, got); text != want {
			t.Fatalf("got %q want %q", text, want)
		}
	}
}

func TestMapperBoundedProgress(t *testing.T) {
	m := testMapper()
	huge := strings.Repeat("界", maxProgressBytes)
	for i := 0; i < maxTurnTools+20; i++ {
		for j := 0; j < maxProgressSources+2; j++ {
			m.handle(zotrpc.Event{Type: "tool_progress", ID: fmt.Sprint(i), ProgressSource: fmt.Sprint(j), ProgressSnapshot: true, Text: huge})
		}
	}
	if len(m.tools) != maxTurnTools {
		t.Fatalf("tools: %d", len(m.tools))
	}
	for _, tool := range m.tools {
		if len(tool.progress) > maxProgressSources {
			t.Fatal("sources exceeded cap")
		}
		for _, text := range tool.progress {
			if len(text) > maxProgressBytes || !utf8.ValidString(text) {
				t.Fatal("source not bounded UTF-8")
			}
		}
	}
	text := progressText(t, callTool(m, "0", "bash", `{}`))
	if len(text) > maxProgressBytes || !utf8.ValidString(text) {
		t.Fatal("render not bounded UTF-8")
	}
	for i := 0; i < 100; i++ {
		m.handle(zotrpc.Event{Type: "tool_progress", ID: "0", ProgressSource: "0", Text: huge})
	}
	if len(m.tools["0"].progress["0"]) > maxProgressBytes {
		t.Fatal("deltas unbounded")
	}
	m.finish()
	if len(m.tools) != 0 {
		t.Fatal("turn retained buffers")
	}
}

func TestMapperNoOrphanOrLateTools(t *testing.T) {
	m := testMapper()
	m.handle(zotrpc.Event{Type: "tool_progress", ID: "orphan", Text: "early"})
	if got := m.handle(zotrpc.Event{Type: "tool_result", ID: "orphan"}); len(got) != 0 {
		t.Fatal("orphan result invented a tool")
	}
	m.handle(zotrpc.Event{Type: "tool_use_start", ID: "partial", Name: "read"})
	callTool(m, "real", "read", `{"path":"a"}`)
	m.handle(zotrpc.Event{Type: "tool_result", ID: "real"})
	for _, ev := range []zotrpc.Event{
		{Type: "tool_progress", ID: "real", Text: "late"},
		{Type: "tool_progress", ID: "real", ProgressSnapshot: true, Text: "late"},
		{Type: "tool_call", ID: "real", Name: "read"},
		{Type: "tool_result", ID: "real"},
	} {
		if got := m.handle(ev); len(got) != 0 {
			t.Fatalf("late event %s emitted actions", ev.Type)
		}
	}
	for _, a := range m.finish() {
		switch v := a.Value.(type) {
		case *ahptypes.ChatToolCallReadyAction:
			t.Fatal("finish invented ready", v.ToolCallId)
		case *ahptypes.ChatToolCallCompleteAction:
			if v.ToolCallId == "orphan" {
				t.Fatal("finish invented orphan")
			}
		}
	}
	if got := m.handle(zotrpc.Event{Type: "tool_progress", ID: "real", Text: "late"}); len(got) != 0 {
		t.Fatal("finished turn emitted")
	}
}

func TestMapperHostActivity(t *testing.T) {
	for _, status := range []string{"Awaiting approval", "Waiting to retry", "Waiting for tools", "Waiting for subagent", "Recovery needs attention", "Stopping"} {
		t.Run(status, func(t *testing.T) {
			m := testMapper()
			if got := activityActions(m.handle(zotrpc.Event{Type: "activity", Text: status})); len(got) != 1 || *got[0].Activity != status {
				t.Fatal("missing activity")
			}
			if got := m.handle(zotrpc.Event{Type: "activity", Text: status}); len(got) != 0 {
				t.Fatal("duplicate activity")
			}
			for _, ev := range []zotrpc.Event{
				{Type: "turn_start"}, {Type: "text_delta", Delta: "answer"}, {Type: "reasoning_delta", Delta: "reason"},
				{Type: "tool_call", ID: "a", Name: "bash", Args: json.RawMessage(`{"command":"pwd"}`)}, {Type: "tool_result", ID: "a"},
			} {
				if got := activityActions(m.handle(ev)); len(got) != 0 {
					t.Fatalf("%s replaced host status", ev.Type)
				}
			}
			got := activityActions(m.handle(zotrpc.Event{Type: "activity"}))
			if len(got) != 1 || got[0].Activity != nil {
				t.Fatal("missing clear")
			}
			if got := m.handle(zotrpc.Event{Type: "activity"}); len(got) != 0 {
				t.Fatal("duplicate clear")
			}
			if got := activityActions(m.handle(zotrpc.Event{Type: "text_delta", Delta: "more"})); len(got) != 1 || *got[0].Activity != activityResponding {
				t.Fatal("text did not respond after clear")
			}
		})
	}
	m := testMapper()
	m.handle(zotrpc.Event{Type: "activity", Text: "Thinking"})
	if got := activityActions(m.handle(zotrpc.Event{Type: "text_delta", Delta: "answer"})); len(got) != 1 || *got[0].Activity != activityResponding {
		t.Fatal("non-blocking host status prevented responding")
	}
	if got := activityActions(m.handle(zotrpc.Event{Type: "text_delta", Delta: "more"})); len(got) != 0 {
		t.Fatal("duplicate responding")
	}
}

func TestMapperReasoningActivityNoDuplicate(t *testing.T) {
	m := testMapper()
	m.handle(zotrpc.Event{Type: "turn_start"})
	for _, chunk := range []string{"reason", " more", ""} {
		if got := activityActions(m.handle(zotrpc.Event{Type: "reasoning_delta", Delta: chunk})); len(got) != 0 {
			t.Fatal("reasoning spuriously toggled activity")
		}
	}
	m.handle(zotrpc.Event{Type: "text_delta", Delta: "answer"})
	got := activityActions(m.handle(zotrpc.Event{Type: "reasoning_delta", Delta: "reason"}))
	if len(got) != 1 || *got[0].Activity != activityThinking {
		t.Fatal("reasoning did not switch back to thinking")
	}
}

func TestMapperConcurrentToolFallback(t *testing.T) {
	m := testMapper()
	callTool(m, "a", "read", `{"path":"a"}`)
	callTool(m, "b", "bash", `{"command":"pwd"}`)
	got := activityActions(m.handle(zotrpc.Event{Type: "tool_result", ID: "b"}))
	if len(got) != 1 || *got[0].Activity != "Reading a" {
		t.Fatal("active tool lost activity", got)
	}
	got = activityActions(m.handle(zotrpc.Event{Type: "tool_result", ID: "a"}))
	if len(got) != 1 || *got[0].Activity != activityThinking {
		t.Fatal("last tool did not return to thinking")
	}
}

func TestMapperToolDescriptions(t *testing.T) {
	for _, tc := range []struct{ tool, args, running, finished string }{
		{"bash", `{"command":"go test ./...\nsecret"}`, "Running `go test ./...`", "Ran `go test ./...`"},
		{"read", `{"path":"/repo/a.go","offset":0,"limit":25}`, "Reading a.go (offset 0, limit 25)", "Read a.go (offset 0, limit 25)"},
		{"read", `{"path":"/repo/a.go"}`, "Reading a.go", "Read a.go"},
		{"edit", `{"path":"/repo/a.go","edits":[{"oldText":"secret","newText":"secret"}]}`, "Editing a.go", "Edited a.go"},
		{"write", `{"path":"/repo/a.go","content":"secret"}`, "Writing a.go", "Wrote a.go"},
		{"glob", `{"pattern":"**/*.go","path":"/repo/src"}`, "Finding **/*.go in src", "Found **/*.go in src"},
		{"subagent", `{"task":"Review mapper\nsecret"}`, "Delegating: Review mapper", "Delegated: Review mapper"},
		{"web_search", `{"query":"Go schemas"}`, "Searching web: Go schemas", "Searched web: Go schemas"},
		{"fetch_webpage", `{"url":"https://example.com"}`, "Fetching https://example.com", "Fetched https://example.com"},
		{"skill", `{"name":"writing"}`, "Loading skill writing", "Loaded skill writing"},
		{"handoff", `{"note":"secret"}`, "Handing off context", "Handed off context"},
		{"custom", `not json`, "Running custom", "Ran custom"},
	} {
		t.Run(tc.tool+tc.args, func(t *testing.T) {
			running, finished := describeTool(tc.tool, json.RawMessage(tc.args), "/repo")
			if running != tc.running || finished != tc.finished {
				t.Fatalf("got %q / %q", running, finished)
			}
		})
	}
	args, _ := json.Marshal(map[string]string{"path": strings.Repeat("a", 10000), "content": "secret"})
	running, _ := describeTool("write", args, "/repo")
	if len(running) > 150 || strings.Contains(running, "secret") {
		t.Fatal("unsafe/huge description")
	}
	m := testMapper()
	m.handle(zotrpc.Event{Type: "tool_progress", ID: "a", Name: "read", Text: "early"})
	callTool(m, "a", "", `{"path":"a.go"}`)
	if m.tools["a"].running != "Reading a.go" {
		t.Fatal("optional name was lost")
	}
}
