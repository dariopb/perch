package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/ahpclient"
	"github.com/dariopb/perch/pkg/httpserver"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/service"
	"github.com/labstack/echo/v4"
)

// This read-only smoke creates/removes no remote sessions, claims no active
// client role, sends no messages, and connects only its own dedicated client.
// An optional session URI should identify a dedicated idle test session.
func TestLiveHTTPReconnect(t *testing.T) {
	endpoint := os.Getenv("AHP_CLIENT_LIVE_URL")
	if endpoint == "" || os.Getenv("AHP_CLIENT_LIVE_READ") != "1" {
		t.Skip("requires AHP_CLIENT_LIVE_URL and AHP_CLIENT_LIVE_READ=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	u, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal("invalid runtime endpoint")
	}
	q := u.Query()
	token := q.Get("tkn")
	if token == "" {
		token = q.Get("token")
	}
	q.Del("token")
	q.Del("tkn")
	u.RawQuery = q.Encode()
	selected := os.Getenv("AHP_CLIENT_LIVE_SESSION")
	if selected != "" {
		if _, err := model.URI(model.Handle(selected), "ahp-session"); err != nil {
			t.Fatal("invalid dedicated session URI")
		}
	}
	svc, err := service.New(service.Options{Backend: ahpclient.New(ahpclient.Options{DialTimeout: 10 * time.Second, RequestTimeout: 10 * time.Second}), AllowInsecureUpstream: true, RequestTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal("service setup failed")
	}
	defer svc.Shutdown(context.Background())
	e := echo.New()
	access := model.NewID()
	if err := httpserver.Register(e.Group(""), svc, httpserver.Options{Token: access}); err != nil {
		t.Fatal("HTTP setup failed")
	}
	srv := httptest.NewServer(e)
	defer srv.Close()
	request := func(method, path string, body any, out any) {
		t.Helper()
		var data []byte
		if body != nil {
			data, _ = json.Marshal(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, srv.URL+"/api/v1"+path, bytes.NewReader(data))
		if err != nil {
			t.Fatal("HTTP request setup failed")
		}
		req.Header.Set("Authorization", "Bearer "+access)
		req.Header.Set("Content-Type", "application/json")
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal("local HTTP request failed")
		}
		defer res.Body.Close()
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			t.Fatalf("%s application route failed with status %d", method, res.StatusCode)
		}
		if out != nil && json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out) != nil {
			t.Fatal("invalid application response")
		}
	}
	enabled := false
	request("POST", "/hosts", model.HostInput{ID: "reconnect-smoke", Endpoint: u.String(), Token: &token, Enabled: &enabled}, nil)
	var baseline model.Catalog
	var previousSession, previousChat uint64
	for round := 0; round < 3; round++ {
		request("POST", "/hosts/reconnect-smoke/connect", struct{}{}, nil)
		var catalog model.Catalog
		request("GET", "/hosts/reconnect-smoke/sessions", nil, &catalog)
		if catalog.Stale {
			t.Fatal("successful connection left a stale catalog")
		}
		if round == 0 {
			baseline = catalog
		} else {
			present := map[string]bool{}
			for _, item := range catalog.Sessions {
				present[item.URI] = true
			}
			for _, item := range baseline.Sessions {
				if !present[item.URI] {
					t.Fatal("prior catalog resource absent; other clients may have changed it")
				}
			}
		}
		if selected != "" {
			present := false
			for _, item := range catalog.Sessions {
				present = present || item.URI == selected
			}
			if !present {
				t.Fatal("dedicated session is absent from the current catalog; provide a current idle test session URI")
			}
			path := "/hosts/reconnect-smoke/sessions/" + model.Handle(selected)
			var session model.Session
			request("GET", path, nil, &session)
			if session.Stale || session.Lifecycle != "ready" || session.Revision <= previousSession {
				t.Fatal("selected session not fresh after reconnect")
			}
			previousSession = session.Revision
			chatHandle := session.DefaultChat
			if chatHandle == "" && len(session.Chats) == 1 {
				chatHandle = session.Chats[0].Handle
			}
			if chatHandle == "" {
				t.Fatal("dedicated session has no unambiguous advertised chat")
			}
			if chatHandle != "" {
				var chat model.Chat
				request("GET", path+"/chats/"+chatHandle, nil, &chat)
				if chat.Stale || chat.Revision <= previousChat {
					t.Fatal("selected chat not fresh after reconnect")
				}
				previousChat = chat.Revision
			}
		}
		request("POST", "/hosts/reconnect-smoke/disconnect", struct{}{}, nil)
		var cached model.Catalog
		request("GET", "/hosts/reconnect-smoke/sessions", nil, &cached)
		if !cached.Stale {
			t.Fatal("disconnected catalog was not marked stale")
		}
		var hosts []model.Host
		request("GET", "/hosts", nil, &hosts)
		if len(hosts) != 1 || hosts[0].Status != "disconnected" {
			t.Fatal("explicit disconnect did not finish")
		}
	}
	t.Logf("three HTTP connect/disconnect cycles restored %d catalog sessions; selected-resource reads enabled=%t; no remote mutations", len(baseline.Sessions), selected != "")
}
