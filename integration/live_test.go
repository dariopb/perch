// Package integration contains explicit opt-in live-host smoke validation.
package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/ahpclient"
	"github.com/dariopb/perch/pkg/httpserver"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/service"
	"github.com/labstack/echo/v4"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}
func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// TestLiveHTTPCreate creates ONE new session, sends no prompt, and leaves the
// session intact. It never addresses existing sessions with a mutating action.
// Both variables are required to prevent an ordinary test run mutating a host.
func TestLiveHTTPCreate(t *testing.T) {
	endpoint := os.Getenv("AHP_CLIENT_LIVE_URL")
	if endpoint == "" || os.Getenv("AHP_CLIENT_LIVE_CREATE") != "1" {
		t.Skip("requires AHP_CLIENT_LIVE_URL and AHP_CLIENT_LIVE_CREATE=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	u, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal("invalid live endpoint")
	}
	q := u.Query()
	secret := q.Get("tkn")
	if secret == "" {
		secret = q.Get("token")
	}
	q.Del("tkn")
	q.Del("token")
	u.RawQuery = q.Encode()
	var logs safeBuffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	exporter := tracetest.NewInMemoryExporter()
	tp := trace.NewTracerProvider(trace.WithSyncer(exporter))
	defer tp.Shutdown(context.Background())
	backend := ahpclient.New(ahpclient.Options{DialTimeout: 10 * time.Second, RequestTimeout: 10 * time.Second, Logger: logger, TracerProvider: tp})
	svc, err := service.New(service.Options{Backend: backend, AllowInsecureUpstream: true, RequestTimeout: 10 * time.Second, Logger: logger, TracerProvider: tp})
	if err != nil {
		t.Fatal("service setup failed")
	}
	defer func() {
		closeCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := svc.Shutdown(closeCtx); err != nil {
			t.Error("local service shutdown failed")
		}
	}()
	e := echo.New()
	access := model.NewID()
	if err := httpserver.Register(e.Group("/client"), svc, httpserver.Options{Token: access, Logger: logger, TracerProvider: tp}); err != nil {
		t.Fatal("HTTP setup failed")
	}
	srv := httptest.NewServer(e)
	defer srv.Close()
	request := func(method, path string, body any, out any) {
		t.Helper()
		var data []byte
		if body != nil {
			data, err = json.Marshal(body)
			if err != nil {
				t.Fatal("request encoding failed")
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, srv.URL+"/client"+path, bytes.NewReader(data))
		if err != nil {
			t.Fatal("request setup failed")
		}
		req.Header.Set("Authorization", "Bearer "+access)
		req.Header.Set("Content-Type", "application/json")
		if method != "GET" {
			req.Header.Set("Idempotency-Key", model.NewID())
		}
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal("local HTTP request failed")
		}
		defer res.Body.Close()
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			t.Fatalf("%s application route returned %d", method, res.StatusCode)
		}
		if out != nil {
			if err := json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out); err != nil {
				t.Fatal("invalid API response")
			}
		}
	}
	var host model.Host
	request("POST", "/api/v1/hosts", model.HostInput{ID: "live-smoke", Label: "Opt-in live smoke", Endpoint: u.String(), Token: &secret}, &host)
	// Wait for automatic connection using only GETs; no explicit retry can cause
	// accidental duplicate mutation because creation has not yet been issued.
	for {
		var list []model.Host
		request("GET", "/api/v1/hosts", nil, &list)
		if len(list) == 1 && list[0].Status == "connected" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("host did not connect")
		case <-time.After(30 * time.Millisecond):
		}
	}
	var before model.Catalog
	request("GET", "/api/v1/hosts/live-smoke/sessions", nil, &before)
	if before.Stale {
		t.Fatal("connected catalog is stale")
	}
	var operation model.Operation
	// No title means no follow-up title action: exactly one mutating RPC.
	request("POST", "/api/v1/hosts/live-smoke/sessions", model.CreateSession{}, &operation)
	if operation.Session == "" {
		t.Fatal("creation did not return a generated session handle")
	}
	for {
		request("GET", "/api/v1/operations/"+operation.ID, nil, &operation)
		if operation.State == "confirmed" {
			break
		}
		if operation.State == "failed" || operation.State == "unknown" {
			t.Fatalf("creation outcome %s; inspect the generated resource before any retry", operation.State)
		}
		select {
		case <-ctx.Done():
			t.Fatal("creation confirmation timed out; do not retry blindly")
		case <-time.After(30 * time.Millisecond):
		}
	}
	var session model.Session
	path := "/api/v1/hosts/live-smoke/sessions/" + operation.Session
	request("GET", path, nil, &session)
	if session.Lifecycle != "ready" || session.Stale || len(session.Chats) == 0 {
		t.Fatal("new session is not ready with an advertised chat")
	}
	selected := session.DefaultChat
	if selected == "" {
		selected = session.Chats[0].Handle
	}
	var chat model.Chat
	request("GET", path+"/chats/"+selected, nil, &chat)
	if chat.Stale || chat.ActiveTurn != nil || len(chat.Turns) != 0 {
		t.Fatal("new chat is not empty and idle")
	}
	var after model.Catalog
	request("GET", "/api/v1/hosts/live-smoke/sessions", nil, &after)
	members := map[string]bool{}
	for _, item := range after.Sessions {
		members[item.URI] = true
	}
	if !members[session.URI] {
		t.Fatal("new resource absent from catalog")
	}
	for _, old := range before.Sessions {
		if !members[old.URI] {
			t.Fatal("previously listed resource absent; other clients may have changed the catalog")
		}
	}
	if secret != "" && strings.Contains(logs.String(), secret) || strings.Contains(logs.String(), access) {
		t.Fatal("credential leaked into structured logs")
	}
	spans := exporter.GetSpans()
	var sawCreate, sawGet bool
	for _, span := range spans {
		if span.Name == "session.create" {
			sawCreate = true
		}
		if strings.HasPrefix(span.Name, "GET /client/api/v1/") {
			sawGet = true
		}
		serialized, _ := json.Marshal(span)
		if secret != "" && strings.Contains(string(serialized), secret) || strings.Contains(string(serialized), access) {
			t.Fatal("credential leaked into traces")
		}
	}
	if !sawCreate || !sawGet {
		t.Fatal("meaningful HTTP/creation traces missing")
	}
	t.Logf("created %s (chat %s), ready/empty; catalog %d -> %d; previous resources present; new session left intact", session.URI, chat.URI, len(before.Sessions), len(after.Sessions))
}
