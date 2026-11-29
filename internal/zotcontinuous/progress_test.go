package zotcontinuous

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestProgressSnapshotsOwnershipNestedAndRollingTail(t *testing.T) {
	a := newActivityState(activeSnapshot(Task{ID: "t", ConversationID: "c", Kind: "zot.tool", State: "running", Input: rawValue(toolMetadata{CallID: "child", Name: "bash"})}), "c")
	p := newProgressState()
	for _, rec := range []ToolProgress{{TaskID: "unknown", CallID: "x", Text: "secret"}, {TaskID: "foreign", CallID: "x", ParentCallID: "parent", Text: "secret"}, {CallID: "child", Text: "missing task"}} {
		if got := p.put(rec, a); len(got) != 0 {
			t.Fatalf("unowned progress: %+v", got)
		}
	}
	rec := ToolProgress{TaskID: "t", CallID: "child", ParentCallID: "parent", Text: "one"}
	got := p.put(rec, a)
	if len(got) != 1 || got[0].ID != "parent" || got[0].ProgressSource != "child" || !got[0].ProgressSnapshot || got[0].Text != "[child] one" || got[0].Name != "" {
		t.Fatalf("nested progress: %+v", got)
	}
	if len(p.put(rec, a)) != 0 {
		t.Fatal("duplicate child")
	}
	rec.Text = "one two"
	if got := p.put(rec, a); len(got) != 1 || got[0].Text != "[child] one two" {
		t.Fatalf("not a complete snapshot: %+v", got)
	}
	rec.Text = strings.Repeat("界", maxProgressBytes) + "tail"
	got = p.put(rec, a)
	if !utf8.ValidString(got[0].Text) || !strings.HasSuffix(got[0].Text, "tail") || len(got[0].Text) > maxProgressBytes+len("[child] ") {
		t.Fatal("unbounded or invalid tail")
	}
	rec.Text = strings.Repeat("界", maxProgressBytes) + "next"
	if len(p.put(rec, a)) != 1 {
		t.Fatal("rolling suffix update dropped")
	}
	rec.Text = ""
	if got := p.put(rec, a); len(got) != 1 || got[0].Text != "" || !got[0].ProgressSnapshot {
		t.Fatalf("clear: %+v", got)
	}
	if len(p.put(rec, a)) != 0 {
		t.Fatal("duplicate empty snapshot")
	}
	if len(p.clear()) != 0 || len(p.latest) != 0 {
		t.Fatal("empty source not discarded")
	}
}
func TestProgressIndependentChildSources(t *testing.T) {
	a := newActivityState(activeSnapshot(Task{ID: "t1", ConversationID: "c"}, Task{ID: "t2", ConversationID: "c"}), "c")
	p := newProgressState()
	for _, id := range []string{"1", "2"} {
		rec := ToolProgress{TaskID: "t" + id, CallID: "child" + id, ParentCallID: "parent", Text: "same"}
		if len(p.put(rec, a)) != 1 || len(p.put(rec, a)) != 0 {
			t.Fatal("children deduped together")
		}
	}
	if got := p.remove("t1"); len(got) != 1 || got[0].ProgressSource != "child1" || got[0].Text != "" {
		t.Fatalf("clear wrong source: %+v", got)
	}
	if len(p.latest) != 1 {
		t.Fatal("sibling lost")
	}
}
func TestProgressEventJSONFields(t *testing.T) {
	a := newActivityState(activeSnapshot(Task{ID: "t", ConversationID: "c"}), "c")
	ev := newProgressState().put(ToolProgress{TaskID: "t", CallID: "call", Text: ""}, a)[0]
	b, err := json.Marshal(ev)
	if err != nil || !strings.Contains(string(b), `"progress_snapshot":true`) || !strings.Contains(string(b), `"progress_source":"call"`) {
		t.Fatalf("wire fields: %s, %v", b, err)
	}
}
