package ahpclient

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/service"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const testSessionURI = "ahp-session:/same"
const testChatURI = "ahp-chat:/same"
const testWait = 5 * time.Second

// fakeTransport speaks the SDK's decoded protocol, not a parallel JSON-RPC
// implementation. Send records typed requests and replies through the same
// ordered receive queue used by server notifications.
type fakeTransport struct {
	mu       sync.Mutex
	requests []ahptypes.JsonRpcRequest
	incoming chan ahp.TransportMessage
	closed   chan struct{}
	once     sync.Once
	label    string
	fromSeq  int64
}

var _ ahp.Transport = (*fakeTransport)(nil)

func newFakeTransport(label string, fromSeq int64) *fakeTransport {
	return &fakeTransport{incoming: make(chan ahp.TransportMessage, 8192), closed: make(chan struct{}), label: label, fromSeq: fromSeq}
}

func (f *fakeTransport) Send(ctx context.Context, m ahp.TransportMessage) error {
	parsed, err := m.IntoParsed()
	if err != nil {
		return err
	}
	if parsed.Request == nil {
		return fmt.Errorf("unexpected client message: %+v", parsed)
	}
	r := *parsed.Request
	r.Params = append(json.RawMessage(nil), r.Params...)
	f.mu.Lock()
	f.requests = append(f.requests, r)
	f.mu.Unlock()
	var result any
	switch r.Method {
	case "initialize":
		var p ahptypes.InitializeParams
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return err
		}
		if p.Channel != ahptypes.RootResourceURI || p.ClientId == "" || len(p.ProtocolVersions) == 0 {
			return fmt.Errorf("invalid initialize: %+v", p)
		}
		result = ahptypes.InitializeResult{ProtocolVersion: p.ProtocolVersions[0], ServerSeq: f.fromSeq}
	case "subscribe":
		var p ahptypes.SubscribeParams
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return err
		}
		var body string
		switch p.Channel {
		case ahptypes.RootResourceURI:
			body = `{"agents":[],"config":{"schema":{},"values":{"nested":{"items":[1,2]}}},"_meta":{"host":` + fmt.Sprintf("%q", f.label) + `}}`
		case testSessionURI:
			body = `{"title":` + fmt.Sprintf("%q", f.label) + `,"lifecycle":"ready","status":0,"chats":[{"resource":"ahp-chat:/same","title":"Chat","workingDirectories":["file:///original"]}],"_meta":{"nested":{"x":1}}}`
		case "ahp-changeset:/fixture":
			body = `{"status":"ready","files":[],"operations":[]}`
		case testChatURI:
			body = `{"resource":"ahp-chat:/same","title":` + fmt.Sprintf("%q", f.label) + `,"status":0,"modifiedAt":"2026-01-01T00:00:00Z","turns":[],"queuedMessages":[]}`
		default:
			return fmt.Errorf("unexpected subscription %q", p.Channel)
		}
		var state ahptypes.SnapshotState
		if err := json.Unmarshal([]byte(body), &state); err != nil {
			return err
		}
		result = ahptypes.SubscribeResult{Snapshot: &ahptypes.Snapshot{Resource: p.Channel, FromSeq: f.fromSeq, State: state}}
	case "listSessions":
		var p ahptypes.ListSessionsParams
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return err
		}
		if p.Channel != ahptypes.RootResourceURI || p.Limit == nil || *p.Limit != 200 {
			return fmt.Errorf("invalid listSessions: %+v", p)
		}
		cursor := "opaque/page:2"
		if p.Cursor == nil {
			activity := "working"
			result = ahptypes.ListSessionsResult{Items: []ahptypes.SessionSummary{{Resource: testSessionURI, Title: f.label, Activity: &activity, WorkingDirectories: []string{"file:///original"}}}, NextCursor: &cursor}
		} else if *p.Cursor == cursor {
			result = ahptypes.ListSessionsResult{Items: []ahptypes.SessionSummary{{Resource: "ahp-session:/second", Title: "Second"}}}
		} else {
			return fmt.Errorf("unexpected cursor %q", *p.Cursor)
		}
	default:
		return fmt.Errorf("unexpected method %q", r.Method)
	}
	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return f.enqueue(ctx, ahp.NewParsedMessage(ahptypes.JsonRpcMessage{SuccessResponse: &ahptypes.JsonRpcSuccessResponse{JsonRpc: ahptypes.JsonRpcV2, ID: r.ID, Result: data}}))
}

func (f *fakeTransport) enqueue(ctx context.Context, m ahp.TransportMessage) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-f.closed:
		return ahp.ErrClosed
	case f.incoming <- m:
		return nil
	}
}
func (f *fakeTransport) Recv(ctx context.Context) (ahp.TransportMessage, error) {
	select {
	case <-ctx.Done():
		return ahp.TransportMessage{}, ctx.Err()
	case <-f.closed:
		return ahp.TransportMessage{}, ahp.ErrClosed
	case m := <-f.incoming:
		return m, nil
	}
}
func (f *fakeTransport) Close(context.Context) error {
	f.once.Do(func() { close(f.closed) })
	return nil
}
func (f *fakeTransport) count(method, uri string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if r.Method != method {
			continue
		}
		var p struct {
			Channel string `json:"channel"`
		}
		_ = json.Unmarshal(r.Params, &p)
		if uri == "" || p.Channel == uri {
			n++
		}
	}
	return n
}
func (f *fakeTransport) notify(t *testing.T, method string, params any) {
	t.Helper()
	data, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	if err := f.enqueue(ctx, ahp.NewParsedMessage(ahptypes.JsonRpcMessage{Notification: &ahptypes.JsonRpcNotification{JsonRpc: ahptypes.JsonRpcV2, Method: method, Params: data}})); err != nil {
		t.Fatal(err)
	}
}
func testAction(t *testing.T, uri string, seq int64, body string) ahptypes.ActionEnvelope {
	t.Helper()
	var action ahptypes.StateAction
	if err := json.Unmarshal([]byte(body), &action); err != nil {
		t.Fatal(err)
	}
	return ahptypes.ActionEnvelope{Channel: uri, ServerSeq: seq, Action: action}
}

// Updates are collected synchronously and waited on without polling or sleeps.
type updateLog struct {
	mu      sync.Mutex
	updates []service.Update
	changed chan struct{}
}

func newUpdateLog() *updateLog { return &updateLog{changed: make(chan struct{}, 1)} }
func (l *updateLog) emit(u service.Update) {
	l.mu.Lock()
	l.updates = append(l.updates, u)
	l.mu.Unlock()
	select {
	case l.changed <- struct{}{}:
	default:
	}
}
func (l *updateLog) wait(t *testing.T, match func(service.Update) bool) service.Update {
	t.Helper()
	timer := time.NewTimer(testWait)
	defer timer.Stop()
	for {
		l.mu.Lock()
		for _, u := range l.updates {
			if match(u) {
				l.mu.Unlock()
				return u
			}
		}
		l.mu.Unlock()
		select {
		case <-l.changed:
		case <-timer.C:
			t.Fatal("timed out waiting for update")
		}
	}
}
func waitClosed(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(testWait):
		t.Fatal("timed out waiting for close/barrier")
	}
}
func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	t.Cleanup(cancel)
	return ctx
}
func testBackend(t *testing.T, factory func(context.Context, string) (ahp.Transport, error)) *Backend {
	t.Helper()
	b := New(Options{TransportFactory: factory, DialTimeout: testWait, RequestTimeout: testWait})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testWait)
		defer cancel()
		if err := b.Shutdown(ctx); err != nil {
			t.Errorf("cleanup shutdown: %v", err)
		}
	})
	return b
}
func connectTestHost(t *testing.T, b *Backend, id string, emit func(service.Update)) {
	t.Helper()
	if err := b.Connect(testContext(t), model.Host{ID: id, Endpoint: "ws://" + id + "/rpc"}, "", emit); err != nil {
		t.Fatal(err)
	}
}

func TestBackendConnectDeduplicates(t *testing.T) {
	f := newFakeTransport("host", 0)
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	var dials atomic.Int32
	b := testBackend(t, func(ctx context.Context, endpoint string) (ahp.Transport, error) {
		if endpoint != "wss://example.test/rpc?existing=1&tkn=secret+token" {
			return nil, fmt.Errorf("unexpected endpoint %q", endpoint)
		}
		if dials.Add(1) == 1 {
			close(entered)
		}
		select {
		case <-release:
			return f, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	ctx := testContext(t)
	config := model.Host{ID: "host", Endpoint: "wss://example.test/rpc?existing=1"}
	log := newUpdateLog()
	results := make(chan error, 24)
	for i := 0; i < cap(results); i++ {
		go func() { results <- b.Connect(ctx, config, "secret token", log.emit) }()
	}
	waitClosed(t, entered)
	unblock()
	for i := 0; i < cap(results); i++ {
		select {
		case err := <-results:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("connect waiters did not finish")
		}
	}
	if err := b.Connect(ctx, config, "secret token", log.emit); err != nil {
		t.Fatal(err)
	}
	if dials.Load() != 1 || f.count("initialize", "") != 1 || f.count("subscribe", "") != 1 || f.count("listSessions", "") != 2 {
		t.Fatalf("not deduplicated: dials=%d init=%d subscribe=%d pages=%d", dials.Load(), f.count("initialize", ""), f.count("subscribe", ""), f.count("listSessions", ""))
	}
	u := log.wait(t, func(u service.Update) bool { return u.Status == "connected" && u.Protocol != "" })
	if u.HostID != "host" || u.Generation == 0 || u.ClientID == "" || u.Protocol != ahptypes.SupportedProtocolVersions()[0] {
		t.Fatalf("missing connection identity: %+v", u)
	}
}

func TestBackendConnectReplacesChangedConfiguration(t *testing.T) {
	var mu sync.Mutex
	var endpoints []string
	var transports []*fakeTransport
	b := testBackend(t, func(_ context.Context, endpoint string) (ahp.Transport, error) {
		f := newFakeTransport("host", 0)
		mu.Lock()
		endpoints = append(endpoints, endpoint)
		transports = append(transports, f)
		mu.Unlock()
		return f, nil
	})
	ctx := testContext(t)
	config := model.Host{ID: "host", Endpoint: "ws://first/rpc"}
	for i, token := range []string{"old", "new", "new"} {
		if i == 2 {
			config.Endpoint = "wss://second/rpc"
		}
		if err := b.Connect(ctx, config, token, nil); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		fs := append([]*fakeTransport(nil), transports...)
		mu.Unlock()
		if len(fs) != i+1 {
			t.Fatalf("configuration replacement dials: %d", len(fs))
		}
		if i > 0 {
			waitClosed(t, fs[i-1].closed)
		}
	}
	mu.Lock()
	got := append([]string(nil), endpoints...)
	mu.Unlock()
	want := []string{"ws://first/rpc?tkn=old", "ws://first/rpc?tkn=new", "wss://second/rpc?tkn=new"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("dial endpoints: %v", got)
	}
}

func TestBackendHostIsolationLazyStateAndReducerIngress(t *testing.T) {
	a, other := newFakeTransport("A", 0), newFakeTransport("B", 0)
	log := newUpdateLog()
	b := testBackend(t, func(_ context.Context, endpoint string) (ahp.Transport, error) {
		switch endpoint {
		case "ws://a/rpc":
			return a, nil
		case "ws://b/rpc":
			return other, nil
		default:
			return nil, fmt.Errorf("unexpected endpoint %q", endpoint)
		}
	})
	// Consumer mutation must not mutate committed state (including SDK unions).
	emit := func(u service.Update) {
		if u.HostID == "a" {
			if len(u.State) > 0 {
				u.State[0] = '!'
			}
			if u.Envelope != nil {
				switch p := u.Envelope.Action.Value.(type) {
				case *ahptypes.ChatResponsePartAction:
					p.Part.Value.(*ahptypes.MarkdownResponsePart).Content = "consumer mutation"
				case *ahptypes.RootConfigChangedAction:
					p.Config["ingress"][0] = '!'
				}
			}
		}
		log.emit(u)
	}
	connectTestHost(t, b, "a", emit)
	connectTestHost(t, b, "b", emit)
	ctx := testContext(t)
	for _, f := range []*fakeTransport{a, other} {
		if f.count("subscribe", "") != 1 {
			t.Fatal("session/chat subscribed eagerly")
		}
	}
	root, err := b.Root(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	root.Config.Values["nested"][0] = '!'
	root.Meta["host"][0] = '!'
	root, err = b.Root(ctx, "a")
	if err != nil || string(root.Config.Values["nested"]) != `{"items":[1,2]}` || string(root.Meta["host"]) != `"A"` {
		t.Fatalf("root alias: %+v %v", root, err)
	}
	catalog, err := b.Sessions(ctx, "a")
	if err != nil || len(catalog) != 2 || catalog[0].Title != "A" || catalog[1].Resource != "ahp-session:/second" {
		t.Fatalf("paginated catalog: %+v %v", catalog, err)
	}
	catalog[0].WorkingDirectories[0] = "mutated"
	*catalog[0].Activity = "mutated"
	catalog, err = b.Sessions(ctx, "a")
	if err != nil || catalog[0].WorkingDirectories[0] != "file:///original" || *catalog[0].Activity != "working" {
		t.Fatal("catalog alias", err)
	}
	for _, id := range []string{"a", "b"} {
		s, err := b.Session(ctx, id, testSessionURI)
		if err != nil {
			t.Fatal(err)
		}
		s.Chats[0].WorkingDirectories[0] = "mutated"
		s.Meta["nested"][0] = '!'
		s, err = b.Session(ctx, id, testSessionURI)
		if err != nil || s.Chats[0].WorkingDirectories[0] != "file:///original" || string(s.Meta["nested"]) != `{"x":1}` {
			t.Fatal("session alias", err)
		}
		if _, err := b.Chat(ctx, id, testChatURI); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Chat(ctx, id, testChatURI); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []*fakeTransport{a, other} {
		if f.count("subscribe", testSessionURI) != 1 || f.count("subscribe", testChatURI) != 1 {
			t.Fatal("lazy selection not retained")
		}
	}
	a.notify(t, "action", testAction(t, ahptypes.RootResourceURI, 1, `{"type":"root/configChanged","config":{"ingress":{"nested":[3]}}}`))
	a.notify(t, "action", testAction(t, testSessionURI, 1, `{"type":"session/titleChanged","title":"Changed A"}`))
	a.notify(t, "action", testAction(t, testChatURI, 1, `{"type":"chat/turnStarted","turnId":"turn","startedAt":"2026-01-01T00:00:00Z","message":{"kind":"user","content":[]}}`))
	a.notify(t, "action", testAction(t, testChatURI, 2, `{"type":"chat/responsePart","turnId":"turn","part":{"kind":"markdown","id":"text","content":"Hello","_meta":{"nested":{"x":1}}}}`))
	a.notify(t, "action", testAction(t, testChatURI, 3, `{"type":"chat/delta","turnId":"turn","partId":"text","content":" world"}`))
	// Waiting for delivery is a reader/actor barrier; a subsequent API read
	// must observe these notifications, not SDK fan-out's potentially lost copy.
	u := log.wait(t, func(u service.Update) bool {
		return u.HostID == "a" && u.Kind == "action" && u.URI == testChatURI && u.Envelope.ServerSeq == 3
	})
	if u.Revision != 4 {
		t.Fatalf("chat revision %d", u.Revision)
	}
	chat, err := b.Chat(ctx, "a", testChatURI)
	if err != nil {
		t.Fatal(err)
	}
	part := chat.ActiveTurn.ResponseParts[0].Value.(*ahptypes.MarkdownResponsePart)
	if part.Content != "Hello world" {
		t.Fatal(part.Content)
	}
	part.Content = "read mutation"
	chat.ActiveTurn.ResponseParts = nil
	chat, err = b.Chat(ctx, "a", testChatURI)
	if err != nil {
		t.Fatal(err)
	}
	part = chat.ActiveTurn.ResponseParts[0].Value.(*ahptypes.MarkdownResponsePart)
	if part.Content != "Hello world" {
		t.Fatal("chat union alias")
	}
	s, err := b.Session(ctx, "a", testSessionURI)
	if err != nil || s.Title != "Changed A" {
		t.Fatal("session reducer", err)
	}
	s, err = b.Session(ctx, "b", testSessionURI)
	if err != nil || s.Title != "B" {
		t.Fatal("session leaked between hosts", err)
	}
	chat, err = b.Chat(ctx, "b", testChatURI)
	if err != nil || chat.Title != "B" || chat.ActiveTurn != nil {
		t.Fatal("chat leaked between hosts", err)
	}
	root, err = b.Root(ctx, "a")
	if err != nil || string(root.Config.Values["ingress"]) != `{"nested":[3]}` {
		t.Fatal("root reducer or envelope alias", err)
	}
	otherRoot, err := b.Root(ctx, "b")
	if err != nil || string(otherRoot.Meta["host"]) != `"B"` || otherRoot.Config.Values["ingress"] != nil {
		t.Fatal("root leaked between hosts", err)
	}
	otherCatalog, err := b.Sessions(ctx, "b")
	if err != nil || otherCatalog[0].Title != "B" {
		t.Fatal("catalog leaked between hosts", err)
	}
}

func TestBackendRemoveDuringConnectClosesLateTransport(t *testing.T) {
	f := newFakeTransport("late", 0)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	b := testBackend(t, func(context.Context, string) (ahp.Transport, error) {
		close(entered)
		<-release // Deliberately model a dialer returning after cancellation.
		return f, nil
	})
	result := make(chan error, 1)
	ctx := testContext(t)
	go func() { result <- b.Connect(ctx, model.Host{ID: "late", Endpoint: "ws://late/rpc"}, "", nil) }()
	waitClosed(t, entered)
	removeCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := b.Disconnect(removeCtx, "late"); model.ErrorCode(err) != "timeout" {
		t.Fatalf("disconnect: %v", err)
	}
	if _, err := b.Root(ctx, "late"); model.ErrorCode(err) != "host_unavailable" {
		t.Fatalf("removed host readable: %v", err)
	}
	// Shutdown must wait for removed actors too, not only hosts still in the map.
	shutdownCtx, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	if err := b.Shutdown(shutdownCtx); model.ErrorCode(err) != "timeout" {
		t.Fatalf("shutdown ignored in-flight removed actor: %v", err)
	}
	unblock()
	waitClosed(t, f.closed)
	select {
	case err := <-result:
		if model.ErrorCode(err) != "host_unavailable" {
			t.Fatalf("late connect: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("late connect did not finish")
	}
	if f.count("initialize", "") != 0 {
		t.Fatal("canceled dial initialized")
	}
	if err := b.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestBackendShutdown(t *testing.T) {
	var mu sync.Mutex
	var transports []*fakeTransport
	b := testBackend(t, func(context.Context, string) (ahp.Transport, error) {
		f := newFakeTransport("host", 0)
		mu.Lock()
		transports = append(transports, f)
		mu.Unlock()
		return f, nil
	})
	connectTestHost(t, b, "a", nil)
	connectTestHost(t, b, "b", nil)
	ctx := testContext(t)
	if err := b.Disconnect(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if err := b.Disconnect(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if err := b.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := b.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	fs := append([]*fakeTransport(nil), transports...)
	mu.Unlock()
	for _, f := range fs {
		waitClosed(t, f.closed)
	}
	if _, err := b.Root(ctx, "b"); model.ErrorCode(err) != "host_unavailable" {
		t.Fatalf("shutdown host readable: %v", err)
	}
	if err := b.Connect(ctx, model.Host{ID: "c", Endpoint: "ws://c/rpc"}, "", nil); model.ErrorCode(err) != "host_unavailable" {
		t.Fatalf("connect after shutdown: %v", err)
	}
	mu.Lock()
	n := len(transports)
	mu.Unlock()
	if n != 2 {
		t.Fatalf("dialed after shutdown: %d", n)
	}
}

func TestBackendReconnectSnapshotFallback(t *testing.T) {
	for _, failure := range []string{"transport", "overflow"} {
		t.Run(failure, func(t *testing.T) {
			first, second := newFakeTransport("old", 0), newFakeTransport("fresh", 50)
			var dials atomic.Int32
			log := newUpdateLog()
			blocked, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			b := testBackend(t, func(context.Context, string) (ahp.Transport, error) {
				switch dials.Add(1) {
				case 1:
					return first, nil
				case 2:
					return second, nil
				default:
					return nil, fmt.Errorf("unexpected extra reconnect")
				}
			})
			emit := func(u service.Update) {
				log.emit(u)
				if failure == "overflow" && u.Kind == "action" && u.Envelope.ServerSeq == 1 {
					close(blocked)
					<-release // Hold the actor while the SDK reader fills ingress.
				}
			}
			connectTestHost(t, b, "a", emit)
			ctx := testContext(t)
			if _, err := b.Session(ctx, "a", testSessionURI); err != nil {
				t.Fatal(err)
			}
			if _, err := b.Chat(ctx, "a", testChatURI); err != nil {
				t.Fatal(err)
			}
			initial := log.wait(t, func(u service.Update) bool { return u.Status == "connected" && u.Protocol != "" })
			first.notify(t, "action", testAction(t, testChatURI, 1, `{"type":"chat/activityChanged","activity":"old activity"}`))
			log.wait(t, func(u service.Update) bool { return u.Kind == "action" && u.Envelope.ServerSeq == 1 })
			switch failure {
			case "transport":
				_ = first.Close(ctx)
			case "overflow":
				waitClosed(t, blocked)
				// Actor cannot consume; capacity + 1 guarantees loss detection.
				for i := 0; i < 4097; i++ {
					first.notify(t, "action", testAction(t, testChatURI, int64(i+2), `{"type":"chat/activityChanged","activity":"must not publish"}`))
				}
				waitClosed(t, first.closed)
				unblock()
			}
			recovered := log.wait(t, func(u service.Update) bool {
				return u.Status == "connected" && u.Protocol != "" && u.Generation > initial.Generation
			})
			if recovered.ClientID == initial.ClientID || recovered.HostID != "a" {
				t.Fatalf("reused connection identity: %+v", recovered)
			}
			log.wait(t, func(u service.Update) bool { return u.Kind == "invalidated" && u.Generation == initial.Generation })
			for _, uri := range []string{ahptypes.RootResourceURI, testSessionURI, testChatURI} {
				if second.count("subscribe", uri) != 1 {
					t.Fatalf("desired snapshot not recovered: %s", uri)
				}
			}
			if second.count("listSessions", "") != 2 {
				t.Fatal("catalog not recovered")
			}
			chat, err := b.Chat(ctx, "a", testChatURI)
			if err != nil || chat.Title != "fresh" || chat.Activity != nil {
				t.Fatalf("stale chat after fallback: %+v %v", chat, err)
			}
			session, err := b.Session(ctx, "a", testSessionURI)
			if err != nil || session.Title != "fresh" {
				t.Fatal("session fallback", err)
			}
			catalog, err := b.Sessions(ctx, "a")
			if err != nil || catalog[0].Title != "fresh" {
				t.Fatal("catalog fallback", err)
			}
			// Snapshot checkpoint filters replay, but a newer ingress action works.
			second.notify(t, "action", testAction(t, testChatURI, 50, `{"type":"chat/activityChanged","activity":"obsolete replay"}`))
			log.wait(t, func(u service.Update) bool {
				return u.Kind == "action" && u.Generation == recovered.Generation && u.Envelope.ServerSeq == 50
			})
			chat, err = b.Chat(ctx, "a", testChatURI)
			if err != nil || chat.Activity != nil {
				t.Fatal("snapshot checkpoint ignored", err)
			}
			second.notify(t, "action", testAction(t, testChatURI, 51, `{"type":"chat/activityChanged","activity":"new activity"}`))
			log.wait(t, func(u service.Update) bool {
				return u.Kind == "action" && u.Generation == recovered.Generation && u.Envelope.ServerSeq == 51
			})
			chat, err = b.Chat(ctx, "a", testChatURI)
			if err != nil || chat.Activity == nil || *chat.Activity != "new activity" {
				t.Fatal("new ingress after recovery", err)
			}
			if failure == "overflow" {
				log.mu.Lock()
				defer log.mu.Unlock()
				for _, u := range log.updates {
					if u.Generation == initial.Generation && u.Kind == "action" && u.Envelope.ServerSeq > 1 {
						t.Fatal("published incomplete overflow generation")
					}
				}
			}
		})
	}
}

// Protocol rejection is terminal in the current implementation, unlike a
// transport fault. In particular deliveryFailed does not trigger fallback.
func TestBackendDeliveryFailedIsTerminal(t *testing.T) {
	f := newFakeTransport("host", 0)
	var dials atomic.Int32
	log := newUpdateLog()
	b := testBackend(t, func(context.Context, string) (ahp.Transport, error) {
		dials.Add(1)
		return f, nil
	})
	connectTestHost(t, b, "a", log.emit)
	ctx := testContext(t)
	f.notify(t, "channel/deliveryFailed", struct{}{})
	u := log.wait(t, func(u service.Update) bool { return u.Status == "failed" })
	if u.ErrorCode != "host_unavailable" {
		t.Fatalf("protocol failure: %+v", u)
	}
	waitClosed(t, f.closed)
	if _, err := b.Root(ctx, "a"); model.ErrorCode(err) != "host_unavailable" {
		t.Fatalf("terminal host readable: %v", err)
	}
	if dials.Load() != 1 {
		t.Fatal("terminal protocol rejection retried")
	}
}

func TestIngressTransportOwnsParamsAndFaultsOnOverflow(t *testing.T) {
	f := newFakeTransport("host", 0)
	tap := &ingressTransport{Transport: f, events: make(chan ahptypes.JsonRpcNotification, 1)}
	params := json.RawMessage(`{"nested":[1]}`)
	m := ahp.NewParsedMessage(ahptypes.JsonRpcMessage{Notification: &ahptypes.JsonRpcNotification{JsonRpc: ahptypes.JsonRpcV2, Method: "action", Params: params}})
	ctx := testContext(t)
	if err := f.enqueue(ctx, m); err != nil {
		t.Fatal(err)
	}
	if _, err := tap.Recv(ctx); err != nil {
		t.Fatal(err)
	}
	params[0] = '!'
	owned := <-tap.events
	if !reflect.DeepEqual(owned.Params, json.RawMessage(`{"nested":[1]}`)) {
		t.Fatal("ingress retained transport buffer")
	}
	for i := 0; i < 2; i++ {
		if err := f.enqueue(ctx, m); err != nil {
			t.Fatal(err)
		}
		_, err := tap.Recv(ctx)
		if i == 0 && err != nil {
			t.Fatal(err)
		}
		if i == 1 && err != errIngressOverflow {
			t.Fatalf("overflow: %v", err)
		}
	}
	if !tap.failed.Load() {
		t.Fatal("overflow did not latch failure")
	}
}
