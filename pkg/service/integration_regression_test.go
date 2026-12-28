package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestSubagentChatsRequireReachableSessionReference(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one", "two")
	const childURI = "ahp-chat:/worker"
	const nestedURI = "ahp-chat:/nested-worker"
	parts := func(resource string) []ahptypes.ResponsePart {
		var out []ahptypes.ResponsePart
		err := json.Unmarshal([]byte(`[{"kind":"toolCall","toolCall":{"toolCallId":"spawn","status":"running","content":[{"type":"subagent","resource":"`+resource+`","title":"Worker"}]}}]`), &out)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	b.mu.Lock()
	b.chats["one"][testChatURI].ActiveTurn = &ahptypes.ActiveTurn{Id: "root", ResponseParts: parts(childURI)}
	b.chats["one"][childURI] = &ahptypes.ChatState{Resource: childURI, ActiveTurn: &ahptypes.ActiveTurn{Id: "worker", ResponseParts: parts(nestedURI)}}
	b.chats["one"][nestedURI] = &ahptypes.ChatState{Resource: nestedURI, ActiveTurn: &ahptypes.ActiveTurn{Id: "nested", ResponseParts: parts(childURI)}}
	b.mu.Unlock()
	read := func(host, uri string) (model.Chat, error) {
		return s.Chat(context.Background(), host, model.Handle(testSessionURI), model.Handle(uri))
	}
	if _, err := read("one", childURI); model.ErrorCode(err) != "not_found" {
		t.Fatal("unobserved reference granted access")
	}
	for _, uri := range []string{testChatURI, childURI, nestedURI} {
		chat, err := read("one", uri)
		if err != nil || chat.URI != uri || chat.Session != model.Handle(testSessionURI) {
			t.Fatalf("advertised chat %s not readable: %v", uri, err)
		}
	}
	for _, target := range []struct{ host, uri string }{{"two", childURI}, {"one", "ahp-chat:/unadvertised"}} {
		if _, err := read(target.host, target.uri); model.ErrorCode(err) != "not_found" {
			t.Fatal("unassociated chat was readable")
		}
	}
	raw, _ := json.Marshal(&ahptypes.ChatState{Resource: testChatURI})
	b.emit("one", Update{Kind: "chat", URI: testChatURI, Generation: 1, Revision: 5, State: raw})
	if _, err := read("one", childURI); model.ErrorCode(err) != "not_found" {
		t.Fatal("orphaned subagent cycle retained access")
	}
}

func TestProjectionRevisionsAndPayloadsAcrossRecovery(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one")
	emit := func(generation, revision uint64, title string) {
		session := &ahptypes.SessionState{Title: title, Lifecycle: ahptypes.SessionLifecycleReady, Chats: []ahptypes.ChatSummary{{Resource: testChatURI}}}
		chat := &ahptypes.ChatState{Resource: testChatURI, Title: title, Turns: []ahptypes.Turn{}}
		for _, item := range []struct {
			kind, uri string
			value     any
		}{{"session", testSessionURI, session}, {"chat", testChatURI, chat}} {
			raw, err := json.Marshal(item.value)
			if err != nil {
				t.Fatal(err)
			}
			b.emit("one", Update{Kind: item.kind, URI: item.uri, Generation: generation, Revision: revision, State: raw})
		}
	}
	emit(1, 50, "before")
	sub := s.Subscribe("", nil)
	defer sub.Close()
	b.emit("one", Update{Kind: "connection", Generation: 1, Revision: 3, Status: "reconnecting"})
	stale := map[string]bool{}
	for len(stale) < 2 {
		select {
		case e := <-sub.C:
			if e.Kind == "session.updated" || e.Kind == "chat.updated" {
				var dto struct {
					HostID string `json:"hostId"`
					Handle string `json:"handle"`
					Stale  bool   `json:"stale"`
				}
				if err := json.Unmarshal(e.Data, &dto); err != nil {
					t.Fatal(err)
				}
				if dto.HostID != "one" || dto.Handle == "" || !dto.Stale {
					t.Fatalf("staleness DTO: %s", e.Data)
				}
				stale[e.Kind] = true
			}
		case <-time.After(time.Second):
			t.Fatal("UI did not receive stale projections")
		}
	}
	// A delayed connected status in the same generation cannot undo failure.
	b.emit("one", Update{Kind: "connection", Generation: 1, Revision: 2, Status: "connected"})
	if got := s.Hosts()[0].Status; got != "reconnecting" {
		t.Fatalf("old status won: %s", got)
	}
	b.emit("one", Update{Kind: "connection", Generation: 2, Revision: 4, Status: "connecting"})
	emit(2, 1, "after") // protocol snapshots restart their sequence at recovery
	b.emit("one", Update{Kind: "connection", Generation: 2, Revision: 5, Status: "connected"})
	fresh := map[string]bool{}
	for len(fresh) < 2 {
		select {
		case e := <-sub.C:
			if e.Kind == "session.updated" || e.Kind == "chat.updated" {
				var dto struct {
					HostID   string `json:"hostId"`
					Handle   string `json:"handle"`
					Session  string `json:"session"`
					Title    string `json:"title"`
					Revision uint64 `json:"revision"`
					Stale    bool   `json:"stale"`
				}
				if err := json.Unmarshal(e.Data, &dto); err != nil {
					t.Fatal(err)
				}
				if dto.Title != "after" || dto.Stale {
					continue
				}
				if dto.HostID != "one" || dto.Handle != e.Resource || dto.Revision <= 50 {
					t.Fatalf("UI cannot apply recovered DTO: %s", e.Data)
				}
				if e.Kind == "chat.updated" && dto.Session != model.Handle(testSessionURI) {
					t.Fatalf("chat association: %s", e.Data)
				}
				fresh[e.Kind] = true
			}
		case <-time.After(time.Second):
			t.Fatal("missing recovered projections")
		}
	}
	// Regressions within a generation remain rejected even while stale.
	emit(2, 10, "latest")
	b.emit("one", Update{Kind: "invalidated", Generation: 2})
	emit(2, 9, "older")
	b.emit("one", Update{Kind: "session", URI: testSessionURI, Generation: 1, Revision: 100, State: json.RawMessage(`{"title":"retired"}`)})
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hosts["one"].sessions[model.Handle(testSessionURI)].Title != "latest" || s.hosts["one"].chats[model.Handle(testChatURI)].Title != "latest" {
		t.Fatal("retired state replaced current projections")
	}
}

func TestAcknowledgementsAfterInvalidationAndDuplicateRejection(t *testing.T) {
	for _, mode := range []string{"invalidated", "new generation", "duplicate rejection", "late timeout ack"} {
		t.Run(mode, func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			receipt := make(chan DispatchResult, 1)
			b.dispatchHook = func(_ context.Context, id, uri string, action ahptypes.StateAction, r DispatchResult) error {
				if mode == "duplicate rejection" {
					reason := "denied"
					b.ack(id, uri, action, r, &reason)
					b.ack(id, uri, action, r, nil)
				}
				receipt <- r
				return nil
			}
			op, err := s.Execute(context.Background(), testPatch(`{"title":"test"}`))
			if err != nil {
				t.Fatal(err)
			}
			var r DispatchResult
			select {
			case r = <-receipt:
			case <-time.After(time.Second):
				t.Fatal("no receipt")
			}
			if mode == "duplicate rejection" {
				awaitOperation(t, s, op, "failed", "upstream_rejected")
				return
			}
			if mode == "late timeout ack" {
				awaitOperation(t, s, op, "unknown", "timeout")
				b.ack("one", testSessionURI, ahptypes.StateAction{}, r, nil)
				awaitOperation(t, s, op, "confirmed", "")
				return
			}
			if mode == "invalidated" {
				b.emit("one", Update{Kind: "invalidated", Generation: 1})
			} else {
				b.emit("one", Update{Kind: "connection", Generation: 2, Status: "connected"})
			}
			awaitOperation(t, s, op, "unknown", "host_unavailable")
			b.ack("one", testSessionURI, ahptypes.StateAction{}, r, nil)
			got, err := s.Operation("alice", op.ID)
			if err != nil || got.State != "unknown" {
				t.Fatalf("retired ack confirmed operation: %+v, %v", got, err)
			}
		})
	}
}

func TestShutdownCancelsRequestScopedRead(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one")
	entered := make(chan context.Context, 1)
	b.sessionHook = func(ctx context.Context, _, _ string) error { entered <- ctx; <-ctx.Done(); return ctx.Err() }
	result := make(chan error, 1)
	go func() { _, err := s.Session(context.Background(), "one", model.Handle(testSessionURI)); result <- err }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("read not started")
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		requireCode(t, err, "host_unavailable")
	case <-time.After(500 * time.Millisecond):
		t.Fatal("read outlived service shutdown")
	}
}

func TestEndpointReplacementPublishesEmptyCatalog(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one")
	if _, err := s.Sessions(context.Background(), "one"); err != nil {
		t.Fatal(err)
	}
	sub := s.Subscribe("", nil)
	defer sub.Close()
	disabled := false
	if _, err := s.UpdateHost(context.Background(), "one", model.HostInput{Endpoint: "wss://replacement.invalid/ahp", Enabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case e := <-sub.C:
			if e.Kind != "catalog.updated" {
				continue
			}
			var catalog model.Catalog
			if err := json.Unmarshal(e.Data, &catalog); err != nil {
				t.Fatal(err)
			}
			if catalog.HostID != "one" || !catalog.Stale || catalog.Sessions == nil || len(catalog.Sessions) != 0 {
				t.Fatalf("retired selections remain in UI: %s", e.Data)
			}
			return
		case <-time.After(time.Second):
			t.Fatal("missing endpoint-replacement catalog event")
		}
	}
}

func TestCreateOutcomeRequiresReadinessAndTitleAcknowledgement(t *testing.T) {
	for _, mode := range []string{"ready without title", "failed lifecycle", "never ready", "rejected title"} {
		t.Run(mode, func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			b.requestHook = func(_ context.Context, id, method string, params, out any) error {
				if method == "resolveSessionConfig" {
					return json.Unmarshal([]byte(`{"schema":{"type":"object","properties":{}},"values":{}}`), out)
				}
				p := params.(*ahptypes.CreateSessionParams)
				lifecycle := ahptypes.SessionLifecycleReady
				if mode == "failed lifecycle" {
					lifecycle = ahptypes.SessionLifecycleFailed
				}
				if mode == "never ready" {
					lifecycle = ahptypes.SessionLifecycleCreating
				}
				b.mu.Lock()
				b.sessions[id][string(p.Channel)] = &ahptypes.SessionState{Lifecycle: lifecycle, Status: ahptypes.SessionStatusIdle}
				b.mu.Unlock()
				return nil
			}
			body := `{}`
			if mode == "rejected title" {
				body = `{"title":"requested title"}`
				b.dispatchHook = func(_ context.Context, id, uri string, action ahptypes.StateAction, r DispatchResult) error {
					reason := "denied"
					b.ack(id, uri, action, r, &reason)
					return nil
				}
			}
			op, err := s.Execute(context.Background(), model.Command{HostID: "one", Principal: "alice", Kind: "session.create", Body: json.RawMessage(body)})
			if err != nil {
				t.Fatal(err)
			}
			state, code := "confirmed", ""
			switch mode {
			case "failed lifecycle":
				state, code = "failed", "upstream_error"
			case "never ready":
				state, code = "unknown", "timeout"
			case "rejected title":
				state, code = "failed", "upstream_rejected"
			}
			awaitOperation(t, s, op, state, code)
			if mode != "rejected title" && len(b.matching("Dispatch")) != 0 {
				t.Fatal("title dispatched before readiness or without a title")
			}
		})
	}
}

func TestEmptyInputReplacementFailsClosed(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one")
	validationChat(t, b, `"status":24,"activeTurn":{"id":"running","responseParts":[{"kind":"inputRequest","request":{"id":"request","questions":[{"kind":"text","id":"optional"}],"answers":{"optional":{"state":"submitted","value":{"kind":"text","value":"private draft"}}}}}]}`)
	c := testCommand("input.submit", `{"answers":{}}`)
	c.Target = "request"
	_, err := s.Execute(context.Background(), c)
	requireCode(t, err, "unsupported")
	if len(b.matching("Dispatch")) != 0 {
		t.Fatal("empty replacement dispatched as omitted answers")
	}
}
