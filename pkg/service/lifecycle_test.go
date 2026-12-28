package service

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"go.opentelemetry.io/otel/trace"
)

// lifecycleBackend delegates protocol reads/writes to the existing fake, but
// models dial completion and resource ownership separately. Callbacks remain
// callable after retirement, just like already queued transport notifications.
// No hook or callback runs under either fake's mutex.
type lifecycleBackend struct {
	*fakeBackend
	lifeMu     sync.Mutex
	dials      []*lifecycleDial
	resources  map[*lifecycleDial]bool
	entered    chan *lifecycleDial
	retireGate <-chan struct{}
	overlaps   []string
}

type lifecycleDial struct {
	ctx      context.Context
	host     model.Host
	token    string
	callback func(Update)
	release  chan struct{}
	returned chan struct{}
	once     sync.Once
}

func (d *lifecycleDial) proceed()      { d.once.Do(func() { close(d.release) }) }
func (d *lifecycleDial) emit(u Update) { d.callback(u) }

var _ Backend = (*lifecycleBackend)(nil)

func newLifecycleService(t *testing.T) (*Service, *lifecycleBackend) {
	t.Helper()
	fake := newFakeBackend()
	s := testService(t, fake)
	b := &lifecycleBackend{fakeBackend: fake, resources: map[*lifecycleDial]bool{}, entered: make(chan *lifecycleDial, 32)}
	// testService has no hosts yet, hence no concurrent backend users.
	s.opts.Backend = b
	t.Cleanup(func() {
		// A failed assertion must not strand a dial during testService cleanup.
		b.lifeMu.Lock()
		list := append([]*lifecycleDial(nil), b.dials...)
		b.lifeMu.Unlock()
		for _, d := range list {
			d.proceed()
		}
	})
	return s, b
}

func (b *lifecycleBackend) Connect(ctx context.Context, h model.Host, token string, cb func(Update)) error {
	d := &lifecycleDial{ctx: ctx, host: h, token: token, callback: cb, release: make(chan struct{}), returned: make(chan struct{})}
	b.lifeMu.Lock()
	for _, old := range b.dials {
		if old.host.ID == h.ID {
			select {
			case <-old.returned:
			default:
				b.overlaps = append(b.overlaps, "Connect before retired dial returned")
			}
		}
	}
	b.dials = append(b.dials, d)
	gate := b.retireGate
	b.lifeMu.Unlock()
	b.mu.Lock()
	b.calls = append(b.calls, backendCall{host: h.ID, method: "Connect", uri: h.Endpoint, token: token})
	b.callbacks[h.ID] = cb
	b.mu.Unlock()
	defer close(d.returned)
	b.entered <- d
	select {
	case <-ctx.Done():
		if gate != nil {
			<-gate
		}
		// Deliberately hostile late success after cancellation. It must not
		// resurrect the retired host or its cached projections.
		cb(Update{Kind: "connection", HostID: h.ID, Generation: 999, Status: "connected"})
		return ctx.Err()
	case <-d.release:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	b.lifeMu.Lock()
	b.resources[d] = true
	b.lifeMu.Unlock()
	cb(Update{Kind: "connection", HostID: h.ID, Generation: 1, Status: "connected", Protocol: "1.1.0"})
	return nil
}

func (b *lifecycleBackend) Disconnect(ctx context.Context, id string) error {
	b.lifeMu.Lock()
	for _, d := range b.dials {
		if d.host.ID != id {
			continue
		}
		select {
		case <-d.returned:
		default:
			b.overlaps = append(b.overlaps, "Disconnect before dial returned")
		}
		select {
		case <-d.ctx.Done():
		default:
			b.overlaps = append(b.overlaps, "Disconnect before lifetime canceled")
		}
		delete(b.resources, d)
	}
	b.lifeMu.Unlock()
	return b.fakeBackend.Disconnect(ctx, id)
}

func (b *lifecycleBackend) Shutdown(ctx context.Context) error {
	b.lifeMu.Lock()
	list := append([]*lifecycleDial(nil), b.dials...)
	b.lifeMu.Unlock()
	for _, d := range list {
		select {
		case <-d.returned:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	b.lifeMu.Lock()
	clear(b.resources)
	b.lifeMu.Unlock()
	return b.fakeBackend.Shutdown(ctx)
}

func lifecycleReceive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for lifecycle synchronization")
	}
	var zero T
	return zero
}

func lifecycleWait(t *testing.T, ch <-chan struct{}) { t.Helper(); lifecycleReceive(t, ch) }

func lifecycleAsync(f func() error) <-chan error {
	result := make(chan error, 1)
	go func() { result <- f() }()
	return result
}

func lifecycleRegister(t *testing.T, s *Service, b *lifecycleBackend, enabled bool, token string) {
	t.Helper()
	b.seed("one", "one")
	if _, err := s.Register(context.Background(), model.HostInput{ID: "one", Endpoint: "wss://one.example/ahp", Enabled: &enabled, Token: &token}); err != nil {
		t.Fatal(err)
	}
}

func lifecycleAssertResources(t *testing.T, b *lifecycleBackend, want int) {
	t.Helper()
	b.lifeMu.Lock()
	defer b.lifeMu.Unlock()
	if len(b.resources) != want || len(b.overlaps) != 0 {
		t.Fatalf("resources=%d, want %d; lifetime overlaps=%v", len(b.resources), want, b.overlaps)
	}
}

func TestLifecycleConnectDeduplicatesBeforeRunAndOutlivesRequest(t *testing.T) {
	s, b := newLifecycleService(t)
	s.opts.RequestTimeout = 20 * time.Millisecond
	lifecycleRegister(t, s, b, false, "private-token")
	request, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	first := lifecycleAsync(func() error { return s.Connect(request, "one") })
	d := lifecycleReceive(t, b.entered)
	const waiters = 12
	results := make([]<-chan error, waiters)
	for i := range results {
		results[i] = lifecycleAsync(func() error { return s.Connect(context.Background(), "one") })
	}
	requireCode(t, lifecycleReceive(t, first), "timeout")
	if _, bounded := d.ctx.Deadline(); bounded {
		t.Fatal("dial inherited a request deadline")
	}
	select {
	case <-d.ctx.Done():
		t.Fatal("request timeout canceled service-owned dial")
	default:
	}
	// Also wait past the service's RequestTimeout; neither timeout owns Connect.
	lifecycleReceive(t, time.After(s.opts.RequestTimeout))
	select {
	case <-d.ctx.Done():
		t.Fatal("RequestTimeout canceled dial")
	default:
	}
	s.mu.Lock()
	running, status := s.running, s.hosts["one"].host.Status
	s.mu.Unlock()
	if running || status != "connecting" {
		t.Fatalf("before Run: running=%v status=%q", running, status)
	}
	d.proceed()
	for _, result := range results {
		if err := lifecycleReceive(t, result); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Connect(context.Background(), "one"); err != nil {
		t.Fatal(err)
	}
	if calls := b.matching("Connect"); len(calls) != 1 || calls[0].token != "private-token" {
		t.Fatalf("dedup calls=%+v", calls)
	}
	select {
	case <-d.ctx.Done():
		t.Fatal("successful Connect canceled its lifetime")
	default:
	}
	lifecycleAssertResources(t, b, 1)
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	lifecycleWait(t, d.ctx.Done())
	lifecycleAssertResources(t, b, 0)
}

func TestLifecycleShutdownCancelsBlockedDialBeforeRun(t *testing.T) {
	s, b := newLifecycleService(t)
	lifecycleRegister(t, s, b, false, "")
	connect := lifecycleAsync(func() error { return s.Connect(context.Background(), "one") })
	d := lifecycleReceive(t, b.entered)
	shutdown := lifecycleAsync(func() error { return s.Shutdown(context.Background()) })
	lifecycleWait(t, d.ctx.Done())
	requireCode(t, lifecycleReceive(t, connect), "host_unavailable")
	if err := lifecycleReceive(t, shutdown); err != nil {
		t.Fatal(err)
	}
	lifecycleWait(t, d.returned)
	before := lifecycleSnapshot(s)
	lifecycleEmitProjections(t, b, d, 1000, "late-shutdown")
	d.emit(Update{Kind: "connection", Generation: 1000, Status: "connected"})
	if after := lifecycleSnapshot(s); !reflect.DeepEqual(before, after) || after.Host.Status != "disconnected" {
		t.Fatal("callback changed stopped service")
	}
	lifecycleAssertResources(t, b, 0)
}

func TestLifecycleRemoveDuringBlockedDial(t *testing.T) {
	s, b := newLifecycleService(t)
	lifecycleRegister(t, s, b, false, "private-token")
	connect := lifecycleAsync(func() error { return s.Connect(context.Background(), "one") })
	d := lifecycleReceive(t, b.entered)
	removed := lifecycleAsync(func() error { return s.RemoveHost(context.Background(), "one") })
	lifecycleWait(t, d.ctx.Done())
	if err := lifecycleReceive(t, removed); err != nil {
		t.Fatal(err)
	}
	requireCode(t, lifecycleReceive(t, connect), "host_unavailable")
	lifecycleWait(t, d.returned)
	lifecycleEmitProjections(t, b, d, 1000, "orphan")
	d.emit(Update{Kind: "connection", Generation: 1000, Status: "connected"})
	if got := s.Hosts(); len(got) != 0 {
		t.Fatalf("late callback resurrected host: %+v", got)
	}
	_, err := s.Sessions(context.Background(), "one")
	requireCode(t, err, "not_found")
	stored, err := s.opts.Registry.List(context.Background())
	if err != nil || len(stored) != 0 {
		t.Fatalf("registry=%+v err=%v", stored, err)
	}
	secret, err := s.opts.Secrets.Get(context.Background(), "one")
	if err != nil || secret != "" {
		t.Fatalf("secret not removed: err=%v", err)
	}
	if len(b.matching("Disconnect")) != 1 {
		t.Fatal("removal did not disconnect exactly once")
	}
	lifecycleAssertResources(t, b, 0)
	// Reusing the same ID must not allow the old epoch to affect its successor.
	lifecycleRegister(t, s, b, false, "new-token")
	next := lifecycleAsync(func() error { return s.Connect(context.Background(), "one") })
	current := lifecycleReceive(t, b.entered)
	current.proceed()
	if err := lifecycleReceive(t, next); err != nil {
		t.Fatal(err)
	}
	before := lifecycleSnapshot(s)
	lifecycleEmitProjections(t, b, d, 1001, "orphan")
	d.emit(Update{Kind: "connection", Generation: 1001, Status: "failed", ErrorCode: "timeout"})
	if after := lifecycleSnapshot(s); !reflect.DeepEqual(before, after) {
		t.Fatalf("retired callback changed reused host: status %q -> %q, generation %d -> %d, sessions=%d chats=%d", before.Host.Status, after.Host.Status, before.Host.Generation, after.Host.Generation, len(after.Sessions), len(after.Chats))
	}
	lifecycleAssertResources(t, b, 1)
}

func TestLifecycleReplacementSerializesRetirement(t *testing.T) {
	for _, kind := range []string{"endpoint", "token"} {
		t.Run(kind, func(t *testing.T) {
			s, b := newLifecycleService(t)
			gate := make(chan struct{})
			var gateOnce sync.Once
			openGate := func() { gateOnce.Do(func() { close(gate) }) }
			t.Cleanup(openGate)
			b.retireGate = gate
			lifecycleRegister(t, s, b, true, "old-token")
			old := lifecycleReceive(t, b.entered)
			endpoint, token := old.host.Endpoint, old.token
			if kind == "endpoint" {
				endpoint = "wss://replacement.example/ahp"
			} else {
				token = "new-token"
			}
			replaced := lifecycleAsync(func() error {
				_, err := s.UpdateHost(context.Background(), "one", model.HostInput{Endpoint: endpoint, Token: &token})
				return err
			})
			lifecycleWait(t, old.ctx.Done())
			// The canceled backend is deliberately still returning. Neither
			// Disconnect nor a new Connect may overtake it.
			if len(b.matching("Disconnect")) != 0 || len(b.matching("Connect")) != 1 {
				t.Fatal("replacement overtook canceled dial")
			}
			select {
			case err := <-replaced:
				t.Fatalf("replacement returned before retirement: %v", err)
			default:
			}
			contender := lifecycleAsync(func() error { return s.Connect(context.Background(), "one") })
			openGate()
			if err := lifecycleReceive(t, replaced); err != nil {
				t.Fatal(err)
			}
			current := lifecycleReceive(t, b.entered)
			if current.host.Endpoint != endpoint || current.token != token {
				t.Fatalf("replacement used wrong endpoint/token: %+v", current.host)
			}
			lifecycleWait(t, old.returned)
			current.proceed()
			if err := lifecycleReceive(t, contender); err != nil {
				t.Fatal(err)
			}
			before := lifecycleSnapshot(s)
			lifecycleEmitProjections(t, b, old, 9999, "retired")
			old.emit(Update{Kind: "connection", Status: "failed", Generation: 9999, ErrorCode: "timeout"})
			if after := lifecycleSnapshot(s); !reflect.DeepEqual(before, after) {
				t.Fatal("retired callback changed replacement")
			}
			if len(b.matching("Connect")) != 2 || len(b.matching("Disconnect")) != 1 {
				t.Fatalf("calls: Connect=%v Disconnect=%v", b.matching("Connect"), b.matching("Disconnect"))
			}
			lifecycleAssertResources(t, b, 1)
		})
	}
}

func TestLifecycleRunBlocksAndDoesNotCancelRemoteWork(t *testing.T) {
	s, b := newLifecycleService(t)
	s.opts.OperationTimeout = 3 * time.Second
	lifecycleRegister(t, s, b, false, "")
	// Arrange an enabled, disconnected host without Register's auto-connect,
	// so the first backend entry is unambiguously owned by Run.
	s.mu.Lock()
	s.hosts["one"].host.Enabled = true
	s.mu.Unlock()
	// A disabled host must not be started by Run.
	disabled := false
	if _, err := s.Register(context.Background(), model.HostInput{ID: "disabled", Endpoint: "wss://disabled.example/ahp", Enabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run := lifecycleAsync(func() error { return s.Run(ctx) })
	d := lifecycleReceive(t, b.entered)
	d.proceed()
	if err := s.Connect(context.Background(), "one"); err != nil {
		t.Fatal(err)
	}
	// Cache an active remote turn as well as an unacknowledged local action.
	// Neither is permission to cancel or dispose remote work on shutdown.
	b.mu.Lock()
	b.chats["one"][testChatURI].ActiveTurn = &ahptypes.ActiveTurn{Id: "remote-running"}
	b.dispatchHook = func(context.Context, string, string, ahptypes.StateAction, DispatchResult) error { return nil }
	b.mu.Unlock()
	chat, err := s.Chat(context.Background(), "one", model.Handle(testSessionURI), model.Handle(testChatURI))
	if err != nil || chat.ActiveTurn == nil {
		t.Fatalf("active remote turn not cached: chat=%+v err=%v", chat, err)
	}
	op, err := s.Execute(context.Background(), testPatch(`{"title":"pending"}`))
	if err != nil {
		t.Fatal(err)
	}
	// Wait for perform to finish dispatch, not merely Execute's acceptance.
	s.mu.Lock()
	e := s.operations[op.ID]
	s.mu.Unlock()
	deadline := time.After(3 * time.Second)
	for {
		s.mu.Lock()
		dispatching := e.dispatching
		s.mu.Unlock()
		if !dispatching {
			break
		}
		select {
		case <-deadline:
			t.Fatal("operation never dispatched")
		case <-time.After(time.Millisecond):
		}
	}
	select {
	case err := <-run:
		t.Fatalf("Run returned without cancellation: %v", err)
	default:
	}
	if len(b.matching("Shutdown")) != 0 {
		t.Fatal("Run shut down prematurely")
	}
	cancel()
	if err := lifecycleReceive(t, run); err != nil {
		t.Fatal(err)
	}
	lifecycleWait(t, d.ctx.Done())
	awaitOperation(t, s, op, "unknown", "host_unavailable")
	if len(b.matching("Connect")) != 1 || len(b.matching("Shutdown")) != 1 {
		t.Fatal("Run did not start only enabled hosts and shut down once")
	}
	if len(b.matching("Dispatch")) != 1 || len(b.matching("disposeSession")) != 0 || len(b.matching("cancelTurn")) != 0 {
		t.Fatal("local shutdown automatically canceled/disposed remote work")
	}
	if cached := lifecycleSnapshot(s).Chats[model.Handle(testChatURI)]; !cached.Stale || cached.ActiveTurn == nil || cached.ActiveTurn.Id != "remote-running" {
		t.Fatalf("shutdown discarded remote work instead of marking it stale: %+v", cached)
	}
	lifecycleAssertResources(t, b, 0)
	requireCode(t, s.Run(context.Background()), "conflict")
}

type lifecycleView struct {
	Host     model.Host
	Catalog  model.Catalog
	Sessions map[string]model.Session
	Chats    map[string]model.Chat
}

func lifecycleSnapshot(s *Service) lifecycleView {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.hosts["one"]
	return detached(lifecycleView{h.host, h.catalog, h.sessions, h.chats})
}

func lifecycleEmitProjections(t *testing.T, b *lifecycleBackend, d *lifecycleDial, generation uint64, title string) {
	t.Helper()
	b.mu.Lock()
	catalog := testClone(b.catalogs["one"])
	session := testClone(b.sessions["one"][testSessionURI])
	chat := testClone(b.chats["one"][testChatURI])
	b.mu.Unlock()
	catalog[0].Title, session.Title, chat.Title = title, title, title
	for _, v := range []struct {
		kind, uri string
		state     any
	}{
		{"catalog", "", catalog}, {"session", testSessionURI, session}, {"chat", testChatURI, chat},
	} {
		raw, err := json.Marshal(v.state)
		if err != nil {
			t.Fatal(err)
		}
		d.emit(Update{Kind: v.kind, HostID: "one", URI: v.uri, Generation: generation, Revision: generation, State: raw})
	}
}

func lifecycleAssertFreshness(t *testing.T, s *Service, catalog, session, chat bool) {
	t.Helper()
	v := lifecycleSnapshot(s)
	p, hasSession := v.Sessions[model.Handle(testSessionURI)]
	c, hasChat := v.Chats[model.Handle(testChatURI)]
	if !hasSession || !hasChat || v.Catalog.Stale != !catalog || p.Stale != !session || c.Stale != !chat {
		t.Fatalf("freshness want=%v/%v/%v, cache=%+v", catalog, session, chat, v)
	}
}

func TestLifecycleConnectingProjectionsFreshOnlyInCurrentGeneration(t *testing.T) {
	s, b := newLifecycleService(t)
	lifecycleRegister(t, s, b, false, "")
	connect := lifecycleAsync(func() error { return s.Connect(context.Background(), "one") })
	d := lifecycleReceive(t, b.entered)
	lifecycleEmitProjections(t, b, d, 7, "seven")
	lifecycleAssertFreshness(t, s, false, false, false)
	// A stale connection update must not freshen connecting snapshots.
	d.emit(Update{Kind: "connection", Generation: 6, Status: "connected"})
	lifecycleAssertFreshness(t, s, false, false, false)
	if v := lifecycleSnapshot(s); v.Host.Status != "connecting" {
		t.Fatal("stale connection changed status")
	}
	d.emit(Update{Kind: "connection", Generation: 7, Status: "connected"})
	lifecycleAssertFreshness(t, s, true, true, true)
	// Finish Connect: the wrapper's generation-1 callback is itself stale.
	d.proceed()
	if err := lifecycleReceive(t, connect); err != nil {
		t.Fatal(err)
	}
	d.emit(Update{Kind: "connection", Generation: 8, Status: "reconnecting"})
	lifecycleAssertFreshness(t, s, false, false, false)
	before := lifecycleSnapshot(s)
	lifecycleEmitProjections(t, b, d, 7, "stale-seven")
	d.emit(Update{Kind: "invalidated", Generation: 7})
	d.emit(Update{Kind: "connection", Generation: 7, Status: "failed", ErrorCode: "timeout"})
	if after := lifecycleSnapshot(s); !reflect.DeepEqual(before, after) {
		t.Fatal("stale generation mutated cached state")
	}
	// Only the catalog is committed in generation 8. Old session/chat state
	// must stay stale even when this generation becomes connected.
	raw, err := json.Marshal([]ahptypes.SessionSummary{{Resource: testSessionURI, Title: "eight"}})
	if err != nil {
		t.Fatal(err)
	}
	d.emit(Update{Kind: "catalog", Generation: 8, State: raw})
	lifecycleAssertFreshness(t, s, false, false, false)
	d.emit(Update{Kind: "connection", Generation: 8, Status: "connected"})
	lifecycleAssertFreshness(t, s, true, false, false)
	// A generation jump straight to connected cannot freshen any old cache.
	d.emit(Update{Kind: "connection", Generation: 9, Status: "connected"})
	lifecycleAssertFreshness(t, s, false, false, false)
	lifecycleEmitProjections(t, b, d, 9, "nine")
	lifecycleAssertFreshness(t, s, true, true, true)
	if v := lifecycleSnapshot(s); v.Catalog.Sessions[0].Title != "nine" || v.Sessions[model.Handle(testSessionURI)].Title != "nine" || v.Chats[model.Handle(testChatURI)].Title != "nine" {
		t.Fatalf("current projections not committed: %+v", v)
	}
	// Invalidation also clears freshness within the same generation.
	d.emit(Update{Kind: "invalidated", Generation: 9})
	d.emit(Update{Kind: "connection", Generation: 9, Status: "connected"})
	lifecycleAssertFreshness(t, s, false, false, false)
}

func TestLifecycleOperationPreservesInjectedSpanContext(t *testing.T) {
	for _, kind := range []string{"session.patch", "session.dispose"} {
		t.Run(kind, func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			want := trace.NewSpanContext(trace.SpanContextConfig{
				TraceID: trace.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
				SpanID:  trace.SpanID{1, 2, 3, 4, 5, 6, 7, 8}, TraceFlags: trace.FlagsSampled,
				TraceState: trace.TraceState{}, Remote: true,
			})
			request, cancel := context.WithCancel(trace.ContextWithSpanContext(context.Background(), want))
			defer cancel()
			seen := make(chan trace.SpanContext, 2)
			writeEntered := make(chan context.Context, 1)
			gate := make(chan struct{})
			var gateOnce sync.Once
			openGate := func() { gateOnce.Do(func() { close(gate) }) }
			defer openGate()
			b.mu.Lock()
			b.sessionHook = func(ctx context.Context, _, _ string) error { seen <- trace.SpanContextFromContext(ctx); return nil }
			writeHook := func(ctx context.Context) error {
				writeEntered <- ctx
				select {
				case <-gate:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			b.dispatchHook = func(ctx context.Context, id, uri string, action ahptypes.StateAction, r DispatchResult) error {
				if err := writeHook(ctx); err != nil {
					return err
				}
				b.ack(id, uri, action, r, nil)
				return nil
			}
			b.requestHook = func(ctx context.Context, _, method string, _, _ any) error {
				if method != "disposeSession" {
					return fmt.Errorf("unexpected method %s", method)
				}
				return writeHook(ctx)
			}
			b.mu.Unlock()
			command := testPatch(`{"title":"traced"}`)
			if kind == "session.dispose" {
				command.Kind, command.Body = kind, json.RawMessage(`{}`)
			}
			op, err := s.Execute(request, command)
			if err != nil {
				t.Fatal(err)
			}
			if got := lifecycleReceive(t, seen); !got.Equal(want) {
				t.Fatalf("preparation span context=%v, want %v", got, want)
			}
			writeCtx := lifecycleReceive(t, writeEntered)
			cancel()
			if got := trace.SpanContextFromContext(writeCtx); !got.Equal(want) {
				t.Fatalf("write span context=%v, want %v", got, want)
			}
			select {
			case <-writeCtx.Done():
				t.Fatal("request cancellation canceled accepted operation")
			default:
			}
			openGate()
			awaitOperation(t, s, op, "confirmed", "")
		})
	}
}

func TestLifecycleMaliciousConnectionErrorIsSanitized(t *testing.T) {
	s, b := newLifecycleService(t)
	lifecycleRegister(t, s, b, false, "private-token")
	connect := lifecycleAsync(func() error { return s.Connect(context.Background(), "one") })
	d := lifecycleReceive(t, b.entered)
	d.proceed()
	if err := lifecycleReceive(t, connect); err != nil {
		t.Fatal(err)
	}
	d.emit(Update{Kind: "connection", Generation: 1, Status: "failed", ErrorCode: "private-token\nBearer secret", Protocol: "wss://secret.example/?token=private-token"})
	h := s.Hosts()[0]
	if h.ErrorCode != "upstream_error" || h.Protocol != "" {
		t.Fatalf("unsafe connection metadata: %+v", h)
	}
	lifecycleWait(t, d.ctx.Done())
	for _, code := range []string{"private-token", "authentication_failed", "timeout"} {
		err := safe(model.Err(code, "private-token Bearer secret"))
		want := "upstream_error"
		if code == "timeout" {
			want = code
		}
		requireCode(t, err, want)
		if strings.Contains(err.Error(), "private-token") || strings.Contains(err.Error(), "secret") {
			t.Fatal("raw upstream error leaked")
		}
	}
}
