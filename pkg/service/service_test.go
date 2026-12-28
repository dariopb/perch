package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/credentials"
	"github.com/dariopb/perch/pkg/events"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/registry"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const testSessionURI = "ahp-session:/shared"
const testChatURI = "ahp-chat:/shared"

type backendCall struct {
	host, method, uri, token string
	params                   any
	action                   ahptypes.StateAction
}

// All mutable fake state is guarded. Hooks run outside the lock so they can
// synchronously emit an acknowledgement before Dispatch has returned.
type fakeBackend struct {
	mu           sync.Mutex
	callbacks    map[string]func(Update)
	calls        []backendCall
	roots        map[string]*ahptypes.RootState
	catalogs     map[string][]ahptypes.SessionSummary
	sessions     map[string]map[string]*ahptypes.SessionState
	chats        map[string]map[string]*ahptypes.ChatState
	errs         map[string]error
	seq          int64
	requestHook  func(context.Context, string, string, any, any) error
	dispatchHook func(context.Context, string, string, ahptypes.StateAction, DispatchResult) error
	sessionHook  func(context.Context, string, string) error
}

var _ Backend = (*fakeBackend)(nil)

func newFakeBackend() *fakeBackend {
	return &fakeBackend{callbacks: map[string]func(Update){}, roots: map[string]*ahptypes.RootState{}, catalogs: map[string][]ahptypes.SessionSummary{}, sessions: map[string]map[string]*ahptypes.SessionState{}, chats: map[string]map[string]*ahptypes.ChatState{}, errs: map[string]error{}}
}

func testClone[T any](v T) T {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	var out T
	if err := json.Unmarshal(data, &out); err != nil {
		panic(err)
	}
	return out
}

func (b *fakeBackend) seed(id, title string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.roots[id] = &ahptypes.RootState{Agents: []ahptypes.AgentInfo{{Provider: "fake", DisplayName: "Fake"}}}
	b.catalogs[id] = []ahptypes.SessionSummary{{Resource: testSessionURI, Title: title, Status: ahptypes.SessionStatusIdle, WorkingDirectories: []ahptypes.URI{"file:///upstream/project"}}}
	chatURI := ahptypes.URI(testChatURI)
	b.sessions[id] = map[string]*ahptypes.SessionState{testSessionURI: {Title: title, Lifecycle: ahptypes.SessionLifecycleReady, Status: ahptypes.SessionStatusIdle, Chats: []ahptypes.ChatSummary{{Resource: chatURI, Title: title + " chat"}}, DefaultChat: &chatURI}}
	b.chats[id] = map[string]*ahptypes.ChatState{testChatURI: {Resource: chatURI, Title: title + " chat", Status: ahptypes.SessionStatusIdle, Turns: []ahptypes.Turn{}}}
}

func (b *fakeBackend) Connect(ctx context.Context, h model.Host, token string, cb func(Update)) error {
	b.mu.Lock()
	b.calls = append(b.calls, backendCall{host: h.ID, method: "Connect", uri: h.Endpoint, token: token})
	b.callbacks[h.ID] = cb
	err := b.errs["Connect"]
	b.mu.Unlock()
	if err != nil {
		return err
	}
	cb(Update{Kind: "connection", HostID: h.ID, Status: "connected", Generation: 1, Protocol: "1.1.0"})
	return nil
}
func (b *fakeBackend) Disconnect(_ context.Context, id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, backendCall{host: id, method: "Disconnect"})
	return b.errs["Disconnect"]
}
func (b *fakeBackend) Shutdown(context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, backendCall{method: "Shutdown"})
	return b.errs["Shutdown"]
}
func (b *fakeBackend) Root(_ context.Context, id string) (*ahptypes.RootState, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, backendCall{host: id, method: "Root"})
	return testClone(b.roots[id]), b.errs["Root"]
}
func (b *fakeBackend) Sessions(_ context.Context, id string) ([]ahptypes.SessionSummary, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, backendCall{host: id, method: "Sessions"})
	return testClone(b.catalogs[id]), b.errs["Sessions"]
}
func (b *fakeBackend) Session(ctx context.Context, id, uri string) (*ahptypes.SessionState, error) {
	b.mu.Lock()
	b.calls = append(b.calls, backendCall{host: id, method: "Session", uri: uri})
	hook := b.sessionHook
	v, err := testClone(b.sessions[id][uri]), b.errs["Session"]
	b.mu.Unlock()
	if hook != nil {
		if e := hook(ctx, id, uri); e != nil {
			return nil, e
		}
	}
	return v, err
}
func (b *fakeBackend) Chat(_ context.Context, id, uri string) (*ahptypes.ChatState, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, backendCall{host: id, method: "Chat", uri: uri})
	return testClone(b.chats[id][uri]), b.errs["Chat"]
}
func (b *fakeBackend) Request(ctx context.Context, id, method string, params, out any) error {
	b.mu.Lock()
	b.calls = append(b.calls, backendCall{host: id, method: method, params: params})
	hook, err := b.requestHook, b.errs[method]
	b.mu.Unlock()
	if err != nil {
		return err
	}
	if hook != nil {
		return hook(ctx, id, method, params, out)
	}
	if method == "resolveSessionConfig" {
		return json.Unmarshal([]byte(`{"schema":{"type":"object","properties":{}},"values":{}}`), out)
	}
	return nil
}
func (b *fakeBackend) Dispatch(ctx context.Context, id, uri string, action ahptypes.StateAction) (DispatchResult, error) {
	b.mu.Lock()
	b.seq++
	r := DispatchResult{Generation: 1, ClientID: "fake-client", ClientSeq: b.seq}
	b.calls = append(b.calls, backendCall{host: id, method: "Dispatch", uri: uri, action: testClone(action)})
	hook, err := b.dispatchHook, b.errs["Dispatch"]
	b.mu.Unlock()
	if err != nil {
		return r, err
	}
	if hook != nil {
		return r, hook(ctx, id, uri, action, r)
	}
	b.ack(id, uri, action, r, nil)
	return r, nil
}
func (b *fakeBackend) emit(id string, u Update) {
	b.mu.Lock()
	cb := b.callbacks[id]
	b.mu.Unlock()
	if cb == nil {
		panic("emit before Connect: " + id)
	}
	cb(u)
}
func (b *fakeBackend) ack(id, uri string, action ahptypes.StateAction, r DispatchResult, rejection *string) {
	b.emit(id, Update{Kind: "action", HostID: id, Generation: r.Generation, Envelope: &ahptypes.ActionEnvelope{Channel: ahptypes.URI(uri), Action: action, Origin: &ahptypes.ActionOrigin{ClientId: r.ClientID, ClientSeq: r.ClientSeq}, RejectionReason: rejection}})
}
func (b *fakeBackend) matching(method string) []backendCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []backendCall
	for _, c := range b.calls {
		if c.method == method {
			out = append(out, c)
		}
	}
	return out
}

func testService(t *testing.T, b *fakeBackend, ids ...string) *Service {
	t.Helper()
	s, err := New(Options{Backend: b, RequestTimeout: time.Second, OperationTimeout: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Shutdown(context.Background()); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	for _, id := range ids {
		b.seed(id, id)
		disabled := false
		if _, err := s.Register(context.Background(), model.HostInput{ID: id, Endpoint: "wss://" + id + ".example/ahp", Enabled: &disabled}); err != nil {
			t.Fatal(err)
		}
		if err := s.Connect(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	return s
}
func testCommand(kind, body string) model.Command {
	return model.Command{Principal: "alice", HostID: "one", Kind: kind, Session: model.Handle(testSessionURI), Chat: model.Handle(testChatURI), Body: json.RawMessage(body)}
}
func testPatch(body string) model.Command {
	c := testCommand("session.patch", body)
	c.Chat = ""
	return c
}
func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil || model.ErrorCode(err) != code {
		t.Fatalf("error = %v (code %q), want %q", err, model.ErrorCode(err), code)
	}
}
func awaitOperation(t *testing.T, s *Service, op model.Operation, state, code string) model.Operation {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		v, err := s.Operation(op.Principal, op.ID)
		if err != nil {
			t.Fatal(err)
		}
		if v.State == state {
			if v.ErrorCode != code {
				t.Fatalf("operation = %+v, want code %q", v, code)
			}
			return v
		}
		if time.Now().After(deadline) {
			t.Fatalf("operation = %+v, want %s/%s", v, state, code)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestNewContract(t *testing.T) {
	s, err := New(Options{})
	requireCode(t, err, "invalid_request")
	if s != nil {
		t.Fatal("New without backend returned a service")
	}
	b := newFakeBackend()
	s = testService(t, b)
	if got := s.Hosts(); got == nil || len(got) != 0 {
		t.Fatalf("default hosts = %#v", got)
	}
	if s.opts.RequestTimeout != time.Second || s.opts.OperationTimeout != 200*time.Millisecond {
		t.Fatal("explicit timeouts not retained")
	}
	defaults, err := New(Options{Backend: b})
	if err != nil {
		t.Fatal(err)
	}
	defer defaults.Shutdown(context.Background())
	if defaults.opts.RequestTimeout != 30*time.Second || defaults.opts.OperationTimeout != 30*time.Second || defaults.opts.MaxHosts != 64 {
		t.Fatalf("defaults = %+v", defaults.opts)
	}
	if defaults.opts.Registry == nil || defaults.opts.Secrets == nil {
		t.Fatal("missing default stores")
	}

	t.Run("stored values reset and credentials read separately", func(t *testing.T) {
		r := registry.NewMemory()
		secrets := credentials.NewMemory()
		ctx := context.Background()
		for _, id := range []string{"z", "a"} {
			if err := r.Put(ctx, model.Host{ID: id, Endpoint: "wss://example/ahp", Status: "connected", Generation: 99, Protocol: "secret", ErrorCode: "secret", HasCredential: true}); err != nil {
				t.Fatal(err)
			}
		}
		if err := secrets.Set(ctx, "a", "private-token"); err != nil {
			t.Fatal(err)
		}
		s, err := New(Options{Backend: newFakeBackend(), Registry: r, Secrets: secrets})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Shutdown(ctx)
		h := s.Hosts()
		if len(h) != 2 || h[0].ID != "a" || h[1].ID != "z" {
			t.Fatalf("hosts = %+v", h)
		}
		for _, v := range h {
			if v.Status != "disconnected" || v.Generation != 0 || v.Protocol != "" || v.ErrorCode != "" {
				t.Fatalf("stored runtime fields retained: %+v", v)
			}
		}
		if !h[0].HasCredential || h[1].HasCredential {
			t.Fatalf("credential flags = %+v", h)
		}
	})
	for name, host := range map[string]model.Host{
		"invalid ID":      {ID: "../bad", Endpoint: "wss://example/"},
		"embedded secret": {ID: "one", Endpoint: "wss://example/?token=secret"},
		"insecure remote": {ID: "one", Endpoint: "ws://example/"},
	} {
		t.Run(name, func(t *testing.T) {
			r := registry.NewMemory()
			if err := r.Put(context.Background(), host); err != nil {
				t.Fatal(err)
			}
			s, err := New(Options{Backend: newFakeBackend(), Registry: r})
			requireCode(t, err, "invalid_request")
			if s != nil {
				t.Fatal("invalid registry accepted")
			}
		})
	}
}

func TestHostIsolationSameURIsAndDetachedValues(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one", "two")
	ctx := context.Background()
	for _, id := range []string{"one", "two"} {
		catalog, err := s.Sessions(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if catalog.HostID != id || catalog.Stale || len(catalog.Sessions) != 1 || catalog.Sessions[0].Title != id || catalog.Sessions[0].URI != testSessionURI {
			t.Fatalf("catalog = %+v", catalog)
		}
		session, err := s.Session(ctx, id, model.Handle(testSessionURI))
		if err != nil {
			t.Fatal(err)
		}
		if session.HostID != id || session.Title != id || session.DefaultChat != model.Handle(testChatURI) || session.Stale {
			t.Fatalf("session = %+v", session)
		}
		chat, err := s.Chat(ctx, id, session.Handle, model.Handle(testChatURI))
		if err != nil {
			t.Fatal(err)
		}
		if chat.HostID != id || chat.Session != session.Handle || chat.Title != id+" chat" || chat.Stale {
			t.Fatalf("chat = %+v", chat)
		}
		catalog.Sessions[0].Title = "caller mutation"
		session.Chats[0].Title = "caller mutation"
	}
	if err := s.Disconnect(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	one, err := s.Session(ctx, "one", model.Handle(testSessionURI))
	if err != nil {
		t.Fatal(err)
	}
	two, err := s.Session(ctx, "two", model.Handle(testSessionURI))
	if err != nil {
		t.Fatal(err)
	}
	if !one.Stale || two.Stale || one.Chats[0].Title != "one chat" || two.Title != "two" {
		t.Fatalf("isolation failed: one=%+v two=%+v", one, two)
	}
	catalog, err := s.Sessions(ctx, "one")
	if err != nil {
		t.Fatal(err)
	}
	if !catalog.Stale || catalog.Sessions[0].Title != "one" {
		t.Fatalf("mutated cache: %+v", catalog)
	}
	_, err = s.Chat(ctx, "two", model.Handle("ahp-session:/missing"), model.Handle(testChatURI))
	requireCode(t, err, "not_found")
	_, err = s.Chat(ctx, "two", model.Handle(testSessionURI), model.Handle("ahp-chat:/unassociated"))
	requireCode(t, err, "not_found")
	if err := s.RemoveHost(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	if len(s.Hosts()) != 1 || s.Hosts()[0].ID != "two" {
		t.Fatal("removing one host removed another")
	}
}

func TestResolveAndCompletionsTypedAPIValues(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one")
	b.requestHook = func(_ context.Context, id, method string, params, out any) error {
		if id != "one" {
			return fmt.Errorf("wrong host %q", id)
		}
		switch method {
		case "resolveSessionConfig":
			p, ok := params.(*ahptypes.ResolveSessionConfigParams)
			if !ok || p.Channel != ahptypes.RootResourceURI || p.Provider == nil || *p.Provider != "fake" || p.WorkingDirectory == nil || *p.WorkingDirectory != "file:///remote/project" || string(p.Config["model"]) != `"small"` {
				return fmt.Errorf("wrong resolve params: %#v", params)
			}
			return json.Unmarshal([]byte(`{"schema":{"type":"object","properties":{"model":{"type":"string"}}},"values":{"model":"resolved"}}`), out)
		case "completions":
			p, ok := params.(*ahptypes.CompletionsParams)
			if !ok || p.Channel != testChatURI || p.Kind != ahptypes.CompletionItemKindUserMessage || p.Text != "A😀B" || p.Offset != 3 {
				return fmt.Errorf("wrong completion params: %#v", params)
			}
			return json.Unmarshal([]byte(`{"items":[{"insertText":"replacement","rangeStart":0,"rangeEnd":3}]}`), out)
		default:
			return fmt.Errorf("unexpected method %s", method)
		}
	}
	provider, dir := "fake", "/remote/project"
	resolved, err := s.Resolve(context.Background(), "one", model.ResolveConfig{Provider: &provider, WorkingDirectory: &dir, Config: map[string]json.RawMessage{"model": json.RawMessage(`"small"`)}})
	if err != nil {
		t.Fatal(err)
	}
	if string(resolved.Values["model"]) != `"resolved"` {
		t.Fatalf("resolved = %+v", resolved)
	}
	out, err := s.Completions(context.Background(), "one", model.Handle(testSessionURI), model.Handle(testChatURI), model.Completion{Text: "A😀B", Offset: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 1 || out.Items[0].InsertText != "replacement" || out.Items[0].RangeEnd == nil || *out.Items[0].RangeEnd != 3 {
		t.Fatalf("completions = %+v", out)
	}
	before := len(b.matching("completions"))
	for _, offset := range []int64{-1, 5} {
		_, err := s.Completions(context.Background(), "one", model.Handle(testSessionURI), model.Handle(testChatURI), model.Completion{Text: "A😀B", Offset: offset})
		requireCode(t, err, "invalid_request")
	}
	if len(b.matching("completions")) != before {
		t.Fatal("invalid completion sent upstream")
	}
	unknown := "unknown"
	_, err = s.Resolve(context.Background(), "one", model.ResolveConfig{Provider: &unknown})
	requireCode(t, err, "invalid_request")
}

func TestStrictCommandBodiesBeforeUpstreamIO(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one")
	cases := []struct{ name, kind, body, code string }{
		{"missing", "chat.message", "", "invalid_request"},
		{"null", "chat.message", "null", "invalid_request"},
		{"array", "chat.message", "[]", "invalid_request"},
		{"scalar", "chat.message", `"hello"`, "invalid_request"},
		{"malformed", "chat.message", `{"text":`, "invalid_request"},
		{"trailing", "chat.message", `{"text":"x","mode":"send"} {}`, "invalid_request"},
		{"unknown", "chat.message", `{"text":"x","mode":"send","draft":"private"}`, "invalid_request"},
		{"case sensitive", "chat.message", `{"Text":"x","mode":"send"}`, "invalid_request"},
		{"duplicate", "chat.message", `{"text":"a","text":"b","mode":"send"}`, "invalid_request"},
		{"escaped duplicate", "chat.message", `{"text":"a","\u0074ext":"b","mode":"send"}`, "invalid_request"},
		{"wrong type", "chat.message", `{"text":7,"mode":"send"}`, "invalid_request"},
		{"nested null", "session.patch", `{"config":{"model":null}}`, "invalid_request"},
		{"nested duplicate", "session.patch", `{"config":{"x":{"a":1,"a":2}}}`, "invalid_request"},
		{"nested array null", "input.submit", `{"answers":{"x":[null]}}`, "invalid_request"},
		{"empty command unknown member", "turn.cancel", `{"extra":true}`, "invalid_request"},
		{"queue order nonexistent IDs", "queue.order", `{"order":["a","b"]}`, "conflict"},
		{"queue order bad body first", "queue.order", `{"order":null}`, "invalid_request"},
		{"queue order unknown field", "queue.order", `{"order":[],"force":true}`, "invalid_request"},
		{"arbitrary RPC", "arbitrary/execute", `{}`, "unsupported"},
		{"draft not a command", "chat.draft", `{"text":"private"}`, "unsupported"},
		{"over limit", "chat.message", `{"text":"` + strings.Repeat("x", 1<<20) + `","mode":"send"}`, "invalid_request"},
		{"too deep", "session.patch", `{"config":{"x":` + strings.Repeat("[", 130) + `1` + strings.Repeat("]", 130) + `}}`, "invalid_request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := len(b.matching("Session")) + len(b.matching("Chat")) + len(b.matching("Root"))
			_, err := s.Execute(context.Background(), testCommand(tc.kind, tc.body))
			requireCode(t, err, tc.code)
			after := len(b.matching("Session")) + len(b.matching("Chat")) + len(b.matching("Root"))
			if after != before && tc.code != "conflict" {
				t.Fatal("invalid body caused upstream reads")
			}
			if len(b.matching("Dispatch")) != 0 || len(b.matching("createSession")) != 0 {
				t.Fatal("invalid command caused a mutation")
			}
		})
	}
}

func TestMessageModesAndActionValues(t *testing.T) {
	cases := []struct {
		mode   string
		active bool
		code   string
		action string
	}{
		{"send", false, "", "start"}, {"send", true, "conflict", ""},
		{"steer", false, "conflict", ""}, {"steer", true, "", "steer"},
		{"queue", false, "", "queue"}, {"queue", true, "", "queue"},
		{"", false, "invalid_request", ""}, {"auto", false, "invalid_request", ""},
		{"SEND", false, "invalid_request", ""},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s/active=%v", tc.mode, tc.active), func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			if tc.active {
				b.mu.Lock()
				b.chats["one"][testChatURI].ActiveTurn = &ahptypes.ActiveTurn{Id: "running"}
				b.chats["one"][testChatURI].Status = ahptypes.SessionStatusInProgress
				b.mu.Unlock()
			}
			raw, _ := json.Marshal(model.Message{Text: " exact message ", Mode: tc.mode})
			c := testCommand("chat.message", string(raw))
			op, err := s.Execute(context.Background(), c)
			if tc.code != "" {
				requireCode(t, err, tc.code)
				if len(b.matching("Dispatch")) != 0 {
					t.Fatal("invalid mode/state dispatched")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if op.Target == "" || op.State != "pending" {
				t.Fatalf("acceptance = %+v", op)
			}
			awaitOperation(t, s, op, "confirmed", "")
			calls := b.matching("Dispatch")
			if len(calls) != 1 || calls[0].host != "one" || calls[0].uri != testChatURI {
				t.Fatalf("dispatches = %+v", calls)
			}
			switch a := calls[0].action.Value.(type) {
			case *ahptypes.ChatTurnStartedAction:
				if tc.action != "start" || a.Type != ahptypes.ActionTypeChatTurnStarted || a.TurnId != op.Target || a.Message.Text != " exact message " || a.Message.Origin.Kind != ahptypes.MessageKindUser {
					t.Fatalf("start = %+v", a)
				}
				if _, err := time.Parse(time.RFC3339Nano, a.StartedAt); err != nil {
					t.Fatal(err)
				}
			case *ahptypes.ChatPendingMessageSetAction:
				want := ahptypes.PendingMessageKindQueued
				if tc.action == "steer" {
					want = ahptypes.PendingMessageKindSteering
				}
				if a.Type != ahptypes.ActionTypeChatPendingMessageSet || a.Kind != want || a.Id != op.Target || a.Message.Text != " exact message " {
					t.Fatalf("pending = %+v", a)
				}
			default:
				t.Fatalf("unexpected action %T", a)
			}
		})
	}
}

func TestCreateUsesResolvedValuesAndWaitsForAuthoritativeReadiness(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one")
	created := make(chan string, 1)
	b.requestHook = func(_ context.Context, id, method string, params, out any) error {
		switch method {
		case "resolveSessionConfig":
			return json.Unmarshal([]byte(`{"schema":{"type":"object","properties":{"model":{"type":"string"}}},"values":{"model":"server-default"}}`), out)
		case "createSession":
			p, ok := params.(*ahptypes.CreateSessionParams)
			if !ok || p.Provider == nil || *p.Provider != "fake" || len(p.WorkingDirectories) != 1 || p.WorkingDirectories[0] != "file:///remote/work" || string(p.Config["model"]) != `"server-default"` {
				return fmt.Errorf("wrong create params: %#v", params)
			}
			b.mu.Lock()
			b.sessions[id][string(p.Channel)] = &ahptypes.SessionState{Lifecycle: ahptypes.SessionLifecycleCreating, Status: ahptypes.SessionStatusIdle}
			b.mu.Unlock()
			created <- string(p.Channel)
			return nil
		default:
			return fmt.Errorf("unexpected method %s", method)
		}
	}
	c := model.Command{Principal: "alice", HostID: "one", Kind: "session.create", Body: json.RawMessage(`{"title":"new title","workingDirectories":["/remote/work"]}`)}
	op, err := s.Execute(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	var uri string
	select {
	case uri = <-created:
	case <-time.After(time.Second):
		t.Fatal("createSession not called")
	}
	if op.Session != model.Handle(uri) || op.Target != uri {
		t.Fatalf("operation = %+v, created URI %s", op, uri)
	}
	v, err := s.Operation("alice", op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if v.State != "pending" || len(b.matching("Dispatch")) != 0 {
		t.Fatal("RPC success treated as ready or title dispatched too early")
	}
	b.mu.Lock()
	b.sessions["one"][uri].Lifecycle = ahptypes.SessionLifecycleReady
	b.mu.Unlock()
	awaitOperation(t, s, op, "confirmed", "")
	calls := b.matching("Dispatch")
	if len(calls) != 1 || calls[0].uri != uri {
		t.Fatalf("title dispatch = %+v", calls)
	}
	a, ok := calls[0].action.Value.(*ahptypes.SessionTitleChangedAction)
	if !ok || a.Title != "new title" {
		t.Fatalf("title action = %#v", calls[0].action.Value)
	}
}

func TestUpstreamDraftIgnoredAndFailuresNeverDemo(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one")
	var raw map[string]any
	data, _ := json.Marshal(b.chats["one"][testChatURI])
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	raw["draft"] = map[string]any{"text": "upstream-private-draft"}
	raw["input"] = "upstream-private-draft"
	data, _ = json.Marshal(raw)
	// Cache the association first; chat updates without an owner are ignored.
	if _, err := s.Session(context.Background(), "one", model.Handle(testSessionURI)); err != nil {
		t.Fatal(err)
	}
	b.emit("one", Update{Kind: "chat", URI: testChatURI, Generation: 1, Revision: 5, State: data})
	sub := s.Subscribe("", nil)
	defer sub.Close()
	if len(sub.Initial) != 1 || bytes.Contains(sub.Initial[0].Data, []byte("upstream-private-draft")) || bytes.Contains(sub.Initial[0].Data, []byte(`"draft"`)) {
		t.Fatalf("draft leaked in reset: %+v", sub.Initial)
	}
	foundChat := false
	for _, e := range resetEvents(t, sub) {
		if e.Kind == "chat.updated" {
			var chat model.Chat
			if err := json.Unmarshal(e.Data, &chat); err != nil {
				t.Fatal(err)
			}
			foundChat = chat.URI == testChatURI && chat.Revision == 5
		}
	}
	if !foundChat {
		t.Fatal("draft assertion did not exercise an accepted chat update")
	}
	b.mu.Lock()
	b.errs["Dispatch"] = errors.New("secret-token wss://secret.example/?token=secret-token")
	b.mu.Unlock()
	op, err := s.Execute(context.Background(), testCommand("chat.message", `{"text":"do not simulate","mode":"send"}`))
	if err != nil {
		t.Fatal(err)
	}
	awaitOperation(t, s, op, "failed", "upstream_error")
	chat, err := s.Chat(context.Background(), "one", model.Handle(testSessionURI), model.Handle(testChatURI))
	if err != nil {
		t.Fatal(err)
	}
	if chat.ActiveTurn != nil || len(chat.Turns) != 0 || len(chat.QueuedMessages) != 0 {
		t.Fatalf("failed dispatch fabricated local execution: %+v", chat)
	}
	b.mu.Lock()
	b.errs["Chat"] = errors.New("secret-token")
	b.mu.Unlock()
	_, err = s.Chat(context.Background(), "one", model.Handle(testSessionURI), model.Handle(testChatURI))
	requireCode(t, err, "upstream_error")
	if strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("unsafe error: %v", err)
	}
	b.mu.Lock()
	b.errs["Sessions"] = errors.New("secret-token")
	b.mu.Unlock()
	_, err = s.Sessions(context.Background(), "one")
	requireCode(t, err, "upstream_error")
	if err := s.Disconnect(context.Background(), "one"); err != nil {
		t.Fatal(err)
	}
	before := len(b.matching("Dispatch"))
	_, err = s.Execute(context.Background(), testCommand("chat.message", `{"text":"offline","mode":"send"}`))
	requireCode(t, err, "host_unavailable")
	if len(b.matching("Dispatch")) != before {
		t.Fatal("offline command dispatched")
	}
}

func TestIdempotencyConcurrentReservationAndPrincipalIsolation(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one")
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	b.sessionHook = func(ctx context.Context, _, _ string) error {
		once.Do(func() { close(entered) })
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	c := testPatch(`{"title":"same","archived":false}`)
	c.IdempotencyKey = "shared-key"
	type result struct {
		op  model.Operation
		err error
	}
	results := make(chan result, 16)
	for i := 0; i < 16; i++ {
		go func(i int) {
			copy := c
			if i%2 == 0 {
				copy.Body = json.RawMessage(" { \"archived\": false, \"title\": \"same\" } ")
			}
			op, err := s.Execute(context.Background(), copy)
			results <- result{op, err}
		}(i)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("preparation did not start")
	}
	conflict := c
	conflict.Body = json.RawMessage(`{"title":"different"}`)
	_, err := s.Execute(context.Background(), conflict)
	requireCode(t, err, "conflict")
	if len(b.matching("Dispatch")) != 0 {
		t.Fatal("write while preparation blocked")
	}
	close(release)
	var first model.Operation
	for i := 0; i < 16; i++ {
		select {
		case r := <-results:
			if r.err != nil {
				t.Fatal(r.err)
			}
			if first.ID == "" {
				first = r.op
			}
			if r.op.ID != first.ID {
				t.Fatalf("duplicate operations: %s / %s", first.ID, r.op.ID)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("concurrent Execute deadlocked")
		}
	}
	awaitOperation(t, s, first, "confirmed", "")
	if len(b.matching("Session")) != 1 || len(b.matching("Dispatch")) != 2 {
		t.Fatalf("duplicate work: reads=%d writes=%d", len(b.matching("Session")), len(b.matching("Dispatch")))
	}
	_, err = s.Operation("bob", first.ID)
	requireCode(t, err, "not_found")
	c.Principal = "bob"
	other, err := s.Execute(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if other.ID == first.ID {
		t.Fatal("idempotency crossed principals")
	}
	awaitOperation(t, s, other, "confirmed", "")
	c.Principal = "alice"
	retry, err := s.Execute(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if retry.ID != first.ID || retry.State != "confirmed" {
		t.Fatalf("retry = %+v", retry)
	}
}

func TestAcknowledgementsEarlyRejectionTimeoutAndCorrelation(t *testing.T) {
	for _, mode := range []string{"early ack", "early rejection", "no ack", "wrong host", "wrong generation", "wrong client", "wrong seq", "missing origin"} {
		t.Run(mode, func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one", "two")
			b.dispatchHook = func(_ context.Context, id, uri string, a ahptypes.StateAction, r DispatchResult) error {
				switch mode {
				case "early ack":
					b.ack(id, uri, a, r, nil)
				case "early rejection":
					reason := "private upstream rejection"
					b.ack(id, uri, a, r, &reason)
				case "wrong host":
					b.ack("two", uri, a, r, nil)
				case "wrong generation":
					r.Generation = 0
					b.ack(id, uri, a, r, nil)
				case "wrong client":
					r.ClientID = "another-client"
					b.ack(id, uri, a, r, nil)
				case "wrong seq":
					r.ClientSeq += 100
					b.ack(id, uri, a, r, nil)
				case "missing origin":
					b.emit(id, Update{Kind: "action", Generation: 1, Envelope: &ahptypes.ActionEnvelope{Channel: ahptypes.URI(uri), Action: a}})
				}
				return nil
			}
			c := testPatch(`{"title":"ack test"}`)
			c.IdempotencyKey = "ack-key"
			op, err := s.Execute(context.Background(), c)
			if err != nil {
				t.Fatal(err)
			}
			state, code := "unknown", "timeout"
			if mode == "early ack" {
				state, code = "confirmed", ""
			}
			if mode == "early rejection" {
				state, code = "failed", "upstream_rejected"
			}
			v := awaitOperation(t, s, op, state, code)
			if v.ClientID != "fake-client" || v.ClientSeq != 1 || v.Generation != 1 {
				t.Fatalf("correlation = %+v", v)
			}
			retry, err := s.Execute(context.Background(), c)
			if err != nil {
				t.Fatal(err)
			}
			if retry.ID != op.ID || len(b.matching("Dispatch")) != 1 {
				t.Fatal("retry after acknowledgement/timeout duplicated dispatch")
			}
		})
	}
}

func TestAcceptedWorkOutlivesRequestAndDisconnectInvalidates(t *testing.T) {
	for _, disconnect := range []bool{false, true} {
		t.Run(fmt.Sprintf("disconnect=%v", disconnect), func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			entered := make(chan context.Context, 1)
			release := make(chan struct{})
			var releaseOnce sync.Once
			defer releaseOnce.Do(func() { close(release) })
			b.dispatchHook = func(ctx context.Context, id, uri string, a ahptypes.StateAction, r DispatchResult) error {
				entered <- ctx
				select {
				case <-release:
					b.ack(id, uri, a, r, nil)
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			op, err := s.Execute(ctx, testPatch(`{"title":"persistent"}`))
			if err != nil {
				t.Fatal(err)
			}
			cancel()
			select {
			case work := <-entered:
				if work.Err() != nil {
					t.Fatalf("request cancellation canceled accepted work: %v", work.Err())
				}
			case <-time.After(time.Second):
				t.Fatal("no dispatch")
			}
			if disconnect {
				if err := s.Disconnect(context.Background(), "one"); err != nil {
					t.Fatal(err)
				}
				awaitOperation(t, s, op, "unknown", "host_unavailable")
			} else {
				releaseOnce.Do(func() { close(release) })
				awaitOperation(t, s, op, "confirmed", "")
			}
		})
	}
}

func TestSecretEndpointParsingAndRedaction(t *testing.T) {
	for _, tc := range []struct{ raw, want, token string }{
		{"wss://example/ahp?x=1&TOKEN=s%2Be%26cret&tkn=s%2Be%26cret", "wss://example/ahp?x=1", "s+e&cret"},
		{"ws://localhost:123/ahp?tkn=secret", "ws://localhost:123/ahp", "secret"},
		{"ws://127.0.0.1/ahp?token=", "ws://127.0.0.1/ahp", ""},
		{"ws://[::1]/ahp?token=secret", "ws://[::1]/ahp", "secret"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			got, token, err := normalizeEndpoint(tc.raw, false)
			if err != nil || got != tc.want || token == nil || *token != tc.token {
				t.Fatalf("normalize = %q, %v, %v", got, token, err)
			}
		})
	}
	for _, raw := range []string{
		"wss://example/?token=a&tkn=b", "wss://example/?token=a&token=b", "wss://user:password@example/", "wss://example/#secret", "wss://example/#", "ws://remote.example/", "https://example/", "wss://example:0/", "wss://example:65536/", "wss://example/?token=%zz", " wss://example/", "wss://example/\n", "wss:opaque", "wss:///missing-host",
	} {
		t.Run(raw, func(t *testing.T) {
			_, _, err := normalizeEndpoint(raw, false)
			requireCode(t, err, "invalid_request")
			if strings.Contains(err.Error(), raw) {
				t.Fatal("endpoint echoed in error")
			}
		})
	}
	if _, _, err := normalizeEndpoint("ws://remote.example/", true); err != nil {
		t.Fatal(err)
	}

	b := newFakeBackend()
	b.seed("one", "one")
	r, secrets := registry.NewMemory(), credentials.NewMemory()
	var logs bytes.Buffer
	s, err := New(Options{Backend: b, Registry: r, Secrets: secrets, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	disabled := false
	h, err := s.Register(context.Background(), model.HostInput{ID: "one", Endpoint: "wss://example/ahp?token=top-secret&keep=yes", Enabled: &disabled})
	if err != nil {
		t.Fatal(err)
	}
	if h.Endpoint != "wss://example/ahp?keep=yes" || !h.HasCredential {
		t.Fatalf("host = %+v", h)
	}
	secret, err := secrets.Get(context.Background(), "one")
	if err != nil || secret != "top-secret" {
		t.Fatalf("stored secret = %q, %v", secret, err)
	}
	if err := s.Connect(context.Background(), "one"); err != nil {
		t.Fatal(err)
	}
	calls := b.matching("Connect")
	if len(calls) != 1 || calls[0].token != "top-secret" || strings.Contains(calls[0].uri, "top-secret") {
		t.Fatalf("connect credentials = %+v", calls)
	}
	b.emit("one", Update{Kind: "connection", Generation: 1, Status: "connected", ErrorCode: "top-secret", Protocol: "top-secret"})
	sub := s.Subscribe("", nil)
	defer sub.Close()
	stored, err := r.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []any{h, s.Hosts(), stored, sub.Initial} {
		data, _ := json.Marshal(v)
		if bytes.Contains(data, []byte("top-secret")) || bytes.Contains(data, []byte("token=")) {
			t.Fatalf("secret leaked: %s", data)
		}
	}
	if strings.Contains(logs.String(), "top-secret") {
		t.Fatalf("secret logged: %s", logs.String())
	}
	conflicting := "different"
	_, err = s.UpdateHost(context.Background(), "one", model.HostInput{Endpoint: "wss://example/?tkn=top-secret", Token: &conflicting})
	requireCode(t, err, "invalid_request")
	h, err = s.UpdateHost(context.Background(), "one", model.HostInput{Endpoint: h.Endpoint, ClearCredential: true, Enabled: &disabled})
	if err != nil {
		t.Fatal(err)
	}
	if h.HasCredential {
		t.Fatal("credential not cleared")
	}
	secret, err = secrets.Get(context.Background(), "one")
	if err != nil || secret != "" {
		t.Fatalf("clear = %q, %v", secret, err)
	}
}

func resetEvents(t *testing.T, sub *events.Subscription) []events.Event {
	t.Helper()
	if len(sub.Initial) != 1 || sub.Initial[0].Kind != "reset" || sub.Initial[0].ID == "" {
		t.Fatalf("initial = %+v", sub.Initial)
	}
	var out []events.Event
	if err := json.Unmarshal(sub.Initial[0].Data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
func checkScope(t *testing.T, list []events.Event, host string, allowedOps map[string]bool) {
	t.Helper()
	for _, e := range list {
		if host != "" && e.HostID != host {
			t.Fatalf("out-of-scope host event: %+v", e)
		}
		if e.Kind == "operation.updated" {
			var op model.Operation
			if err := json.Unmarshal(e.Data, &op); err != nil {
				t.Fatal(err)
			}
			if !allowedOps[op.ID] {
				t.Fatalf("private operation leaked: %+v", op)
			}
			if bytes.Contains(e.Data, []byte(`"principal"`)) || bytes.Contains(e.Data, []byte(`"clientId"`)) {
				t.Fatalf("internal identity serialized: %s", e.Data)
			}
		}
	}
}
func drainEvents(sub *events.Subscription) []events.Event {
	var out []events.Event
	for {
		select {
		case e, ok := <-sub.C:
			if !ok {
				return out
			}
			out = append(out, e)
		default:
			return out
		}
	}
}

func TestSubscribeScopesResetReplayAndLivePrivateOperations(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one", "two")
	for _, id := range []string{"one", "two"} {
		if _, err := s.Chat(context.Background(), id, model.Handle(testSessionURI), model.Handle(testChatURI)); err != nil {
			t.Fatal(err)
		}
	}
	aliceFilter := events.Filter(func(e events.Event) bool { return e.HostID == "one" && (e.Principal == "" || e.Principal == "alice") })
	public := s.Subscribe("", nil)
	defer public.Close()
	alice := s.Subscribe("", aliceFilter)
	defer alice.Close()
	publicCursor, aliceCursor := public.Initial[0].ID, alice.Initial[0].ID
	checkScope(t, resetEvents(t, alice), "one", nil)
	var aliceOp, bobOp model.Operation
	for _, principal := range []string{"alice", "bob"} {
		c := testPatch(`{"title":"private operation"}`)
		c.Principal = principal
		op, err := s.Execute(context.Background(), c)
		if err != nil {
			t.Fatal(err)
		}
		awaitOperation(t, s, op, "confirmed", "")
		if principal == "alice" {
			aliceOp = op
		} else {
			bobOp = op
		}
	}
	// Operation events have now been synchronously committed. Read buffered live
	// delivery without timing-based negative assertions.
	allowed := map[string]bool{aliceOp.ID: true}
	live := drainEvents(alice)
	checkScope(t, live, "one", allowed)
	seen := false
	for _, e := range live {
		if e.Kind == "operation.updated" {
			seen = true
		}
	}
	if !seen {
		t.Fatal("authorized live operation missing")
	}
	checkScope(t, drainEvents(public), "", nil)
	for _, tc := range []struct {
		name, cursor string
		filter       events.Filter
		host         string
		allowed      map[string]bool
	}{
		{"public reset", "invalid-cursor", nil, "", nil},
		{"alice reset", "invalid-cursor", aliceFilter, "one", allowed},
		{"public replay", publicCursor, nil, "", nil},
		{"alice replay", aliceCursor, aliceFilter, "one", allowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := s.Subscribe(tc.cursor, tc.filter)
			defer sub.Close()
			list := sub.Initial
			if strings.Contains(tc.name, "reset") {
				list = resetEvents(t, sub)
			}
			checkScope(t, list, tc.host, tc.allowed)
			if tc.filter != nil {
				found := false
				for _, e := range list {
					if e.Kind == "operation.updated" {
						var op model.Operation
						if err := json.Unmarshal(e.Data, &op); err != nil {
							t.Fatal(err)
						}
						found = found || op.ID == aliceOp.ID
					}
				}
				if !found {
					t.Fatal("authorized operation missing")
				}
			}
		})
	}
	_, err := s.Operation("alice", bobOp.ID)
	requireCode(t, err, "not_found")
	// Reset DTOs are detached from the commit cache.
	snapshot := resetEvents(t, alice)
	if len(snapshot) == 0 {
		t.Fatal("empty authorized snapshot")
	}
	snapshot[0].Data[0] = '!'
	next := s.Subscribe("", aliceFilter)
	defer next.Close()
	resetEvents(t, next)
}

func TestPatchMultipleActionsRequireEveryAcknowledgement(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one")
	type pending struct {
		id, uri string
		action  ahptypes.StateAction
		result  DispatchResult
	}
	writes := make(chan pending, 2)
	b.dispatchHook = func(_ context.Context, id, uri string, a ahptypes.StateAction, r DispatchResult) error {
		writes <- pending{id, uri, a, r}
		return nil
	}
	op, err := s.Execute(context.Background(), testPatch(`{"title":"renamed","archived":false}`))
	if err != nil {
		t.Fatal(err)
	}
	var first, second pending
	select {
	case first = <-writes:
	case <-time.After(time.Second):
		t.Fatal("missing title action")
	}
	select {
	case second = <-writes:
	case <-time.After(time.Second):
		t.Fatal("missing archive action")
	}
	title, ok := first.action.Value.(*ahptypes.SessionTitleChangedAction)
	if !ok || title.Title != "renamed" {
		t.Fatalf("first action = %#v", first.action.Value)
	}
	archive, ok := second.action.Value.(*ahptypes.SessionIsArchivedChangedAction)
	if !ok || archive.IsArchived {
		t.Fatalf("second action = %#v", second.action.Value)
	}
	b.ack(second.id, second.uri, second.action, second.result, nil)
	v, err := s.Operation("alice", op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if v.State != "pending" {
		t.Fatalf("confirmed partial patch: %+v", v)
	}
	b.ack(first.id, first.uri, first.action, first.result, nil)
	awaitOperation(t, s, op, "confirmed", "")
	if got := []string{first.uri, second.uri}; !reflect.DeepEqual(got, []string{testSessionURI, testSessionURI}) {
		t.Fatalf("channels = %v", got)
	}
}

func TestIdempotencyPreparationFailureAndCanceledWaiter(t *testing.T) {
	t.Run("failed validation is retained", func(t *testing.T) {
		b := newFakeBackend()
		s := testService(t, b, "one")
		c := testPatch(`{"unexpected":true}`)
		c.IdempotencyKey = "failed-key"
		first, err := s.Execute(context.Background(), c)
		requireCode(t, err, "invalid_request")
		if first.ID == "" || first.State != "failed" || first.ErrorCode != "invalid_request" {
			t.Fatalf("failed operation = %+v", first)
		}
		retry, err := s.Execute(context.Background(), c)
		requireCode(t, err, "invalid_request")
		if retry.ID != first.ID || len(b.matching("Dispatch")) != 0 {
			t.Fatal("failed retry repeated work")
		}
		c.Body = json.RawMessage(`{"title":"fixed"}`)
		_, err = s.Execute(context.Background(), c)
		requireCode(t, err, "conflict")
	})
	t.Run("canceling duplicate waiter does not cancel owner", func(t *testing.T) {
		b := newFakeBackend()
		s := testService(t, b, "one")
		entered, release := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(release) })
		b.sessionHook = func(ctx context.Context, _, _ string) error {
			close(entered)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		c := testPatch(`{"title":"owner"}`)
		c.IdempotencyKey = "wait-key"
		type result struct {
			op  model.Operation
			err error
		}
		owner := make(chan result, 1)
		go func() { op, err := s.Execute(context.Background(), c); owner <- result{op, err} }()
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("owner not preparing")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		_, err := s.Execute(ctx, c)
		requireCode(t, err, "timeout")
		releaseOnce.Do(func() { close(release) })
		select {
		case r := <-owner:
			if r.err != nil {
				t.Fatal(r.err)
			}
			awaitOperation(t, s, r.op, "confirmed", "")
		case <-time.After(time.Second):
			t.Fatal("owner canceled or deadlocked")
		}
		if len(b.matching("Session")) != 1 || len(b.matching("Dispatch")) != 1 {
			t.Fatal("duplicate waiter performed work")
		}
	})
}

func TestRequestAndDispatchFailuresAreTruthful(t *testing.T) {
	for _, tc := range []struct {
		name        string
		err         error
		state, code string
	}{
		{"upstream", errors.New("private upstream detail"), "failed", "upstream_error"},
		{"timeout", context.DeadlineExceeded, "unknown", "timeout"},
		{"interrupted", context.Canceled, "unknown", "host_unavailable"},
		{"unsupported", model.Err("unsupported", "private upstream detail"), "failed", "unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, method := range []string{"Dispatch", "disposeSession"} {
				t.Run(method, func(t *testing.T) {
					b := newFakeBackend()
					s := testService(t, b, "one")
					b.mu.Lock()
					b.errs[method] = tc.err
					b.mu.Unlock()
					c := testPatch(`{"title":"failed"}`)
					if method == "disposeSession" {
						c.Kind = "session.dispose"
						c.Body = json.RawMessage(`{}`)
					}
					c.IdempotencyKey = "failure-key"
					op, err := s.Execute(context.Background(), c)
					if err != nil {
						t.Fatal(err)
					}
					awaitOperation(t, s, op, tc.state, tc.code)
					retry, err := s.Execute(context.Background(), c)
					if err != nil {
						t.Fatal(err)
					}
					if retry.ID != op.ID || len(b.matching(method)) != 1 {
						t.Fatal("failure retry repeated mutation")
					}
					if method == "disposeSession" {
						calls := b.matching(method)
						p, ok := calls[0].params.(*ahptypes.DisposeSessionParams)
						if !ok || p.Channel != testSessionURI {
							t.Fatalf("dispose params = %#v", calls[0].params)
						}
					}
				})
			}
		})
	}
}

func TestSubscribeIndividuallyAuthorizesCachedResourcesWithoutIO(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one", "two")
	for _, id := range []string{"one", "two"} {
		if _, err := s.Sessions(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Chat(context.Background(), id, model.Handle(testSessionURI), model.Handle(testChatURI)); err != nil {
			t.Fatal(err)
		}
	}
	filter := events.Filter(func(e events.Event) bool {
		return e.HostID == "one" && e.Kind == "chat.updated" && e.Resource == model.Handle(testChatURI) && e.Principal == ""
	})
	b.mu.Lock()
	before := len(b.calls)
	b.mu.Unlock()
	sub := s.Subscribe("unknown-epoch:1", filter)
	defer sub.Close()
	list := resetEvents(t, sub)
	if len(list) != 1 || list[0].Kind != "chat.updated" || list[0].HostID != "one" || list[0].Resource != model.Handle(testChatURI) {
		t.Fatalf("resource-scoped reset = %+v", list)
	}
	b.mu.Lock()
	after := len(b.calls)
	b.mu.Unlock()
	if before != after {
		t.Fatal("Subscribe performed backend I/O")
	}
	state, err := json.Marshal(&ahptypes.ChatState{Resource: testChatURI, Title: "allowed live update", Status: ahptypes.SessionStatusIdle})
	if err != nil {
		t.Fatal(err)
	}
	b.emit("two", Update{Kind: "chat", URI: testChatURI, Generation: 1, Revision: 2, State: state})
	b.emit("one", Update{Kind: "connection", Generation: 1, Status: "connected"})
	b.emit("one", Update{Kind: "chat", URI: testChatURI, Generation: 1, Revision: 2, State: state})
	live := drainEvents(sub)
	if len(live) != 1 || live[0].Kind != "chat.updated" || live[0].HostID != "one" {
		t.Fatalf("resource-scoped live = %+v", live)
	}
}

func TestCanceledRequestCannotStartMutation(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.Execute(ctx, testPatch(`{"title":"never"}`))
	requireCode(t, err, "host_unavailable")
	if len(b.matching("Session")) != 0 || len(b.matching("Dispatch")) != 0 {
		t.Fatal("already canceled command performed work")
	}
}
