package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/events"
	"github.com/dariopb/perch/pkg/model"
	"github.com/labstack/echo/v4"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type fakeAPI struct {
	API
	hosts     []model.Host
	catalog   model.Catalog
	session   model.Session
	chat      model.Chat
	command   model.Command
	err       error
	operation model.Operation
	hub       *events.Hub
	initial   []events.Event
	cursor    string
	closed    bool
}

func (f *fakeAPI) Hosts() []model.Host { return f.hosts }
func (f *fakeAPI) Register(_ context.Context, v model.HostInput) (model.Host, error) {
	return model.Host{ID: v.ID, Endpoint: v.Endpoint, HasCredential: v.Token != nil}, f.err
}
func (f *fakeAPI) UpdateHost(_ context.Context, id string, v model.HostInput) (model.Host, error) {
	return model.Host{ID: id, Endpoint: v.Endpoint}, f.err
}
func (f *fakeAPI) RemoveHost(context.Context, string) error                { return f.err }
func (f *fakeAPI) Connect(context.Context, string) error                   { return f.err }
func (f *fakeAPI) Disconnect(context.Context, string) error                { return f.err }
func (f *fakeAPI) Sessions(context.Context, string) (model.Catalog, error) { return f.catalog, f.err }
func (f *fakeAPI) Session(context.Context, string, string) (model.Session, error) {
	return f.session, f.err
}
func (f *fakeAPI) Chat(context.Context, string, string, string) (model.Chat, error) {
	return f.chat, f.err
}
func (f *fakeAPI) Execute(_ context.Context, v model.Command) (model.Operation, error) {
	f.command = v
	return model.Operation{ID: "op", Kind: v.Kind, HostID: v.HostID, Session: v.Session, Chat: v.Chat, Target: v.Target, State: "pending"}, f.err
}
func (f *fakeAPI) Operation(p, id string) (model.Operation, error) {
	if id != f.operation.ID || p != f.operation.Principal {
		return model.Operation{}, model.Err("not_found", "")
	}
	return f.operation, f.err
}
func (f *fakeAPI) Resolve(context.Context, string, model.ResolveConfig) (*ahptypes.ResolveSessionConfigResult, error) {
	return &ahptypes.ResolveSessionConfigResult{}, f.err
}
func (f *fakeAPI) Completions(context.Context, string, string, string, model.Completion) (*ahptypes.CompletionsResult, error) {
	return &ahptypes.CompletionsResult{}, f.err
}
func (f *fakeAPI) Subscribe(cursor string, filter events.Filter) *events.Subscription {
	f.cursor = cursor
	initial := []events.Event{}
	for _, e := range f.initial {
		if filter(e) {
			initial = append(initial, e)
		}
	}
	return f.hub.Subscribe(cursor, filter, jsonBytes(initial))
}
func newFake() *fakeAPI {
	sh := model.Handle("ahp-session:/s")
	ch := model.Handle("ahp-chat:/independent")
	return &fakeAPI{hosts: []model.Host{{ID: "h", Status: "connected"}}, catalog: model.Catalog{HostID: "h", Sessions: []model.SessionSummary{{Handle: sh, Title: "Allowed"}}}, session: model.Session{HostID: "h", Handle: sh, Chats: []model.ChatSummary{{Handle: ch}}, DefaultChat: ch}, chat: model.Chat{HostID: "h", Session: sh, Handle: ch}, hub: events.New(8)}
}
func mountTest(t *testing.T, f *fakeAPI, opts Options) *echo.Echo {
	t.Helper()
	e := echo.New()
	if err := RegisterAPI(e.Group("/mount"), f, opts); err != nil {
		t.Fatal(err)
	}
	return e
}
func request(e *echo.Echo, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	e.ServeHTTP(w, r)
	return w
}

var bearer = map[string]string{"Authorization": "Bearer bootstrap-secret"}

func requireStatus(t *testing.T, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status=%d wanted=%d body=%s", w.Code, status, w.Body)
	}
}
func TestAuthenticationCookieCSRFAndLogout(t *testing.T) {
	e := mountTest(t, newFake(), Options{Token: "bootstrap-secret"})
	requireStatus(t, request(e, "GET", "/mount/api/v1/hosts?token=bootstrap-secret", "", nil), 401)
	requireStatus(t, request(e, "GET", "/mount/api/v1/hosts", "", bearer), 200)
	requireStatus(t, request(e, "POST", "/mount/api/v1/login", `{"token":"bootstrap-secret"}`, nil), 403)
	requireStatus(t, request(e, "POST", "/mount/api/v1/login", `{"token":"bootstrap-secret"}`, map[string]string{"Origin": "http://evil.test"}), 403)
	login := request(e, "POST", "/mount/api/v1/login", `{"token":"bootstrap-secret"}`, map[string]string{"Origin": "http://localhost"})
	requireStatus(t, login, 200)
	cookies := login.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatal(cookies)
	}
	cookie := cookies[0]
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/mount/" || cookie.Value == "bootstrap-secret" {
		t.Fatalf("unsafe cookie %+v", cookie)
	}
	var auth map[string]string
	if err := json.Unmarshal(login.Body.Bytes(), &auth); err != nil {
		t.Fatal(err)
	}
	if auth["csrfToken"] == "" {
		t.Fatal("missing csrf")
	}
	h := map[string]string{"Cookie": cookie.Name + "=" + cookie.Value, "Origin": "http://localhost"}
	requireStatus(t, request(e, "POST", "/mount/api/v1/hosts/h/disconnect", "{}", h), 403)
	h["X-CSRF-Token"] = auth["csrfToken"]
	requireStatus(t, request(e, "POST", "/mount/api/v1/hosts/h/disconnect", "{}", h), 204)
	h["Origin"] = "http://evil.test"
	requireStatus(t, request(e, "POST", "/mount/api/v1/hosts/h/disconnect", "{}", h), 403)
	h["Origin"] = "http://localhost"
	requireStatus(t, request(e, "POST", "/mount/api/v1/logout", "{}", h), 204)
	requireStatus(t, request(e, "GET", "/mount/api/v1/hosts", "", h), 401)
}
func TestLoopbackGuard(t *testing.T) {
	e := mountTest(t, newFake(), Options{AllowUnauthenticated: true})
	requireStatus(t, request(e, "GET", "/mount/api/v1/hosts", "", nil), 200)
	requireStatus(t, request(e, "POST", "/mount/api/v1/hosts/h/connect", "{}", map[string]string{"Origin": "http://evil.test"}), 403)
	requireStatus(t, request(e, "POST", "/mount/api/v1/hosts/h/connect", "{}", map[string]string{"Origin": "null"}), 403)
	requireStatus(t, request(e, "POST", "/mount/api/v1/hosts/h/connect", "{}", nil), 204)
	r := httptest.NewRequest("GET", "http://rebind.attacker/mount/api/v1/hosts", nil)
	w := httptest.NewRecorder()
	e.ServeHTTP(w, r)
	requireStatus(t, w, 401)
	auth := request(e, "GET", "/mount/api/v1/auth", "", nil)
	requireStatus(t, auth, 200)
	if len(auth.Result().Cookies()) != 1 {
		t.Fatal("missing loopback browser cookie")
	}
}
func TestStrictJSONAndSafeErrors(t *testing.T) {
	f := newFake()
	e := mountTest(t, f, Options{Token: "bootstrap-secret", MaxBodyBytes: 128})
	for _, body := range []string{`{"id":"h","endpoint":"ws://localhost","surprise":1}`, `null`, `[]`, `{} {}`, `{"id":3}`, `{"id":"h","endpoint":`} {
		requireStatus(t, request(e, "POST", "/mount/api/v1/hosts", body, bearer), 400)
	}
	requireStatus(t, request(e, "POST", "/mount/api/v1/hosts", `{"id":"h","label":"`+strings.Repeat("x", 150)+`"}`, bearer), 413)
	requireStatus(t, request(e, "POST", "/mount/api/v1/hosts", `{"id":"h","endpoint":"ws://localhost","token":"upstream-secret"}`, bearer), 201)
	w := request(e, "GET", "/mount/api/v1/hosts", "", bearer)
	if strings.Contains(w.Body.String(), "secret") {
		t.Fatal(w.Body)
	}
	for code, status := range map[string]int{"invalid_request": 400, "not_found": 404, "conflict": 409, "unsupported": 422, "limit_exceeded": 429, "upstream_error": 502, "host_unavailable": 503, "timeout": 504} {
		f.err = model.Err(code, "secret https://user:password@host?token=sensitive")
		w := request(e, "GET", "/mount/api/v1/hosts/h/sessions", "", bearer)
		requireStatus(t, w, status)
		if strings.Contains(w.Body.String(), "sensitive") {
			t.Fatal(w.Body)
		}
	}
	f.err = errors.New("raw-upstream-secret")
	w = request(e, "GET", "/mount/api/v1/hosts/h/sessions", "", bearer)
	requireStatus(t, w, 500)
	if strings.Contains(w.Body.String(), "raw-upstream-secret") {
		t.Fatal(w.Body)
	}
}
func TestFaviconAtRootAndPrefix(t *testing.T) {
	for _, base := range []string{"", "/ui"} {
		t.Run("mount="+base, func(t *testing.T) {
			e := echo.New()
			if err := RegisterAPI(e.Group(base), &fakeAPI{}, Options{Token: "test-token"}); err != nil {
				t.Fatal(err)
			}
			icon := base + "/assets/perch.png"
			shell := request(e, "GET", base+"/", "", nil)
			requireStatus(t, shell, http.StatusOK)
			if !strings.Contains(shell.Body.String(), `<link rel="icon" type="image/png" href="`+icon+`">`) {
				t.Fatal("shell does not link to the mount-relative favicon")
			}
			if !strings.Contains(shell.Body.String(), `<img class="login-logo" src="`+icon+`"`) {
				t.Fatal("login page does not use the mount-relative Perch logo")
			}
			res := request(e, "GET", icon, "", nil)
			requireStatus(t, res, http.StatusOK)
			if got := res.Header().Get("Content-Type"); got != "image/png" {
				t.Fatalf("favicon content type = %q", got)
			}
			alias := request(e, "GET", base+"/favicon.ico", "", nil)
			requireStatus(t, alias, http.StatusOK)
			if alias.Header().Get("Content-Type") != "image/png" || !bytes.Equal(alias.Body.Bytes(), res.Body.Bytes()) {
				t.Fatal("favicon alias does not serve the embedded PNG")
			}
			if _, err := png.Decode(res.Body); err != nil {
				t.Fatalf("favicon is not a valid PNG: %v", err)
			}
		})
	}
}

func TestHeadersBasePathAndAssets(t *testing.T) {
	e := mountTest(t, newFake(), Options{Token: "bootstrap-secret"})
	for _, path := range []string{"/mount", "/mount/", "/mount/assets/css/app.css", "/mount/assets/js/app.js", "/mount/api/v1/hosts", "/mount/healthz", "/mount/readyz"} {
		w := request(e, "GET", path, "", bearer)
		requireStatus(t, w, 200)
		if w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") || w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("headers: %v", w.Header())
		}
		if path == "/mount" && !strings.Contains(w.Body.String(), "/mount/assets/") {
			t.Fatal("base path absent")
		}
	}
	requireStatus(t, request(e, "GET", "/mount/assets/../templates/shell.html", "", nil), 404)
}
func TestCommandRoutes(t *testing.T) {
	f := newFake()
	e := mountTest(t, f, Options{Token: "bootstrap-secret"})
	sp := "/mount/api/v1/hosts/h/sessions/" + f.session.Handle
	cp := sp + "/chats/" + f.chat.Handle
	for _, tc := range []struct{ method, path, kind, body, target string }{
		{"POST", "/mount/api/v1/hosts/h/sessions", "session.create", `{"title":"New"}`, ""},
		{"PATCH", sp, "session.patch", `{"title":"Renamed"}`, ""}, {"DELETE", sp, "session.dispose", "", ""},
		{"POST", cp + "/messages", "chat.message", `{"text":"hello","mode":"send"}`, ""},
		{"POST", cp + "/turns/turn-id/cancel", "turn.cancel", "{}", "turn-id"}, {"POST", cp + "/turns/turn-id/resume", "turn.resume", "{}", "turn-id"},
		{"POST", cp + "/tools/tool-id/confirmation", "tool.confirm", `{"approved":true,"turnId":"turn-id"}`, "tool-id"},
		{"POST", cp + "/tools/tool-id/confirmation", "tool.confirm", `{"approved":true,"turnId":"turn-id","selectedOptionId":"always"}`, "tool-id"},
		{"POST", cp + "/inputs/request-id/answers", "input.submit", `{"answers":{}}`, "request-id"},
		{"DELETE", cp + "/queue/message-id", "queue.remove", "", "message-id"}, {"PUT", cp + "/queue/order", "queue.order", `{"order":["message-id"]}`, ""},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			h := map[string]string{"Authorization": "Bearer bootstrap-secret", "Idempotency-Key": "private-key"}
			w := request(e, tc.method, tc.path, tc.body, h)
			requireStatus(t, w, 202)
			c := f.command
			if c.Kind != tc.kind || c.Target != tc.target || c.Principal != "operator" || c.IdempotencyKey != "private-key" || c.HostID != "h" {
				t.Fatalf("command %+v", c)
			}
			if tc.kind == "tool.confirm" {
				var got, want map[string]any
				_ = json.Unmarshal(c.Body, &got)
				_ = json.Unmarshal([]byte(tc.body), &want)
				if got["selectedOptionId"] != want["selectedOptionId"] {
					t.Fatalf("confirmation selection lost: %s", c.Body)
				}
			}
		})
	}
	requireStatus(t, request(e, "GET", "/mount/api/v1/hosts/h/sessions/not-a-handle", "", bearer), 400)
	requireStatus(t, request(e, "POST", "/mount/api/v1/hosts/h/session-config/resolve", "{}", bearer), 200)
	requireStatus(t, request(e, "POST", cp+"/completions", `{"text":"x","offset":1}`, bearer), 200)
}

type policy func(Resource) bool

func (p policy) Authorize(_ context.Context, _ string, r Resource) error {
	if p(r) {
		return nil
	}
	return errors.New("denial-secret")
}
func TestSnapshotAuthorization(t *testing.T) {
	f := newFake()
	deny := model.Handle("ahp-session:/denied")
	f.hosts = append(f.hosts, model.Host{ID: "denied"})
	f.catalog.Sessions = append(f.catalog.Sessions, model.SessionSummary{Handle: deny, Title: "denial-secret"})
	f.session.Chats = append(f.session.Chats, model.ChatSummary{Handle: "denied", Title: "denial-secret"})
	auth := policy(func(r Resource) bool { return r.HostID != "denied" && r.Session != deny && r.Chat != "denied" })
	e := mountTest(t, f, Options{Token: "bootstrap-secret", Authorizer: auth})
	for _, path := range []string{"/mount/api/v1/hosts", "/mount/api/v1/hosts/h/sessions", "/mount/api/v1/hosts/h/sessions/" + f.session.Handle} {
		w := request(e, "GET", path, "", bearer)
		requireStatus(t, w, 200)
		if strings.Contains(w.Body.String(), "denial-secret") || strings.Contains(w.Body.String(), `"id":"denied"`) {
			t.Fatal(w.Body)
		}
	}
	requireStatus(t, request(e, "GET", "/mount/api/v1/hosts/h/sessions/"+deny, "", bearer), 403)
	f.operation = model.Operation{ID: "op", Principal: "operator", HostID: "denied"}
	requireStatus(t, request(e, "GET", "/mount/api/v1/operations/op", "", bearer), 403)
}
func TestTelemetryRedaction(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	defer tp.Shutdown(context.Background())
	var logs bytes.Buffer
	f := newFake()
	e := mountTest(t, f, Options{Token: "bootstrap-secret", Logger: slog.New(slog.NewJSONHandler(&logs, nil)), TracerProvider: tp})
	sp := "/mount/api/v1/hosts/h/sessions/" + f.session.Handle
	for _, tc := range []struct{ method, path, body string }{{"GET", "/mount/api/v1/hosts?sentinel=query-secret", ""}, {"POST", "/mount/api/v1/hosts", `{"id":"h","endpoint":"ws://localhost","token":"body-secret"}`}, {"PATCH", sp, `{"title":"prompt-secret"}`}, {"PUT", "/mount/api/v1/hosts/h", `{"endpoint":"ws://localhost"}`}, {"DELETE", sp, ""}} {
		request(e, tc.method, tc.path, tc.body, bearer)
	}
	spans := exporter.GetSpans()
	if len(spans) != 5 {
		t.Fatalf("spans=%d", len(spans))
	}
	for _, span := range spans {
		if !strings.Contains(span.Name, "/mount/api/v1/") {
			t.Fatal(span.Name)
		}
		data := fmt.Sprint(span.Name, span.Attributes, span.Events)
		for _, secret := range []string{"query-secret", "body-secret", "prompt-secret", "bootstrap-secret", f.session.Handle} {
			if strings.Contains(data, secret) {
				t.Fatalf("trace leaked %s", secret)
			}
		}
	}
	for _, secret := range []string{"query-secret", "body-secret", "prompt-secret", "bootstrap-secret", f.session.Handle} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("logs leaked %s", secret)
		}
	}
}

// This recorder allows assertions only after the handler terminates. Flush
// notifications are synchronization points, not concurrent reads of its body.
type notifyingWriter struct {
	*httptest.ResponseRecorder
	flushed chan struct{}
}

func (w *notifyingWriter) Flush() {
	w.ResponseRecorder.Flush()
	select {
	case w.flushed <- struct{}{}:
	default:
	}
}
func waitFlush(t *testing.T, w *notifyingWriter) {
	t.Helper()
	select {
	case <-w.flushed:
	case <-time.After(time.Second):
		t.Fatal("stream did not flush")
	}
}
func TestSSEAuthorizedResetReplayHeartbeatAndCancellation(t *testing.T) {
	f := newFake()
	f.operation = model.Operation{ID: "op", Principal: "operator", HostID: "h"}
	allowed := events.Event{Kind: "host.updated", HostID: "h", Data: jsonBytes(model.Host{ID: "h"})}
	denied := events.Event{Kind: "host.updated", HostID: "denied", Data: jsonBytes(model.Host{ID: "denied", Label: "denial-secret"})}
	f.initial = []events.Event{allowed, denied, {Kind: "operation.updated", HostID: "h", Principal: "operator", Data: jsonBytes(f.operation)}}
	f.hub.Publish(allowed) // establish a replayable service revision before reset
	auth := policy(func(r Resource) bool { return r.HostID != "denied" })
	e := mountTest(t, f, Options{Token: "bootstrap-secret", Authorizer: auth, Heartbeat: 5 * time.Millisecond})
	run := func(cursor, query string) (string, string) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := httptest.NewRequest("GET", "http://localhost/mount/api/v1/events"+query, nil).WithContext(ctx)
		r.Header.Set("Authorization", "Bearer bootstrap-secret")
		r.Header.Set("Last-Event-ID", cursor)
		w := &notifyingWriter{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 32)}
		done := make(chan struct{})
		go func() { e.ServeHTTP(w, r); close(done) }()
		waitFlush(t, w)
		waitFlush(t, w)
		waitFlush(t, w)
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("stream did not cancel")
		}
		body := w.Body.String()
		if strings.Contains(body, "denial-secret") {
			t.Fatal(body)
		}
		if !strings.Contains(body, ": heartbeat") {
			t.Fatal("missing heartbeat")
		}
		if w.Header().Get("Content-Encoding") != "" || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Fatal(w.Header())
		}
		id := ""
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(line, "id: ") {
				id = strings.TrimPrefix(line, "id: ")
			}
		}
		return body, id
	}
	body, id := run("", "")
	if !strings.Contains(body, "event: reset") || !strings.Contains(body, `"id":"op"`) {
		t.Fatal(body)
	}
	if id == "" {
		t.Fatal("missing cursor")
	}
	f.hub.Publish(allowed)
	f.hub.Publish(denied)
	body, _ = run(id, "")
	if !strings.Contains(body, "event: host.updated") || strings.Contains(body, "event: reset") {
		t.Fatal(body)
	}
	body, _ = run(id, "?host=h")
	if !strings.Contains(body, "event: reset") {
		t.Fatal("scope change did not reset")
	}
	if f.closed {
		t.Fatal("HTTP owns service shutdown")
	}
}
func TestSessionExpirationAndCursorBinding(t *testing.T) {
	store := newSessions(time.Hour)
	id, _, ok := store.create("p")
	if !ok {
		t.Fatal("create")
	}
	store.mu.Lock()
	v := store.items[id]
	v.expires = time.Now().Add(-time.Second)
	store.items[id] = v
	store.mu.Unlock()
	if _, ok := store.get(id); ok {
		t.Fatal("expired session authenticated")
	}
	s := &server{cursorKey: randomID()}
	f := eventScope{host: "h"}
	cursor := s.browserCursor("p", f, "epoch:42")
	if s.serviceCursor("p", f, cursor) != "epoch:42" || s.serviceCursor("other", f, cursor) != "" || s.serviceCursor("p", eventScope{}, cursor) != "" {
		t.Fatal("cursor not scoped")
	}
}
func TestRegisterValidation(t *testing.T) {
	if err := RegisterAPI(echo.New().Group(""), newFake(), Options{}); err == nil {
		t.Fatal("implicit unauthenticated")
	}
	if err := Register(nil, nil, Options{}); err == nil {
		t.Fatal("nil accepted")
	}
}
