package state_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/dariopb/perch/pkg/state"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const rootURI = ahptypes.RootResourceURI
const sessionURI = "ahp-session:/s"
const chatURI = "ahp-chat:/c"
const chatJSON = `{"resource":"ahp-chat:/c","title":"Chat","status":0,"modifiedAt":"2026-01-01T00:00:00.000Z","turns":[],"queuedMessages":[]}`

func snapshot(t *testing.T, uri string, seq int64, body string) ahptypes.Snapshot {
	t.Helper()
	var payload ahptypes.SnapshotState
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatal(err)
	}
	return ahptypes.Snapshot{Resource: uri, State: payload, FromSeq: seq}
}
func action(t *testing.T, uri string, seq int64, body string) ahptypes.ActionEnvelope {
	t.Helper()
	var a ahptypes.StateAction
	if err := json.Unmarshal([]byte(body), &a); err != nil {
		t.Fatal(err)
	}
	return ahptypes.ActionEnvelope{Channel: uri, ServerSeq: seq, Action: a}
}
func install(t *testing.T, s *state.Store, uri string, seq int64, body string) {
	t.Helper()
	if _, _, err := s.Replace(uri, snapshot(t, uri, seq, body)); err != nil {
		t.Fatal(err)
	}
}
func apply(t *testing.T, s *state.Store, uri string, seq int64, body string) (json.RawMessage, uint64) {
	t.Helper()
	data, revision, err := s.Apply(action(t, uri, seq, body))
	if err != nil {
		t.Fatal(err)
	}
	return data, revision
}
func assertJSON(t *testing.T, got json.RawMessage, want any) {
	t.Helper()
	expected, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var a, b any
	if err := json.Unmarshal(got, &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(expected, &b); err != nil {
		t.Fatal(err)
	}
	aa, _ := json.Marshal(a)
	bb, _ := json.Marshal(b)
	if !bytes.Equal(aa, bb) {
		t.Fatalf("state mismatch\ngot  %s\nwant %s", aa, bb)
	}
}

func TestRootAndSessionReducers(t *testing.T) {
	s := state.New()
	install(t, s, rootURI, 0, `{"agents":[],"config":{"schema":{},"values":{"old":1}}}`)
	install(t, s, sessionURI, 0, `{"title":"Old","lifecycle":"creating","status":0,"chats":[],"config":{"schema":{},"values":{"old":1}}}`)
	root, _ := s.Root()
	session, _ := s.Session(sessionURI)
	cases := []struct{ uri, body string }{
		{rootURI, `{"type":"root/agentsChanged","agents":[{"provider":"p","displayName":"Provider","models":[]}]}`},
		{sessionURI, `{"type":"session/ready"}`},
		{rootURI, `{"type":"root/activeSessionsChanged","activeSessions":3}`},
		{sessionURI, `{"type":"session/titleChanged","title":"New"}`},
		{rootURI, `{"type":"root/configChanged","config":{"new":{"nested":true}}}`},
		{sessionURI, `{"type":"session/configChanged","config":{"new":2},"replace":true}`},
		{sessionURI, `{"type":"session/chatAdded","summary":{"resource":"ahp-chat:/a","title":"A","status":0,"modifiedAt":"2026-01-01"}}`},
		{sessionURI, `{"type":"session/chatAdded","summary":{"resource":"ahp-chat:/b","title":"B","status":0,"modifiedAt":"2026-01-01"}}`},
		{sessionURI, `{"type":"session/chatsReordered","chats":["ahp-chat:/b","ahp-chat:/a"]}`},
		{sessionURI, `{"type":"session/chatUpdated","chat":"ahp-chat:/a","changes":{"title":"Updated","resource":"ahp-chat:/wrong"}}`},
		{sessionURI, `{"type":"session/defaultChatChanged","defaultChat":"ahp-chat:/a"}`},
		{sessionURI, `{"type":"session/chatRemoved","chat":"ahp-chat:/a"}`},
		{sessionURI, `{"type":"session/isArchivedChanged","isArchived":true}`},
	}
	for i, tc := range cases {
		env := action(t, tc.uri, int64(i*17+1), tc.body)
		var expected any
		if tc.uri == rootURI {
			ahp.ApplyActionToRoot(root, env.Action)
			expected = root
		} else {
			ahp.ApplyActionToSession(session, env.Action)
			expected = session
		}
		got, _, err := s.Apply(env)
		if err != nil {
			t.Fatal(err)
		}
		assertJSON(t, got, expected)
	}
	actual, _ := s.Session(sessionURI)
	if actual.Title != "New" || actual.Lifecycle != ahptypes.SessionLifecycleReady || len(actual.Chats) != 1 || actual.Chats[0].Resource != "ahp-chat:/b" || actual.DefaultChat != nil || !actual.Status.Has(ahptypes.SessionStatusIsArchived) {
		t.Fatalf("unexpected session: %+v", actual)
	}
	if _, ok := actual.Config.Values["old"]; ok {
		t.Fatal("replace config kept old values")
	}
}

func TestChatReducersConverge(t *testing.T) {
	s := state.New()
	install(t, s, chatURI, 0, chatJSON)
	expected, _ := s.Chat(chatURI)
	actions := []string{
		`{"type":"chat/pendingMessageSet","kind":"queued","id":"q","message":{"kind":"user","content":[]}}`,
		`{"type":"chat/pendingMessageSet","kind":"steering","id":"steer","message":{"kind":"user","content":[]}}`,
		`{"type":"chat/queuedMessagesReordered","order":["steer","q","unknown","q"]}`,
		`{"type":"chat/turnStarted","turnId":"turn","startedAt":"2026-01-01T00:00:00.000Z","queuedMessageId":"q","message":{"kind":"user","content":[]}}`,
		`{"type":"chat/responsePart","turnId":"turn","part":{"kind":"markdown","id":"text","content":"Hello"}}`,
		`{"type":"chat/delta","turnId":"turn","partId":"text","content":" world"}`,
		`{"type":"chat/toolCallStart","turnId":"turn","toolCallId":"tool","toolName":"read","displayName":"Read"}`,
		`{"type":"chat/toolCallReady","turnId":"turn","toolCallId":"tool","invocationMessage":"Read file"}`,
		`{"type":"chat/toolCallConfirmed","turnId":"turn","toolCallId":"tool","approved":true}`,
		`{"type":"chat/toolCallComplete","turnId":"turn","toolCallId":"tool","result":{"success":true,"pastTenseMessage":"Read file","content":[]}}`,
		`{"type":"chat/inputRequested","request":{"id":"input","message":"Choose","questions":[]}}`,
		`{"type":"chat/inputCompleted","requestId":"input","response":"accept","answers":{}}`,
		`{"type":"chat/pendingMessageRemoved","kind":"steering","id":"steer"}`,
		`{"type":"chat/turnComplete","turnId":"turn","duration":1200}`,
	}
	for i, body := range actions {
		env := action(t, chatURI, int64(i+1), body)
		if ahp.ApplyActionToChat(expected, env.Action) != ahp.ReduceOutcomeApplied {
			t.Fatalf("fixture action %d not applied: %s", i, body)
		}
		got, revision, err := s.Apply(env)
		if err != nil {
			t.Fatal(err)
		}
		if revision != uint64(i+2) {
			t.Fatalf("revision %d at %d", revision, i)
		}
		assertJSON(t, got, expected)
	}
	got, err := s.Chat(chatURI)
	if err != nil {
		t.Fatal(err)
	}
	if got.ActiveTurn != nil || len(got.Turns) != 1 || len(got.QueuedMessages) != 0 {
		t.Fatalf("unexpected final chat: %+v", got)
	}
	if text := got.Turns[0].ResponseParts[0].Value.(*ahptypes.MarkdownResponsePart).Content; text != "Hello world" {
		t.Fatal(text)
	}
	if got.ModifiedAt != "2026-01-01T00:00:01.200Z" {
		t.Fatal(got.ModifiedAt)
	}
	tool := got.Turns[0].ResponseParts[1].Value.(*ahptypes.ToolCallResponsePart)
	if _, ok := tool.ToolCall.Value.(*ahptypes.ToolCallCompletedState); !ok {
		t.Fatalf("tool not completed: %T", tool.ToolCall.Value)
	}
}

func TestBatchReducersPreserveCheckpointsIsolationAndRollback(t *testing.T) {
	s, sequential := state.New(), state.New()
	for _, store := range []*state.Store{s, sequential} {
		install(t, store, chatURI, 10, chatJSON)
	}
	envelopes := []ahptypes.ActionEnvelope{
		action(t, chatURI, 10, `{"type":"chat/activityChanged","activity":"stale"}`),
		action(t, chatURI, 11, `{"type":"chat/turnStarted","turnId":"t","startedAt":"2026-01-01T00:00:00Z","message":{"text":"hello","origin":{"kind":"user"}}}`),
		action(t, chatURI, 12, `{"type":"chat/responsePart","turnId":"t","part":{"kind":"markdown","id":"p","content":"before"}}`),
		action(t, chatURI, 13, `{"type":"chat/delta","turnId":"t","partId":"p","content":" after"}`),
		action(t, chatURI, 14, `{"type":"chat/activityChanged","activity":"rejected"}`),
		action(t, chatURI, 15, `{"type":"future/action","opaque":"ignored"}`),
		action(t, chatURI, 16, `{"type":"chat/turnComplete","turnId":"t","duration":1500}`),
	}
	rejection := "not allowed"
	envelopes[4].RejectionReason = &rejection
	var want json.RawMessage
	var wantRev uint64
	for _, env := range envelopes {
		var err error
		want, wantRev, err = sequential.Apply(env)
		if err != nil {
			t.Fatal(err)
		}
	}
	got, revision, err := s.ApplyBatch(envelopes)
	if err != nil || revision != wantRev || !bytes.Equal(got, want) {
		t.Fatalf("batch diverged from sequential reducers: revision %d/%d, err %v", revision, wantRev, err)
	}
	envelopes[2].Action.Value.(*ahptypes.ChatResponsePartAction).Part.Value.(*ahptypes.MarkdownResponsePart).Content = "mutated input"
	got[0] = '!'
	after, _, _ := s.Snapshot(chatURI)
	if !bytes.Equal(after, want) {
		t.Fatal("batch inputs or returned bytes alias committed state")
	}
	// A later invalid action must roll back earlier state and checkpoint changes.
	bad := []ahptypes.ActionEnvelope{
		action(t, chatURI, 17, `{"type":"chat/activityChanged","activity":"must roll back"}`),
		action(t, sessionURI, 18, `{"type":"session/ready"}`),
	}
	if _, _, err := s.ApplyBatch(bad); err == nil {
		t.Fatal("mixed-resource batch accepted")
	}
	after, rev, _ := s.Snapshot(chatURI)
	if !bytes.Equal(after, want) || rev != revision {
		t.Fatal("failed batch changed state")
	}
	_, rev = apply(t, s, chatURI, 17, `{"type":"chat/activityChanged","activity":"retry"}`)
	if rev != revision+1 {
		t.Fatal("failed batch consumed checkpoint")
	}
}

func BenchmarkLargeHistoryActionBatch(b *testing.B) {
	var chat ahptypes.ChatState
	if err := json.Unmarshal([]byte(chatJSON), &chat); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 21; i++ {
		turn := ahptypes.Turn{Id: fmt.Sprint(i), State: ahptypes.TurnStateComplete}
		for j := 0; j < 23; j++ {
			turn.ResponseParts = append(turn.ResponseParts, ahptypes.ResponsePart{Value: &ahptypes.MarkdownResponsePart{
				Kind: ahptypes.ResponsePartKindMarkdown, Id: fmt.Sprint(j), Content: strings.Repeat("x", 5500),
			}})
		}
		chat.Turns = append(chat.Turns, turn)
	}
	var change ahptypes.StateAction
	if err := json.Unmarshal([]byte(`{"type":"chat/activityChanged","activity":"working"}`), &change); err != nil {
		b.Fatal(err)
	}
	for _, batch := range []bool{false, true} {
		b.Run(fmt.Sprintf("batch=%t", batch), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				s := state.New()
				if _, _, err := s.Replace(chatURI, ahptypes.Snapshot{Resource: chatURI, State: ahptypes.SnapshotState{Chat: &chat}}); err != nil {
					b.Fatal(err)
				}
				envs := make([]ahptypes.ActionEnvelope, 32)
				for j := range envs {
					envs[j] = ahptypes.ActionEnvelope{Channel: chatURI, ServerSeq: int64(j + 1), Action: change}
				}
				b.StartTimer()
				if batch {
					if _, _, err := s.ApplyBatch(envs); err != nil {
						b.Fatal(err)
					}
				} else {
					for _, env := range envs {
						if _, _, err := s.Apply(env); err != nil {
							b.Fatal(err)
						}
					}
				}
			}
		})
	}
}

func TestCheckpointsAndHostIsolation(t *testing.T) {
	s, other := state.New(), state.New()
	install(t, s, chatURI, 100, chatJSON)
	install(t, other, chatURI, 0, chatJSON)
	install(t, s, sessionURI, 2, `{"title":"S","lifecycle":"ready","chats":[]}`)
	for _, seq := range []int64{0, 99, 100} {
		_, revision := apply(t, s, chatURI, seq, `{"type":"chat/activityChanged","activity":"stale"}`)
		if revision != 1 {
			t.Fatalf("stale action changed revision: %d", revision)
		}
	}
	_, revision := apply(t, s, chatURI, 140, `{"type":"chat/activityChanged","activity":"current"}`)
	if revision != 2 {
		t.Fatal(revision)
	}
	apply(t, s, chatURI, 140, `{"type":"chat/activityChanged","activity":"duplicate"}`)
	apply(t, s, chatURI, 130, `{"type":"chat/activityChanged","activity":"out of order"}`)
	apply(t, s, sessionURI, 3, `{"type":"session/titleChanged","title":"Independent"}`)
	got, _ := s.Chat(chatURI)
	if got.Activity == nil || *got.Activity != "current" {
		t.Fatalf("%+v", got.Activity)
	}
	untouched, _ := other.Chat(chatURI)
	if untouched.Activity != nil {
		t.Fatal("state leaked between hosts")
	}
	session, _ := s.Session(sessionURI)
	if session.Title != "Independent" {
		t.Fatal("checkpoint leaked between resources")
	}
	// An authoritative replacement establishes a new checkpoint and revision.
	_, revision, err := s.Replace(chatURI, snapshot(t, chatURI, 200, chatJSON))
	if err != nil || revision != 3 {
		t.Fatalf("%d %v", revision, err)
	}
	_, revision = apply(t, s, chatURI, 200, `{"type":"chat/activityChanged","activity":"stale"}`)
	if revision != 3 {
		t.Fatal(revision)
	}
	_, revision = apply(t, s, chatURI, 205, `{"type":"chat/activityChanged","activity":"new"}`)
	if revision != 4 {
		t.Fatal(revision)
	}
}

func TestDeepCopies(t *testing.T) {
	s := state.New()
	original := snapshot(t, rootURI, 0, `{"agents":[],"_meta":{"nested":{"value":1}},"config":{"schema":{},"values":{"x":{"a":[1,2]}}}}`)
	returned, _, err := s.Replace(rootURI, original)
	if err != nil {
		t.Fatal(err)
	}
	original.State.Root.Meta["nested"][0] = '!'
	original.State.Root.Config.Values["x"][0] = '!'
	returned[0] = '!'
	got, _ := s.Root()
	got.Meta["nested"][0] = '!'
	got.Config.Values["x"][0] = '!'
	raw, _, _ := s.Snapshot(rootURI)
	raw[0] = '!'
	again, _ := s.Root()
	if string(again.Meta["nested"]) != `{"value":1}` || string(again.Config.Values["x"]) != `{"a":[1,2]}` {
		t.Fatal("snapshot or read shared nested bytes")
	}
	env := action(t, rootURI, 1, `{"type":"root/configChanged","config":{"x":{"nested":[3]}}}`)
	result, _, err := s.Apply(env)
	if err != nil {
		t.Fatal(err)
	}
	env.Action.Value.(*ahptypes.RootConfigChangedAction).Config["x"][0] = '!'
	result[0] = '!'
	again, _ = s.Root()
	if string(again.Config.Values["x"]) != `{"nested":[3]}` {
		t.Fatal("action shared map/raw bytes")
	}

	install(t, s, chatURI, 0, chatJSON)
	apply(t, s, chatURI, 1, `{"type":"chat/turnStarted","turnId":"t","startedAt":"2026-01-01T00:00:00Z","message":{"kind":"user","content":[]}}`)
	partEnv := action(t, chatURI, 2, `{"type":"chat/responsePart","turnId":"t","part":{"kind":"markdown","id":"p","content":"original","_meta":{"nested":{"x":1}}}}`)
	if _, _, err := s.Apply(partEnv); err != nil {
		t.Fatal(err)
	}
	partEnv.Action.Value.(*ahptypes.ChatResponsePartAction).Part.Value.(*ahptypes.MarkdownResponsePart).Content = "mutated input"
	chat, _ := s.Chat(chatURI)
	chat.ActiveTurn.ResponseParts[0].Value.(*ahptypes.MarkdownResponsePart).Content = "mutated read"
	chat.ActiveTurn.ResponseParts = nil
	againChat, _ := s.Chat(chatURI)
	if text := againChat.ActiveTurn.ResponseParts[0].Value.(*ahptypes.MarkdownResponsePart).Content; text != "original" {
		t.Fatal("union pointer shared: ", text)
	}

	install(t, s, sessionURI, 0, `{"title":"S","lifecycle":"ready","chats":[{"resource":"ahp-chat:/c","title":"C","workingDirectories":["file:///tmp"]}],"_meta":{"x":[1]}}`)
	session, _ := s.Session(sessionURI)
	session.Chats[0].WorkingDirectories[0] = "mutated"
	session.Meta["x"][0] = '!'
	next, _ := s.Session(sessionURI)
	if next.Chats[0].WorkingDirectories[0] != "file:///tmp" || string(next.Meta["x"]) != `[1]` {
		t.Fatal("session nested state shared")
	}
}

func TestCatalog(t *testing.T) {
	var s state.Store
	initial, err := s.Catalog()
	if err != nil || initial == nil || len(initial) != 0 {
		t.Fatalf("%v %v", initial, err)
	}
	activity := "working"
	input := []state.SessionSummary{{Resource: sessionURI, Title: "S", Activity: &activity, WorkingDirectories: []string{"file:///tmp"}}}
	result, revision, err := s.SetCatalog(input)
	if err != nil || revision != 1 {
		t.Fatalf("%d %v", revision, err)
	}
	input[0].WorkingDirectories[0] = "mutated"
	activity = "mutated"
	result[0] = '!'
	got, _ := s.Catalog()
	if *got[0].Activity != "working" || got[0].WorkingDirectories[0] != "file:///tmp" {
		t.Fatal("catalog input shared")
	}
	got[0].WorkingDirectories[0] = "mutated read"
	*got[0].Activity = "mutated read"
	next, _ := s.Catalog()
	if next[0].WorkingDirectories[0] != "file:///tmp" || *next[0].Activity != "working" {
		t.Fatal("catalog read shared")
	}
	result, revision, err = s.SetCatalog(nil)
	if err != nil || revision != 2 || string(result) != "[]" {
		t.Fatalf("%s %d %v", result, revision, err)
	}
	invalid := []state.SessionSummary{{Meta: map[string]json.RawMessage{"bad": json.RawMessage(`!`)}}}
	if _, _, err := s.SetCatalog(invalid); err == nil {
		t.Fatal("invalid catalog accepted")
	}
	result, revision, err = s.SetCatalog(nil)
	if err != nil || revision != 3 {
		t.Fatalf("failed catalog advanced revision: %d %v", revision, err)
	}
}

func TestErrorsAndTransactionalFailure(t *testing.T) {
	s := state.New()
	if _, err := s.Root(); !errors.Is(err, state.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := s.Session(sessionURI); !errors.Is(err, state.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := s.Chat(chatURI); !errors.Is(err, state.ErrNotFound) {
		t.Fatal(err)
	}
	if _, _, err := s.Snapshot(chatURI); !errors.Is(err, state.ErrNotFound) {
		t.Fatal(err)
	}
	if _, _, err := s.Apply(action(t, chatURI, 1, `{"type":"chat/activityChanged","activity":"a"}`)); !errors.Is(err, state.ErrNotFound) {
		t.Fatal(err)
	}
	install(t, s, chatURI, 0, chatJSON)
	if _, err := s.Session(chatURI); !errors.Is(err, state.ErrWrongKind) {
		t.Fatal(err)
	}
	bad := snapshot(t, chatURI, 0, chatJSON)
	bad.Resource = "different"
	if _, _, err := s.Replace(chatURI, bad); !errors.Is(err, state.ErrInvalidSnapshot) {
		t.Fatal(err)
	}
	bad.Resource = chatURI
	bad.State.Root = &ahptypes.RootState{}
	if _, _, err := s.Replace(chatURI, bad); !errors.Is(err, state.ErrInvalidSnapshot) {
		t.Fatal(err)
	}
	apply(t, s, chatURI, 1, `{"type":"chat/turnStarted","turnId":"t","startedAt":"bad timestamp","message":{"kind":"user","content":[]}}`)
	before, beforeRevision, _ := s.Snapshot(chatURI)
	if _, _, err := s.Apply(action(t, chatURI, 2, `{"type":"chat/turnComplete","turnId":"t","duration":1}`)); err == nil {
		t.Fatal("SDK panic was not reported")
	}
	after, afterRevision, _ := s.Snapshot(chatURI)
	if beforeRevision != afterRevision || !bytes.Equal(before, after) {
		t.Fatal("failed reducer committed partial mutation")
	}
	_, revision := apply(t, s, chatURI, 2, `{"type":"chat/activityChanged","activity":"retry"}`)
	if revision != 3 {
		t.Fatalf("failure consumed checkpoint/revision: %d", revision)
	}
	invalid := action(t, chatURI, 3, `{"type":"chat/responsePart","turnId":"t","part":{"kind":"markdown","id":"p","content":"x"}}`)
	invalid.Action.Value.(*ahptypes.ChatResponsePartAction).Meta = map[string]json.RawMessage{"invalid": json.RawMessage(`!`)}
	if _, _, err := s.Apply(invalid); err == nil {
		t.Fatal("malformed action accepted")
	}
	_, revision = apply(t, s, chatURI, 3, `{"type":"chat/activityChanged","activity":"retry again"}`)
	if revision != 4 {
		t.Fatal(revision)
	}
}

func TestNoOpUnknownAndRejected(t *testing.T) {
	s := state.New()
	install(t, s, chatURI, 0, chatJSON)
	for i, body := range []string{
		`{"type":"chat/delta","turnId":"missing","partId":"missing","content":"x"}`,
		`{"type":"session/titleChanged","title":"wrong scope"}`,
		`{"type":"future/action","extra":{"nested":true}}`,
	} {
		_, revision := apply(t, s, chatURI, int64(i+1), body)
		if revision != 1 {
			t.Fatal("no-op advanced revision")
		}
		_, revision = apply(t, s, chatURI, int64(i+1), `{"type":"chat/activityChanged","activity":"should be stale"}`)
		if revision != 1 {
			t.Fatal("no-op did not consume checkpoint")
		}
	}
	rejected := action(t, chatURI, 4, `{"type":"chat/activityChanged","activity":"rejected"}`)
	reason := "denied"
	rejected.RejectionReason = &reason
	if _, revision, err := s.Apply(rejected); err != nil || revision != 1 {
		t.Fatalf("%d %v", revision, err)
	}
	rejected.RejectionReason = nil
	if _, revision, err := s.Apply(rejected); err != nil || revision != 1 {
		t.Fatalf("%d %v", revision, err)
	}
	for _, body := range []string{`{}`, `{"futureState":{"nested":[1,2]}}`} {
		uri := "ahp-future:/f"
		install(t, s, uri, 0, body)
		got, _, _ := s.Snapshot(uri)
		assertJSON(t, got, json.RawMessage(body))
		_, revision := apply(t, s, uri, 1, `{"type":"future/action"}`)
		if revision < 1 {
			t.Fatal(revision)
		}
	}
}

func TestSerializedConcurrentApplication(t *testing.T) {
	s := state.New()
	install(t, s, chatURI, 0, chatJSON)
	apply(t, s, chatURI, 1, `{"type":"chat/turnStarted","turnId":"t","startedAt":"2026-01-01T00:00:00Z","message":{"kind":"user","content":[]}}`)
	apply(t, s, chatURI, 2, `{"type":"chat/responsePart","turnId":"t","part":{"kind":"markdown","id":"p","content":""}}`)
	env := action(t, chatURI, 3, `{"type":"chat/delta","turnId":"t","partId":"p","content":"x"}`)
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			data, revision, err := s.Apply(env)
			if err != nil || revision != 4 {
				t.Errorf("apply: %d %v", revision, err)
				return
			}
			data[0] = '!'
			for j := 0; j < 10; j++ {
				got, err := s.Chat(chatURI)
				if err != nil {
					t.Error(err)
					return
				}
				got.ActiveTurn.ResponseParts[0].Value.(*ahptypes.MarkdownResponsePart).Content = "mutated"
				raw, snapshotRevision, err := s.Snapshot(chatURI)
				if snapshotRevision != 4 {
					t.Errorf("non-atomic snapshot revision: %d", snapshotRevision)
				}
				if err != nil {
					t.Error(err)
					return
				}
				raw[0] = '!'
				if _, _, err := s.SetCatalog([]state.SessionSummary{{Title: fmt.Sprint(j)}}); err != nil {
					t.Error(err)
				}
				catalog, err := s.Catalog()
				if err != nil {
					t.Error(err)
					return
				}
				catalog[0].Title = "mutated"
			}
		}()
	}
	wg.Wait()
	chat, _ := s.Chat(chatURI)
	if chat.ActiveTurn.ResponseParts[0].Value.(*ahptypes.MarkdownResponsePart).Content != "x" {
		t.Fatal("duplicate applied or read mutation escaped")
	}
	// Replace and Apply of the same checkpoint commute: either action is applied
	// then replaced, or it is filtered. A later snapshot always wins.
	for seq := int64(10); seq < 30; seq++ {
		snap := snapshot(t, chatURI, seq, chatJSON)
		env := action(t, chatURI, seq, `{"type":"chat/activityChanged","activity":"obsolete"}`)
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, _, err := s.Replace(chatURI, snap); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, _, err := s.Apply(env); err != nil {
				t.Error(err)
			}
		}()
		wg.Wait()
		got, _ := s.Chat(chatURI)
		if got.Activity != nil {
			t.Fatal("replace/apply checkpoint race")
		}
	}
}
