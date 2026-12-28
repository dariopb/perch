package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// A shared sink keeps records safe even when operation workers log concurrently.
// Handle invokes the optional reentrancy probe without holding the sink lock.
type instrumentationLogSink struct {
	mu      sync.Mutex
	records []slog.Record
	probe   func()
}
type instrumentationHandler struct {
	sink  *instrumentationLogSink
	attrs []slog.Attr
	group string
}

func (h instrumentationHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h instrumentationHandler) Handle(_ context.Context, r slog.Record) error {
	copy := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	copy.AddAttrs(h.attrs...)
	r.Attrs(func(a slog.Attr) bool {
		if h.group != "" {
			a = slog.Group(h.group, a)
		}
		copy.AddAttrs(a)
		return true
	})
	h.sink.mu.Lock()
	h.sink.records = append(h.sink.records, copy)
	probe := h.sink.probe
	h.sink.mu.Unlock()
	if probe != nil {
		probe()
	}
	return nil
}
func (h instrumentationHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.attrs = append(append([]slog.Attr(nil), h.attrs...), attrs...)
	return h
}
func (h instrumentationHandler) WithGroup(name string) slog.Handler { h.group = name; return h }
func (l *instrumentationLogSink) snapshot() []slog.Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]slog.Record(nil), l.records...)
}

type instrumentationFixture struct {
	s        *Service
	b        *fakeBackend
	logs     *instrumentationLogSink
	exporter *tracetest.InMemoryExporter
	tp       *sdktrace.TracerProvider
}

func newInstrumentationFixture(t *testing.T, ids ...string) *instrumentationFixture {
	t.Helper()
	f := &instrumentationFixture{b: newFakeBackend(), logs: &instrumentationLogSink{}, exporter: tracetest.NewInMemoryExporter()}
	f.tp = sdktrace.NewTracerProvider(sdktrace.WithSyncer(f.exporter))
	var err error
	f.s, err = New(Options{Backend: f.b, Logger: slog.New(instrumentationHandler{sink: f.logs}), TracerProvider: f.tp, RequestTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.s.Shutdown(context.Background()); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
		if err := f.tp.Shutdown(context.Background()); err != nil {
			t.Errorf("tracer Shutdown: %v", err)
		}
	})
	for _, id := range ids {
		f.b.seed(id, "private-title-SENTINEL")
		disabled := false
		if _, err := f.s.Register(context.Background(), model.HostInput{ID: id, Endpoint: "wss://example/ahp?token=private-token-SENTINEL", Enabled: &disabled}); err != nil {
			t.Fatal(err)
		}
		if err := f.s.Connect(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	return f
}
func (f *instrumentationFixture) emit(t *testing.T, host, kind, uri string, generation, revision uint64, state any) {
	t.Helper()
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	f.b.emit(host, Update{Kind: kind, URI: uri, Generation: generation, Revision: revision, State: raw})
}
func instrumentationHash(id string) string {
	// Resource telemetry hashes the public handle; turn/tool/item IDs are
	// hashed directly. Do not use the production observedID helper as an oracle.
	if strings.HasPrefix(id, "ahp-session:/") || strings.HasPrefix(id, "ahp-chat:/") {
		id = model.Handle(id)
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:16])
}
func instrumentationSpanAttrs(span tracetest.SpanStub) map[string]string {
	out := map[string]string{}
	for _, a := range span.Attributes {
		out[string(a.Key)] = a.Value.Emit()
	}
	return out
}
func instrumentationLogAttrs(r slog.Record) map[string]string {
	out := map[string]string{}
	r.Attrs(func(a slog.Attr) bool { out[a.Key] = a.Value.Resolve().String(); return true })
	return out
}
func instrumentationMatches(got, want map[string]string) bool {
	for key, value := range want {
		if got[key] != value {
			return false
		}
	}
	return true
}

// Match only the event under test: setup and future instrumentation may add
// unrelated spans. Routine snapshot replacements are trace-only; other events
// require a log tied to this particular event span.
func (f *instrumentationFixture) requireEvent(t *testing.T, name string, attrs map[string]string) tracetest.SpanStub {
	t.Helper()
	for _, span := range f.exporter.GetSpans() {
		if span.Name != name || !instrumentationMatches(instrumentationSpanAttrs(span), attrs) {
			continue
		}
		if name == "state.snapshot_replaced" {
			for _, record := range f.logs.snapshot() {
				if record.Message == name {
					t.Fatal("routine snapshot replacement must not be logged, even at debug level")
				}
			}
			return span
		}
		for _, record := range f.logs.snapshot() {
			fields := instrumentationLogAttrs(record)
			if record.Message == name && instrumentationMatches(fields, attrs) && fields["trace_id"] == span.SpanContext.TraceID().String() && fields["span_id"] == span.SpanContext.SpanID().String() {
				return span
			}
		}
		t.Fatalf("span %s has no matching correlated log: %v", name, attrs)
	}
	t.Fatalf("missing event %s with %v; spans: %v", name, attrs, f.exporter.GetSpans())
	return tracetest.SpanStub{}
}
func (f *instrumentationFixture) requireNoNewTelemetry(t *testing.T, spans, logs int) {
	t.Helper()
	if got := len(f.exporter.GetSpans()); got != spans {
		t.Errorf("span flood: got %d, want unchanged %d", got, spans)
	}
	if got := len(f.logs.snapshot()); got != logs {
		t.Errorf("log flood: got %d, want unchanged %d", got, logs)
	}
}
func (f *instrumentationFixture) requireNoEvent(t *testing.T, name string, attrs map[string]string) {
	t.Helper()
	for _, span := range f.exporter.GetSpans() {
		if span.Name == name && instrumentationMatches(instrumentationSpanAttrs(span), attrs) {
			t.Errorf("unexpected span %s: %v", name, attrs)
		}
	}
	for _, record := range f.logs.snapshot() {
		if record.Message == name && instrumentationMatches(instrumentationLogAttrs(record), attrs) {
			t.Errorf("unexpected log %s: %v", name, attrs)
		}
	}
}
func (f *instrumentationFixture) requireNoSecrets(t *testing.T) {
	t.Helper()
	// Public handles encode URIs; they must not be logged verbatim either.
	for _, forbidden := range []string{"SENTINEL", model.Handle(instrumentationSessionURI), model.Handle(instrumentationChatURI)} {
		for _, span := range f.exporter.GetSpans() {
			if strings.Contains(fmt.Sprint(span), forbidden) {
				t.Errorf("secret in span: %v", span)
			}
		}
		for _, r := range f.logs.snapshot() {
			if strings.Contains(r.Message+fmt.Sprint(instrumentationLogAttrs(r)), forbidden) {
				t.Errorf("secret in log: %s %v", r.Message, instrumentationLogAttrs(r))
			}
		}
	}
}

const instrumentationSessionURI = "ahp-session:/private-session-SENTINEL"
const instrumentationChatURI = "ahp-chat:/private-chat-SENTINEL"

func TestAuthoritativeChatReplacementDoesNotEmitHistoricalLifecycle(t *testing.T) {
	f := newInstrumentationFixture(t, "one")
	f.emit(t, "one", "session", instrumentationSessionURI, 1, 1, instrumentationSession())
	var prior, restored ahptypes.ChatState
	if err := json.Unmarshal([]byte(`{"resource":"`+instrumentationChatURI+`","activeTurn":{"id":"old-turn","responseParts":[{"kind":"toolCall","toolCall":{"toolCallId":"old-tool","status":"running"}}]}}`), &prior); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"resource":"`+instrumentationChatURI+`","turns":[{"id":"old-turn","state":"complete","responseParts":[{"kind":"toolCall","toolCall":{"toolCallId":"old-tool","status":"completed","success":true}}]},{"id":"historical-turn","state":"complete","responseParts":[{"kind":"toolCall","toolCall":{"toolCallId":"historical-tool","status":"completed","success":true}}]}]}`), &restored); err != nil {
		t.Fatal(err)
	}
	f.emit(t, "one", "chat", instrumentationChatURI, 1, 1, &prior)
	start := len(f.logs.snapshot())
	raw, err := json.Marshal(restored)
	if err != nil {
		t.Fatal(err)
	}
	f.b.emit("one", Update{Kind: "chat", URI: instrumentationChatURI, Generation: 1, Revision: 2, State: raw, Snapshot: true})
	records := f.logs.snapshot()[start:]
	if len(records) != 0 {
		t.Fatalf("snapshot emitted routine or historical tool/turn logs: %v", records)
	}
	f.requireEvent(t, "state.snapshot_replaced", map[string]string{"host_id": "one", "resource_kind": "chat"})
	f.s.mu.Lock()
	cached := f.s.hosts["one"].chats[model.Handle(instrumentationChatURI)]
	f.s.mu.Unlock()
	if cached.ActiveTurn != nil || len(cached.Turns) != 2 {
		t.Fatal("snapshot did not atomically replace old active state")
	}
	restored.ActiveTurn = prior.ActiveTurn
	f.emit(t, "one", "chat", instrumentationChatURI, 1, 3, &restored)
	f.requireEvent(t, "chat.turn.started", map[string]string{"turn_id": instrumentationHash("old-turn")})
	f.requireNoSecrets(t)
}

func instrumentationSession() *ahptypes.SessionState {
	return &ahptypes.SessionState{
		Title: "private-title-SENTINEL", Lifecycle: ahptypes.SessionLifecycleReady, Status: ahptypes.SessionStatusIdle,
		Config:             &ahptypes.SessionConfigState{Values: map[string]json.RawMessage{"private-config-key-SENTINEL": json.RawMessage(`"private-config-value-SENTINEL"`)}},
		WorkingDirectories: []ahptypes.URI{"file:///private-directory-SENTINEL"},
		Chats:              []ahptypes.ChatSummary{{Resource: instrumentationChatURI, Title: "private-chat-title-SENTINEL"}},
	}
}
func instrumentationCatalog() []ahptypes.SessionSummary {
	return []ahptypes.SessionSummary{{Resource: instrumentationSessionURI, Title: "private-title-SENTINEL", Status: ahptypes.SessionStatusIdle}}
}
func (f *instrumentationFixture) seedProjections(t *testing.T, host string) {
	f.emit(t, host, "catalog", "", 1, 1, instrumentationCatalog())
	f.emit(t, host, "session", instrumentationSessionURI, 1, 1, instrumentationSession())
	f.emit(t, host, "chat", instrumentationChatURI, 1, 1, &ahptypes.ChatState{Resource: instrumentationChatURI})
}

func TestInstrumentationHostRegistrationAndStatus(t *testing.T) {
	f := newInstrumentationFixture(t, "one")
	f.requireEvent(t, "host.register", map[string]string{"host_id": "one"})
	f.requireNoEvent(t, "host.saved", map[string]string{"host_id": "one"})
	f.requireEvent(t, "host.status", map[string]string{"host_id": "one", "from": "disconnected", "to": "connecting"})
	f.requireEvent(t, "host.status", map[string]string{"host_id": "one", "from": "connecting", "to": "connected"})
	spans, logs := len(f.exporter.GetSpans()), len(f.logs.snapshot())
	for i := 0; i < 10; i++ {
		f.b.emit("one", Update{Kind: "connection", Generation: 1, Status: "connected", ErrorCode: "private-error-SENTINEL"})
	}
	f.requireNoNewTelemetry(t, spans, logs)
	disabled := false
	if _, err := f.s.UpdateHost(context.Background(), "one", model.HostInput{Endpoint: "wss://example/ahp", Label: "private-label-SENTINEL", Enabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	f.requireEvent(t, "host.saved", map[string]string{"host_id": "one"})
	if err := f.s.Disconnect(context.Background(), "one"); err != nil {
		t.Fatal(err)
	}
	f.requireEvent(t, "host.status", map[string]string{"host_id": "one", "from": "connected", "to": "disconnected"})
	f.requireNoSecrets(t)
}

func TestInstrumentationSessionLifecycleAndScopedIDs(t *testing.T) {
	f := newInstrumentationFixture(t, "one", "two")
	for _, host := range []string{"one", "two"} {
		f.seedProjections(t, host)
		scope := map[string]string{"host_id": host, "session_id": instrumentationHash(instrumentationSessionURI)}
		f.requireEvent(t, "session.added", scope)
		f.requireEvent(t, "session.ready", map[string]string{"host_id": host, "session_id": scope["session_id"], "from": "absent", "to": "ready"})
		f.requireEvent(t, "session.status", map[string]string{"host_id": host, "from": "absent", "to": "idle"})
		f.requireEvent(t, "session.config", map[string]string{"host_id": host, "from": "absent", "to": "configured"})
		state := instrumentationSession()
		state.Title = "changed-title-SENTINEL"
		state.Config.Values["private-config-key-SENTINEL"] = json.RawMessage(`"changed-config-SENTINEL"`)
		state.Status = ahptypes.SessionStatusInputNeeded
		f.emit(t, host, "session", instrumentationSessionURI, 1, 2, state)
		f.requireEvent(t, "session.title", scope)
		f.requireEvent(t, "session.config", map[string]string{"host_id": host, "from": "configured", "to": "configured"})
		f.requireEvent(t, "session.status", map[string]string{"host_id": host, "from": "idle", "to": "input-needed"})
		f.emit(t, host, "catalog", "", 1, 2, []ahptypes.SessionSummary{})
		f.requireEvent(t, "session.removed", scope)
	}
	f.requireNoSecrets(t)
}

func TestInstrumentationInvalidationAndSnapshotReplacement(t *testing.T) {
	f := newInstrumentationFixture(t, "one")
	f.seedProjections(t, "one")
	f.b.emit("one", Update{Kind: "invalidated", Generation: 1})
	f.requireEvent(t, "state.invalidated", map[string]string{"host_id": "one", "from": "current", "to": "stale", "sessions_count": "1", "chats_count": "1"})
	spans, logs := len(f.exporter.GetSpans()), len(f.logs.snapshot())
	f.b.emit("one", Update{Kind: "invalidated", Generation: 1})
	f.requireNoNewTelemetry(t, spans, logs)
	f.s.mu.Lock()
	h := f.s.hosts["one"]
	stale := h.catalog.Stale && h.sessions[model.Handle(instrumentationSessionURI)].Stale && h.chats[model.Handle(instrumentationChatURI)].Stale && len(h.fresh) == 0
	f.s.mu.Unlock()
	if !stale {
		t.Fatal("invalidation did not actually clear freshness and stale all snapshots")
	}
	f.seedProjections(t, "one")
	for _, kind := range []string{"catalog", "session", "chat"} {
		attrs := map[string]string{"host_id": "one", "resource_kind": kind}
		if kind != "catalog" {
			attrs["session_id"] = instrumentationHash(instrumentationSessionURI)
		}
		if kind == "chat" {
			attrs["chat_id"] = instrumentationHash(instrumentationChatURI)
		}
		f.requireEvent(t, "state.snapshot_replaced", attrs)
	}
	spans, logs = len(f.exporter.GetSpans()), len(f.logs.snapshot())
	f.seedProjections(t, "one")
	f.requireNoNewTelemetry(t, spans, logs)
	// A new generation invalidates the old projections even without an explicit
	// invalidated update, and its first snapshots are replacements, not adds.
	f.requireNoSecrets(t)
	f.exporter.Reset()
	f.b.emit("one", Update{Kind: "connection", Generation: 2, Status: "connected"})
	f.requireEvent(t, "state.invalidated", map[string]string{"host_id": "one", "from": "current", "to": "stale"})
	f.emit(t, "one", "session", instrumentationSessionURI, 2, 1, instrumentationSession())
	f.requireEvent(t, "state.snapshot_replaced", map[string]string{"host_id": "one", "resource_kind": "session"})
	f.requireNoSecrets(t)
}

func instrumentationActiveChat() *ahptypes.ChatState {
	partial, prompt := "private-partial-SENTINEL", "private-input-prompt-SENTINEL"
	return &ahptypes.ChatState{Resource: instrumentationChatURI, Title: "private-title-SENTINEL",
		ActiveTurn: &ahptypes.ActiveTurn{Id: "private-turn-SENTINEL", Message: ahptypes.Message{Text: "private-message-SENTINEL"}, ResponseParts: []ahptypes.ResponsePart{
			{Value: &ahptypes.MarkdownResponsePart{Kind: ahptypes.ResponsePartKindMarkdown, Id: "private-part-SENTINEL", Content: "private-text-SENTINEL"}},
			{Value: &ahptypes.ToolCallResponsePart{Kind: ahptypes.ResponsePartKindToolCall, ToolCall: ahptypes.ToolCallState{Value: &ahptypes.ToolCallStreamingState{ToolCallId: "private-tool-SENTINEL", ToolName: "private-tool-name-SENTINEL", DisplayName: "private-display-SENTINEL", Status: ahptypes.ToolCallStatusStreaming, PartialInput: &partial}}}},
			{Value: &ahptypes.InputRequestResponsePart{Kind: ahptypes.ResponsePartKindInputRequest, Request: ahptypes.ChatInputRequest{Id: "private-input-SENTINEL", Message: &prompt}}},
		}},
		QueuedMessages: []ahptypes.PendingMessage{{Id: "private-item-a-SENTINEL", Message: ahptypes.Message{Text: "private-queue-text-SENTINEL"}}, {Id: "private-item-b-SENTINEL", Message: ahptypes.Message{Text: "private-queue-text-SENTINEL"}}},
	}
}

func TestInstrumentationChatTransitionsAndContentDeltasDoNotFlood(t *testing.T) {
	f := newInstrumentationFixture(t, "one")
	f.seedProjections(t, "one")
	chat := instrumentationActiveChat()
	f.emit(t, "one", "chat", instrumentationChatURI, 1, 2, chat)
	scope := map[string]string{"host_id": "one", "session_id": instrumentationHash(instrumentationSessionURI), "chat_id": instrumentationHash(instrumentationChatURI), "turn_id": instrumentationHash(chat.ActiveTurn.Id)}
	f.requireEvent(t, "chat.turn.started", scope)
	f.requireEvent(t, "tool.status", map[string]string{"host_id": "one", "tool_id": instrumentationHash("private-tool-SENTINEL"), "from": "absent", "to": "streaming"})
	f.requireEvent(t, "input.requested", map[string]string{"host_id": "one", "input_id": instrumentationHash("private-input-SENTINEL"), "from": "absent", "to": "requested"})
	for _, item := range chat.QueuedMessages {
		f.requireEvent(t, "queue.item.added", map[string]string{"host_id": "one", "session_id": scope["session_id"], "chat_id": scope["chat_id"], "item_id": instrumentationHash(item.Id), "count": "2"})
	}
	spans, logs := len(f.exporter.GetSpans()), len(f.logs.snapshot())
	for i := 3; i <= 22; i++ {
		text := fmt.Sprintf("private-delta-%d-SENTINEL", i)
		chat.ActiveTurn.ResponseParts[0].Value.(*ahptypes.MarkdownResponsePart).Content = text
		chat.ActiveTurn.ResponseParts[1].Value.(*ahptypes.ToolCallResponsePart).ToolCall.Value.(*ahptypes.ToolCallStreamingState).PartialInput = &text
		chat.ActiveTurn.ResponseParts[2].Value.(*ahptypes.InputRequestResponsePart).Request.Answers = map[string]ahptypes.ChatInputAnswer{
			"private-question-SENTINEL": {Value: &ahptypes.ChatInputAnswered{State: ahptypes.ChatInputAnswerStateDraft, Value: ahptypes.ChatInputAnswerValue{Value: &ahptypes.ChatInputTextAnswerValue{Kind: ahptypes.ChatInputAnswerValueKindText, Value: text}}}},
		}
		chat.QueuedMessages[0].Message.Text = text
		f.emit(t, "one", "chat", instrumentationChatURI, 1, uint64(i), chat)
		// Exact repeats are also silent, despite revision bookkeeping.
		f.emit(t, "one", "chat", instrumentationChatURI, 1, uint64(i), chat)
	}
	f.requireNoNewTelemetry(t, spans, logs)
	f.s.mu.Lock()
	cached := f.s.hosts["one"].chats[model.Handle(instrumentationChatURI)]
	f.s.mu.Unlock()
	if cached.ActiveTurn == nil {
		t.Fatal("silent deltas lost the active turn")
	}
	parts := cached.ActiveTurn.ResponseParts
	partial := parts[1].Value.(*ahptypes.ToolCallResponsePart).ToolCall.Value.(*ahptypes.ToolCallStreamingState).PartialInput
	answer := parts[2].Value.(*ahptypes.InputRequestResponsePart).Request.Answers["private-question-SENTINEL"].Value.(*ahptypes.ChatInputAnswered).Value.Value.(*ahptypes.ChatInputTextAnswerValue).Value
	if parts[0].Value.(*ahptypes.MarkdownResponsePart).Content != "private-delta-22-SENTINEL" || partial == nil || *partial != "private-delta-22-SENTINEL" || answer != "private-delta-22-SENTINEL" || cached.Revision < 22 {
		t.Fatal("silent text/partial-input/answer deltas were ignored rather than committed")
	}
	chat.ActiveTurn.ResponseParts[1].Value.(*ahptypes.ToolCallResponsePart).ToolCall.Value = &ahptypes.ToolCallPendingConfirmationState{ToolCallId: "private-tool-SENTINEL", ToolName: "private-tool-name-SENTINEL", Status: ahptypes.ToolCallStatusPendingConfirmation}
	response := ahptypes.ChatInputResponseKindAccept
	chat.ActiveTurn.ResponseParts[2].Value.(*ahptypes.InputRequestResponsePart).Response = &response
	chat.QueuedMessages[0], chat.QueuedMessages[1] = chat.QueuedMessages[1], chat.QueuedMessages[0]
	f.emit(t, "one", "chat", instrumentationChatURI, 1, 23, chat)
	f.requireEvent(t, "tool.pending_confirmation", map[string]string{"host_id": "one", "tool_id": instrumentationHash("private-tool-SENTINEL"), "from": "streaming", "to": "pending-confirmation"})
	f.requireEvent(t, "input.completed", map[string]string{"host_id": "one", "input_id": instrumentationHash("private-input-SENTINEL"), "from": "requested", "to": "accept"})
	f.requireEvent(t, "queue.reordered", map[string]string{"host_id": "one", "chat_id": scope["chat_id"], "count": "2"})
	removed := chat.QueuedMessages[0].Id
	chat.QueuedMessages = chat.QueuedMessages[1:]
	f.emit(t, "one", "chat", instrumentationChatURI, 1, 24, chat)
	f.requireEvent(t, "queue.item.removed", map[string]string{"host_id": "one", "item_id": instrumentationHash(removed), "count": "1"})
	f.requireNoSecrets(t)
}

func TestInstrumentationChatTerminalStatuses(t *testing.T) {
	for _, tc := range []struct {
		state ahptypes.TurnState
		event string
	}{
		{ahptypes.TurnStateComplete, "chat.turn.completed"}, {ahptypes.TurnStateCancelled, "chat.turn.cancelled"}, {ahptypes.TurnStateError, "chat.turn.error"},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			f := newInstrumentationFixture(t, "one")
			f.emit(t, "one", "catalog", "", 1, 1, instrumentationCatalog())
			f.emit(t, "one", "session", instrumentationSessionURI, 1, 1, instrumentationSession())
			chat := instrumentationActiveChat()
			// Old history must not be reported as newly completed activity.
			chat.Turns = []ahptypes.Turn{{Id: "private-history-SENTINEL", State: ahptypes.TurnStateComplete}}
			f.emit(t, "one", "chat", instrumentationChatURI, 1, 2, chat)
			f.requireNoEvent(t, "chat.turn.completed", map[string]string{"host_id": "one", "turn_id": instrumentationHash("private-history-SENTINEL")})
			turn := chat.ActiveTurn
			chat.ActiveTurn = nil
			chat.Turns = append(chat.Turns, ahptypes.Turn{Id: turn.Id, State: tc.state, Message: turn.Message, ResponseParts: turn.ResponseParts})
			f.emit(t, "one", "chat", instrumentationChatURI, 1, 3, chat)
			f.requireEvent(t, tc.event, map[string]string{"host_id": "one", "session_id": instrumentationHash(instrumentationSessionURI), "chat_id": instrumentationHash(instrumentationChatURI), "turn_id": instrumentationHash(turn.Id), "to": string(tc.state)})
			spans, logs := len(f.exporter.GetSpans()), len(f.logs.snapshot())
			f.emit(t, "one", "chat", instrumentationChatURI, 1, 4, chat)
			f.requireNoNewTelemetry(t, spans, logs)
			f.requireNoSecrets(t)
		})
	}
}

func TestInstrumentationRetiredUpdatesAreIgnored(t *testing.T) {
	f := newInstrumentationFixture(t, "one")
	f.seedProjections(t, "one")
	f.b.mu.Lock()
	retired := f.b.callbacks["one"]
	f.b.mu.Unlock()
	f.b.emit("one", Update{Kind: "connection", Generation: 2, Status: "connected"})
	spans, logs := len(f.exporter.GetSpans()), len(f.logs.snapshot())
	f.emit(t, "one", "catalog", "", 1, 999, []ahptypes.SessionSummary{})
	f.emit(t, "one", "session", instrumentationSessionURI, 1, 999, &ahptypes.SessionState{Lifecycle: ahptypes.SessionLifecycleFailed})
	f.requireNoNewTelemetry(t, spans, logs)
	if err := f.s.RemoveHost(context.Background(), "one"); err != nil {
		t.Fatal(err)
	}
	disabled := false
	if _, err := f.s.Register(context.Background(), model.HostInput{ID: "one", Endpoint: "wss://replacement.example/ahp", Enabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Connect(context.Background(), "one"); err != nil {
		t.Fatal(err)
	}
	spans, logs = len(f.exporter.GetSpans()), len(f.logs.snapshot())
	raw, _ := json.Marshal(instrumentationSession())
	retired(Update{Kind: "session", URI: instrumentationSessionURI, Generation: 999, Revision: 999, State: raw})
	retired(Update{Kind: "invalidated", Generation: 999})
	f.requireNoNewTelemetry(t, spans, logs)
	f.s.mu.Lock()
	h := f.s.hosts["one"]
	untouched := h.host.Generation == 1 && len(h.sessions) == 0
	f.s.mu.Unlock()
	if !untouched {
		t.Fatal("retired callback modified replacement host")
	}
}

func TestInstrumentationLoggerCanReadHostsDuringHandle(t *testing.T) {
	f := newInstrumentationFixture(t, "one")
	var probing atomic.Bool
	var calls atomic.Int64
	var blocked atomic.Bool
	f.logs.mu.Lock()
	f.logs.probe = func() {
		if !probing.CompareAndSwap(false, true) {
			return
		} // Hosts must not recurse into the probe.
		defer probing.Store(false)
		done := make(chan struct{})
		go func() { _ = f.s.Hosts(); close(done) }()
		select {
		case <-done:
			calls.Add(1)
		case <-time.After(time.Second):
			blocked.Store(true)
		}
	}
	f.logs.mu.Unlock()
	f.seedProjections(t, "one")
	f.b.emit("one", Update{Kind: "invalidated", Generation: 1})
	f.seedProjections(t, "one")
	f.logs.mu.Lock()
	f.logs.probe = nil
	f.logs.mu.Unlock()
	if blocked.Load() {
		t.Fatal("logger Handle could not read Hosts: telemetry emitted under s.mu")
	}
	if calls.Load() == 0 {
		t.Fatal("reentrancy probe did not run")
	}
}

func TestInstrumentationCreateReadinessUsesCausalLinkNotParent(t *testing.T) {
	f := newInstrumentationFixture(t, "one", "two")
	ctx, cause := f.tp.Tracer("instrumentation-test").Start(context.Background(), "session.create.cause")
	cause.End()
	// Reserve a pending create without a polling worker: readiness is delivered
	// by the fake backend, making the causal context test fully deterministic.
	f.s.mu.Lock()
	epoch := f.s.hosts["one"].epoch
	f.s.operations["instrumentation-create"] = &operationEntry{
		op:    model.Operation{ID: "instrumentation-create", HostID: "one", Kind: "session.create", State: "pending", Generation: 1, Target: instrumentationSessionURI, Session: model.Handle(instrumentationSessionURI)},
		epoch: epoch, ctx: ctx,
	}
	f.s.mu.Unlock()
	// Remove the synthetic entry before Shutdown tries to settle real work.
	t.Cleanup(func() { f.s.mu.Lock(); delete(f.s.operations, "instrumentation-create"); f.s.mu.Unlock() })
	f.emit(t, "two", "session", instrumentationSessionURI, 1, 1, instrumentationSession())
	unrelated := f.requireEvent(t, "session.ready", map[string]string{"host_id": "two"})
	if len(unrelated.Links) != 0 {
		t.Fatal("pending create linked a different host's readiness")
	}
	f.emit(t, "one", "session", instrumentationSessionURI, 1, 1, instrumentationSession())
	ready := f.requireEvent(t, "session.ready", map[string]string{"host_id": "one", "session_id": instrumentationHash(instrumentationSessionURI)})
	if ready.Parent.IsValid() {
		t.Fatalf("transition is a child span, want root: %v", ready.Parent)
	}
	if ready.SpanContext.TraceID() == cause.SpanContext().TraceID() {
		t.Fatal("root transition reused cause trace")
	}
	if len(ready.Links) != 1 || !ready.Links[0].SpanContext.Equal(trace.SpanContextFromContext(ctx)) {
		t.Fatalf("causal links = %v, want create span %v", ready.Links, cause.SpanContext())
	}
	f.s.mu.Lock()
	isReady := f.s.operations["instrumentation-create"].ready
	f.s.mu.Unlock()
	if !isReady {
		t.Fatal("linked readiness update did not reach pending create")
	}
}
