package ahpclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/httpserver"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/service"
	"github.com/labstack/echo/v4"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
)

func TestExplicitHTTPDisconnectReconnectRestoresSelectedResources(t *testing.T) {
	first, second := newFakeTransport("old", 50), newFakeTransport("fresh", 0)
	var dials atomic.Int32
	backend := New(Options{RequestTimeout: time.Second, TransportFactory: func(context.Context, string) (ahp.Transport, error) {
		switch dials.Add(1) {
		case 1:
			return first, nil
		case 2:
			return second, nil
		default:
			return nil, fmt.Errorf("unexpected extra dial")
		}
	}})
	svc, err := service.New(service.Options{Backend: backend, RequestTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Shutdown(context.Background())
	e := echo.New()
	if err := httpserver.Register(e.Group("/mount"), svc, httpserver.Options{Token: "test-http-token"}); err != nil {
		t.Fatal(err)
	}
	request := func(method, path, body string, status int, out any) {
		t.Helper()
		req := httptest.NewRequest(method, "http://localhost/mount/api/v1"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-http-token")
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		e.ServeHTTP(res, req)
		if res.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, res.Code, res.Body.String())
		}
		if out != nil && json.Unmarshal(res.Body.Bytes(), out) != nil {
			t.Fatal("invalid application response")
		}
	}
	request("POST", "/hosts", `{"id":"one","endpoint":"ws://127.0.0.1/fake","enabled":false}`, 201, nil)
	request("POST", "/hosts/one/connect", `{}`, 204, nil)
	var before model.Catalog
	request("GET", "/hosts/one/sessions", "", 200, &before)
	if before.Stale || len(before.Sessions) != 2 || before.Sessions[0].Title != "old" {
		t.Fatalf("initial catalog %+v", before)
	}
	path := "/hosts/one/sessions/" + model.Handle(testSessionURI)
	var session model.Session
	var oldChat model.Chat
	request("GET", path, "", 200, &session)
	request("GET", path+"/chats/"+model.Handle(testChatURI), "", 200, &oldChat)
	for seq := int64(51); seq <= 60; seq++ {
		first.notify(t, "action", testAction(t, testChatURI, seq, `{"type":"chat/activityChanged","activity":"streaming"}`))
	}
	deadline := time.Now().Add(3 * time.Second)
	for oldChat.Revision < 11 {
		request("GET", path+"/chats/"+model.Handle(testChatURI), "", 200, &oldChat)
		if time.Now().After(deadline) {
			t.Fatal("old chat actions not observed")
		}
		time.Sleep(time.Millisecond)
	}
	oldSessionRevision := session.Revision
	oldGeneration := svc.Hosts()[0].Generation
	request("POST", "/hosts/one/disconnect", `{}`, 204, nil)
	var stale model.Catalog
	request("GET", "/hosts/one/sessions", "", 200, &stale)
	if !stale.Stale || len(stale.Sessions) != 2 || svc.Hosts()[0].Status != "disconnected" {
		t.Fatalf("cached disconnected catalog is not explicitly stale: %+v", stale)
	}
	request("POST", "/hosts/one/connect", `{}`, 204, nil)
	var after model.Catalog
	request("GET", "/hosts/one/sessions", "", 200, &after)
	request("GET", path, "", 200, &session)
	var chat model.Chat
	request("GET", path+"/chats/"+model.Handle(testChatURI), "", 200, &chat)
	if after.Stale || len(after.Sessions) != 2 || after.Sessions[0].Title != "fresh" {
		t.Fatalf("catalog did not reconnect: %+v", after)
	}
	if session.Stale || session.Title != "fresh" || session.Revision <= oldSessionRevision {
		t.Fatalf("session subscription/revision not restored: %+v", session)
	}
	if chat.Stale || chat.Title != "fresh" || chat.Revision <= oldChat.Revision || chat.Session != model.Handle(testSessionURI) {
		t.Fatalf("chat subscription/revision not restored: %+v", chat)
	}
	if svc.Hosts()[0].Generation <= oldGeneration || dials.Load() != 2 {
		t.Fatal("connection owner was not replaced exactly once")
	}
	for _, uri := range []string{testSessionURI, testChatURI} {
		if second.count("subscribe", uri) != 1 {
			t.Fatalf("selected resource was not freshly subscribed: %s", uri)
		}
	}
}
