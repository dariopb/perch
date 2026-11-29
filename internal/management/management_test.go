package management

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/dariopb/zot-ahp/internal/bridge"
)

type fakeBackend struct {
	sessions    []bridge.ManagedSession
	byID        map[string]bridge.ManagedSession
	connections int
	stops       []string
	calls       int
}

func (b *fakeBackend) ManagementSessions() []bridge.ManagedSession {
	b.calls++
	return b.sessions
}
func (b *fakeBackend) ManagementSession(id string) (bridge.ManagedSession, bool) {
	b.calls++
	s, ok := b.byID[id]
	return s, ok
}
func (b *fakeBackend) StopManagementSession(id string) bool {
	b.calls++
	b.stops = append(b.stops, id)
	if _, ok := b.byID[id]; !ok {
		return false
	}
	delete(b.byID, id)
	return true
}
func (b *fakeBackend) ManagementConnections() int {
	b.calls++
	return b.connections
}

func fixture(t *testing.T) *fakeBackend {
	t.Helper()
	var managed, external bridge.ManagedSession
	for _, item := range []struct {
		out  *bridge.ManagedSession
		data string
	}{
		{&managed, `{"id":"owned","resource":"session:owned","title":"Owned session","cwd":"/work","managed":true,"starting":false,"connected":true,"createdAt":"2026-01-01T00:00:00Z","modifiedAt":"2026-01-02T00:00:00Z","connections":{"ahp":2,"tui":null}}`},
		{&external, `{"id":"external","title":"External session","managed":false,"connected":true,"endpoint":"ws://localhost:1234","conversationId":"conversation-1","attachCommand":"zot attach","connections":{"ahp":1,"tui":3}}`},
	} {
		if err := json.Unmarshal([]byte(item.data), item.out); err != nil {
			t.Fatal(err)
		}
	}
	return &fakeBackend{
		sessions:    []bridge.ManagedSession{managed, external},
		byID:        map[string]bridge.ManagedSession{"owned": managed, "external": external},
		connections: 3,
	}
}

func noWebSocket(t *testing.T) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("API request delegated to WebSocket handler")
	})
}

func request(h http.Handler, method, target string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, nil)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func checkAPIResponse(t *testing.T, w *httptest.ResponseRecorder, code int) {
	t.Helper()
	if w.Code != code {
		t.Fatalf("status = %d, want %d; body: %s", w.Code, code, w.Body.String())
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}
	for name := range w.Header() {
		if strings.HasPrefix(strings.ToLower(name), "access-control-") {
			t.Errorf("unexpected CORS header %s", name)
		}
	}
	if code == http.StatusNoContent {
		if w.Body.Len() != 0 {
			t.Errorf("204 body = %q", w.Body.String())
		}
		return
	}
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		t.Errorf("Content-Type = %q", w.Header().Get("Content-Type"))
	}
	if !json.Valid(w.Body.Bytes()) {
		t.Errorf("invalid JSON: %s", w.Body.String())
	}
}

func TestAuthentication(t *testing.T) {
	for _, tc := range []struct {
		name, token, query string
		headers            map[string]string
		code               int
	}{
		{name: "missing", token: "secret", code: 401},
		{name: "wrong bearer", token: "secret", headers: map[string]string{"Authorization": "Bearer wrong"}, code: 401},
		{name: "bearer", token: "secret", headers: map[string]string{"Authorization": "Bearer secret"}, code: 200},
		{name: "case insensitive scheme", token: "secret", headers: map[string]string{"Authorization": "bearer secret"}, code: 200},
		{name: "token case sensitive", token: "secret", headers: map[string]string{"Authorization": "Bearer SECRET"}, code: 401},
		{name: "basic rejected", token: "secret", headers: map[string]string{"Authorization": "Basic secret"}, code: 401},
		{name: "empty bearer", token: "secret", headers: map[string]string{"Authorization": "Bearer"}, code: 401},
		{name: "extra bearer fields", token: "secret", headers: map[string]string{"Authorization": "Bearer secret extra"}, code: 401},
		{name: "tkn", token: "secret", query: "?tkn=secret", code: 200},
		{name: "token", token: "secret", query: "?token=secret", code: 200},
		{name: "empty tkn fallback", token: "secret", query: "?tkn=&token=secret", code: 200},
		{name: "wrong tkn", token: "secret", query: "?tkn=wrong", code: 401},
		{name: "header precedence", token: "secret", query: "?tkn=secret", headers: map[string]string{"Authorization": "Bearer wrong"}, code: 401},
		{name: "tkn precedence", token: "secret", query: "?tkn=wrong&token=secret", code: 401},
		{name: "escaped query", token: "a+b/c", query: "?token=a%2Bb%2Fc", code: 200},
		{name: "no token no origin", code: 200},
		{name: "no token with origin", headers: map[string]string{"Origin": "https://evil.example"}, code: 403},
		{name: "no token null origin", headers: map[string]string{"Origin": "null"}, code: 403},
		{name: "no token empty origin", headers: map[string]string{"Origin": ""}, code: 403},
		{name: "authenticated origin", token: "secret", query: "?tkn=secret", headers: map[string]string{"Origin": "https://example.com"}, code: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := fixture(t)
			w := request(New(b, noWebSocket(t), tc.token), http.MethodGet, "/api"+tc.query, tc.headers)
			checkAPIResponse(t, w, tc.code)
			if tc.code != 200 && b.calls != 0 {
				t.Errorf("unauthorized request made %d backend calls", b.calls)
			}
		})
	}
}

func TestStatus(t *testing.T) {
	for _, path := range []string{"/api", "/api/"} {
		t.Run(path, func(t *testing.T) {
			w := request(New(fixture(t), noWebSocket(t), ""), http.MethodGet, path, nil)
			checkAPIResponse(t, w, 200)
			var got any
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			want := map[string]any{"sessions": float64(2), "connections": map[string]any{"ahp": float64(3), "tui": nil}}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("status = %#v, want %#v", got, want)
			}
		})
	}
}

func TestListAndDetail(t *testing.T) {
	b := fixture(t)
	h := New(b, noWebSocket(t), "")
	w := request(h, http.MethodGet, "/api/sessions", nil)
	checkAPIResponse(t, w, 200)
	var list struct {
		Sessions []bridge.ManagedSession `json:"sessions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(list.Sessions, b.sessions) {
		t.Errorf("list = %#v, want %#v", list.Sessions, b.sessions)
	}
	for id, want := range b.byID {
		w = request(h, http.MethodGet, "/api/sessions/"+id, nil)
		checkAPIResponse(t, w, 200)
		var got bridge.ManagedSession
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("detail = %#v, want %#v", got, want)
		}
		var fields map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &fields); err != nil {
			t.Fatal(err)
		}
		connections := fields["connections"].(map[string]any)
		if id == "owned" {
			if tui, ok := connections["tui"]; !ok || tui != nil {
				t.Errorf("unavailable tui must be null: %#v", connections)
			}
			for _, key := range []string{"endpoint", "conversationId", "attachCommand"} {
				if _, ok := fields[key]; ok {
					t.Errorf("empty optional field %q not omitted", key)
				}
			}
		} else if connections["tui"] != float64(3) || fields["endpoint"] != "ws://localhost:1234" || fields["conversationId"] != "conversation-1" || fields["attachCommand"] != "zot attach" {
			t.Errorf("external detail fields = %#v", fields)
		}
	}
	checkAPIResponse(t, request(h, http.MethodGet, "/api/sessions/missing", nil), 404)
}

func TestEmptyList(t *testing.T) {
	w := request(New(&fakeBackend{}, noWebSocket(t), ""), http.MethodGet, "/api/sessions", nil)
	checkAPIResponse(t, w, 200)
	if strings.TrimSpace(w.Body.String()) != `{"sessions":[]}` {
		t.Errorf("empty list = %s", w.Body.String())
	}
}

func TestStop(t *testing.T) {
	for _, method := range []string{http.MethodDelete, http.MethodPost} {
		for _, id := range []string{"owned", "external", "missing"} {
			t.Run(method+"/"+id, func(t *testing.T) {
				b := fixture(t)
				h := New(b, noWebSocket(t), "")
				path := "/api/sessions/" + id
				if method == http.MethodPost {
					path += "/stop"
				}
				code := 204
				if id == "missing" {
					code = 404
				}
				checkAPIResponse(t, request(h, method, path, nil), code)
				if !reflect.DeepEqual(b.stops, []string{id}) || b.calls != 1 {
					t.Errorf("stop calls = %v, total calls = %d", b.stops, b.calls)
				}
				checkAPIResponse(t, request(h, method, path, nil), 404)
				checkAPIResponse(t, request(h, http.MethodGet, "/api/sessions/"+id, nil), 404)
			})
		}
	}
}

func TestUnknownAndMethodErrors(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		code         int
	}{
		{"GET", "/api/unknown", 404},
		{"GET", "/api/sessions/owned/extra", 404},
		{"POST", "/api/unknown", 404},
		{"POST", "/api", 405},
		{"DELETE", "/api/sessions", 405},
		{"POST", "/api/sessions/owned", 405},
		{"GET", "/api/sessions/owned/stop", 405},
		{"OPTIONS", "/api/sessions", 405},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			b := fixture(t)
			h := New(b, noWebSocket(t), "secret")
			checkAPIResponse(t, request(h, tc.method, tc.path, nil), 401)
			w := request(h, tc.method, tc.path+"?token=secret", nil)
			checkAPIResponse(t, w, tc.code)
			if b.calls != 0 {
				t.Errorf("error request called backend %d times", b.calls)
			}
		})
	}
}

func TestWebSocketDelegation(t *testing.T) {
	for _, path := range []string{"/ahp-bridge", "/ahp-bridge?tkn=secret", "/ahp-bridge?token=wrong"} {
		t.Run(path, func(t *testing.T) {
			b := fixture(t)
			r := httptest.NewRequest(http.MethodGet, path, strings.NewReader("original body"))
			r.Header.Set("Origin", "https://example.com")
			r.Header.Set("Upgrade", "websocket")
			w := httptest.NewRecorder()
			calls := 0
			ws := http.HandlerFunc(func(gotW http.ResponseWriter, gotR *http.Request) {
				calls++
				if gotR != r {
					t.Error("request replaced during delegation")
				}
				gotW.Header().Set("X-Websocket", "delegated")
				gotW.WriteHeader(http.StatusSwitchingProtocols)
			})
			New(b, ws, "secret").ServeHTTP(w, r)
			if calls != 1 || b.calls != 0 || w.Code != 101 || w.Header().Get("X-Websocket") != "delegated" {
				t.Errorf("delegation: ws calls=%d backend calls=%d status=%d headers=%v", calls, b.calls, w.Code, w.Header())
			}
			if w.Header().Get("Cache-Control") != "" {
				t.Error("API cache policy applied to WebSocket request")
			}
		})
	}
}
