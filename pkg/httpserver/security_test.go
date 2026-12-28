package httpserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/events"
	"github.com/dariopb/perch/pkg/model"
	"github.com/labstack/echo/v4"
)

type customPolicy struct{}

func (customPolicy) Authorize(_ context.Context, p string, r Resource) error {
	if p != "embedder" {
		return errors.New("private denial")
	}
	return nil
}
func (customPolicy) Authenticate(r *http.Request) (string, error) {
	if r.Header.Get("X-Embedding-Identity") == "valid" {
		return "embedder", nil
	}
	return "", errors.New("private authentication failure")
}
func (customPolicy) ValidateCSRF(r *http.Request, _ string) error {
	if r.Header.Get("X-CSRF-Token") == "embedding-csrf" {
		return nil
	}
	return errors.New("private CSRF failure")
}
func TestCustomAuthenticationAndTLSOrigin(t *testing.T) {
	e := mountTest(t, newFake(), Options{Authorizer: customPolicy{}})
	h := map[string]string{"X-Embedding-Identity": "valid"}
	requireStatus(t, request(e, "GET", "/mount/api/v1/hosts", "", h), 200)
	requireStatus(t, request(e, "POST", "/mount/api/v1/hosts/h/connect", "{}", h), 403)
	h["Origin"] = "http://localhost"
	h["X-CSRF-Token"] = "embedding-csrf"
	requireStatus(t, request(e, "POST", "/mount/api/v1/hosts/h/connect", "{}", h), 204)
	h["Origin"] = "http://evil.test"
	requireStatus(t, request(e, "POST", "/mount/api/v1/hosts/h/connect", "{}", h), 403)
	tls := mountTest(t, newFake(), Options{Token: "bootstrap-secret", PublicOrigin: "https://public.example"})
	w := request(tls, "POST", "/mount/api/v1/login", `{"token":"bootstrap-secret"}`, map[string]string{"Origin": "https://public.example"})
	requireStatus(t, w, 200)
	if !w.Result().Cookies()[0].Secure {
		t.Fatal("proxy TLS cookie not secure")
	}
	direct := mountTest(t, newFake(), Options{Token: "bootstrap-secret"})
	requireStatus(t, request(direct, "POST", "/mount/api/v1/login", `{"token":"bootstrap-secret"}`, map[string]string{"Origin": "https://public.example", "X-Forwarded-Proto": "https", "X-Forwarded-Host": "public.example"}), 403)
}
func TestNestedEventAuthorization(t *testing.T) {
	sh := model.Handle("ahp-session:/denied")
	ch := model.Handle("ahp-chat:/denied")
	s := &server{opts: Options{Authorizer: policy(func(r Resource) bool { return r.Session != sh && r.Chat != ch })}}
	for _, e := range []events.Event{
		{Kind: "catalog.updated", HostID: "h", Data: jsonBytes(model.Catalog{HostID: "h", Sessions: []model.SessionSummary{{Handle: sh, Title: "private"}}})},
		{Kind: "session.updated", HostID: "h", Resource: "s", Data: jsonBytes(model.Session{HostID: "h", Handle: "s", Chats: []model.ChatSummary{{Handle: ch, Title: "private"}}})},
		{Kind: "chat.updated", HostID: "h", Resource: "c", Data: jsonBytes(model.Chat{HostID: "h", Session: sh, Handle: "c"})},
		{Kind: "operation.updated", HostID: "h", Principal: "another", Data: jsonBytes(model.Operation{ID: "op", HostID: "h"})},
		{Kind: "unknown", HostID: "h", Data: jsonBytes(map[string]string{"secret": "private"})},
	} {
		if s.eventAllowed(context.Background(), "operator", eventScope{}, e) {
			t.Fatalf("event passed policy: %+v", e)
		}
	}
}

// Simulates a middleware writer which would encode/buffer if used. The stream
// deliberately bypasses its Unwrap chain, as it does Echo's gzip writer.
type encodingWriter struct {
	http.ResponseWriter
	used bool
}

func (w *encodingWriter) Write(p []byte) (int, error) {
	w.used = true
	w.Header().Set("Content-Encoding", "gzip")
	return w.ResponseWriter.Write(p)
}
func (w *encodingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func TestSSENoCompressionWithWrappedWriter(t *testing.T) {
	f := newFake()
	e := echo.New()
	var trap *encodingWriter
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			trap = &encodingWriter{ResponseWriter: c.Response().Writer}
			c.Response().Writer = trap
			return next(c)
		}
	})
	if err := RegisterAPI(e.Group("/mount"), f, Options{Token: "bootstrap-secret", Heartbeat: 5 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := httptest.NewRequest("GET", "http://localhost/mount/api/v1/events", nil).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer bootstrap-secret")
	r.Header.Set("Accept-Encoding", "gzip")
	w := &notifyingWriter{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 8)}
	done := make(chan struct{})
	go func() { e.ServeHTTP(w, r); close(done) }()
	waitFlush(t, w)
	waitFlush(t, w)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stream not canceled")
	}
	if trap.used || w.Header().Get("Content-Encoding") != "" || !strings.Contains(w.Body.String(), "event: reset") {
		t.Fatalf("compressed stream %v %s", w.Header(), w.Body)
	}
}
