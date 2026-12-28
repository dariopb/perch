package service_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/credentials"
	"github.com/dariopb/perch/pkg/httpserver"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/registry"
	"github.com/dariopb/perch/pkg/service"
	"github.com/labstack/echo/v4"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const (
	confidentialSessionURI = "ahp-session:/confidential"
	confidentialChatURI    = "ahp-chat:/confidential"
	confidentialToken      = "PRIVATE_SENTINEL_UPSTREAM_TOKEN"
	confidentialEndpoint   = "wss://example.invalid/ahp?region=west"
)

// Decode real SDK unions, including opaque future variants, rather than
// approximating their wire behavior with application-owned structs.
const confidentialChatJSON = `{
  "resource":"ahp-chat:/confidential", "title":"Public chat", "status":1,
  "turns":[{
    "id":"turn-1", "state":"complete",
    "message":{"text":"Public question", "origin":{"kind":"user","originExtra":"PRIVATE_SENTINEL_ORIGIN"},
      "_meta":{"private":"PRIVATE_SENTINEL_MESSAGE_META"}, "messageExtra":"PRIVATE_SENTINEL_MESSAGE_EXTRA",
      "attachments":[
        {"type":"simple","label":"Public attachment","modelRepresentation":"Public model text",
          "_meta":{"private":"PRIVATE_SENTINEL_ATTACHMENT_META"},"attachmentExtra":"PRIVATE_SENTINEL_ATTACHMENT_EXTRA"},
        {"type":"future-attachment","opaque":"PRIVATE_SENTINEL_UNKNOWN_ATTACHMENT"}
      ]},
    "responseParts":[
      {"kind":"markdown","id":"before","content":"Public before"},
      {"kind":"toolCall","toolCall":{
        "toolCallId":"auth-tool","toolName":"search","displayName":"Public search","status":"auth-required",
        "invocationMessage":"Public invocation","confirmed":"not-needed",
        "_meta":{"private":"PRIVATE_SENTINEL_TOOL_META"},
        "auth":{"reason":"insufficient-scope","description":"PRIVATE_SENTINEL_AUTH_DESCRIPTION",
          "resource":{"resource":"https://example.invalid/mcp","authorization_servers":["https://example.invalid/oauth"]},
          "oauthClient":{"clientId":"private-client","clientSecret":"PRIVATE_SENTINEL_OAUTH_CLIENT_SECRET",
            "oauthExtra":"PRIVATE_SENTINEL_OAUTH_EXTRA"}, "authExtra":"PRIVATE_SENTINEL_AUTH_EXTRA"},
        "content":[{"type":"text","text":"Public partial result"}]
      }},
      {"kind":"reasoning","id":"reason","content":"Public reasoning"},
      {"kind":"toolCall","toolCall":{
        "toolCallId":"done-tool","toolName":"read","displayName":"Public read","status":"completed",
        "invocationMessage":"Public read invocation","confirmed":"not-needed","success":true,"pastTenseMessage":"Public read finished",
        "resultMetadata":{"private":"PRIVATE_SENTINEL_RESULT_META"},
        "content":[{"type":"text","text":"Public result"},
          {"type":"future-result","opaque":"PRIVATE_SENTINEL_UNKNOWN_RESULT"}],
        "structuredContent":{"answer":{"value":42,"_meta":{"private":"PRIVATE_SENTINEL_STRUCTURED_META"},
          "nested":[{"safe":"Public nested","clientSecret":"PRIVATE_SENTINEL_STRUCTURED_SECRET"}]},
          "resultMetadata":{"private":"PRIVATE_SENTINEL_STRUCTURED_RESULT_META"}},
        "error":{"message":"Public error detail","_meta":{"private":"PRIVATE_SENTINEL_ERROR_META"}}
      }},
      {"kind":"future-part","opaque":"PRIVATE_SENTINEL_UNKNOWN_PART"},
      {"kind":"toolCall","toolCall":{"status":"future-status","opaque":"PRIVATE_SENTINEL_UNKNOWN_TOOL"}},
      {"kind":"markdown","id":"after","content":"Public after"}
    ]
  }],
  "activeTurn":{"id":"active-1","startedAt":"2026-01-01T00:00:00Z",
    "message":{"text":"Public active","origin":{"kind":"user"},"_meta":{"private":"PRIVATE_SENTINEL_ACTIVE_META"},"activeExtra":"PRIVATE_SENTINEL_ACTIVE_EXTRA"},
    "responseParts":[{"kind":"markdown","id":"active-text","content":"Public active response"}]},
  "queuedMessages":[
    {"id":"queue-1","message":{"text":"Public queued first","origin":{"kind":"user"},"_meta":{"private":"PRIVATE_SENTINEL_QUEUE_META"},"queueExtra":"PRIVATE_SENTINEL_QUEUE_EXTRA"}},
    {"id":"queue-2","message":{"text":"Public queued second","origin":{"kind":"user"}}}
  ],
  "steeringMessage":{"id":"steer-1","message":{"text":"Public steering","origin":{"kind":"user"},"_meta":{"private":"PRIVATE_SENTINEL_STEER_META"},"steerExtra":"PRIVATE_SENTINEL_STEER_EXTRA"}}
}`

type confidentialHTTPBackend struct {
	service.Backend // Unexpected methods panic: this fixture never contacts a host.
	mu              sync.Mutex
	callback        func(service.Update)
	connected       model.Host
	token           string
	connects        int
	chat            *ahptypes.ChatState
}

var _ service.Backend = (*confidentialHTTPBackend)(nil)

// Keep the public model's SDK field types part of the compile-time contract.
var (
	_ []ahptypes.Turn           = model.Chat{}.Turns
	_ *ahptypes.ActiveTurn      = model.Chat{}.ActiveTurn
	_ []ahptypes.PendingMessage = model.Chat{}.QueuedMessages
	_ *ahptypes.PendingMessage  = model.Chat{}.SteeringMessage
)

func (b *confidentialHTTPBackend) Connect(_ context.Context, h model.Host, token string, cb func(service.Update)) error {
	b.mu.Lock()
	b.connected, b.token, b.callback = h, token, cb
	b.connects++
	b.mu.Unlock()
	cb(service.Update{Kind: "connection", HostID: h.ID, Generation: 1, Status: "connected", Protocol: "1.1.0"})
	return nil
}
func (*confidentialHTTPBackend) Session(context.Context, string, string) (*ahptypes.SessionState, error) {
	chatURI := ahptypes.URI(confidentialChatURI)
	return &ahptypes.SessionState{Title: "Public session", Status: ahptypes.SessionStatusIdle,
		Lifecycle: ahptypes.SessionLifecycleReady, DefaultChat: &chatURI,
		Chats: []ahptypes.ChatSummary{{Resource: chatURI, Title: "Public chat"}}}, nil
}
func (b *confidentialHTTPBackend) Chat(context.Context, string, string) (*ahptypes.ChatState, error) {
	return b.chat, nil // Immutable; projection must not mutate the backend tree.
}
func (*confidentialHTTPBackend) Disconnect(context.Context, string) error { return nil }
func (*confidentialHTTPBackend) Shutdown(context.Context) error           { return nil }

func confidentialHTTPFixture(t *testing.T) (*echo.Echo, *confidentialHTTPBackend, *credentials.Memory, *registry.Memory) {
	t.Helper()
	b := &confidentialHTTPBackend{}
	if err := json.Unmarshal([]byte(confidentialChatJSON), &b.chat); err != nil {
		t.Fatal(err)
	}
	// Ensure each attack payload survives SDK decoding. A fixture silently
	// discarded by the SDK would not exercise the projection boundary.
	wire, err := json.Marshal(b.chat)
	if err != nil {
		t.Fatal(err)
	}
	for _, word := range strings.FieldsFunc(confidentialChatJSON, func(r rune) bool {
		return !(r >= 'A' && r <= 'Z' || r == '_')
	}) {
		if strings.HasPrefix(word, "PRIVATE_SENTINEL_") && !strings.Contains(string(wire), word) {
			t.Fatalf("SDK discarded fixture sentinel %s", word)
		}
	}
	secrets, hosts := credentials.NewMemory(), registry.NewMemory()
	svc, err := service.New(service.Options{Backend: b, Registry: hosts, Secrets: secrets})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := svc.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	e := echo.New()
	if err := httpserver.Register(e.Group(""), svc, httpserver.Options{Token: "local-http-test-token"}); err != nil {
		t.Fatal(err)
	}
	return e, b, secrets, hosts
}

func confidentialHTTPRequest(t *testing.T, e *echo.Echo, method, path, body string, status int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set(echo.HeaderAuthorization, "Bearer local-http-test-token")
	if body != "" {
		r.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	}
	w := httptest.NewRecorder()
	e.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s: status %d, want %d: %s", method, path, w.Code, status, w.Body.String())
	}
	return w
}

func requireConfidentialPublicWire(t *testing.T, wire string) {
	t.Helper()
	for _, private := range []string{"PRIVATE_SENTINEL_", `"_meta"`, `"resultMetadata"`, `"oauthClient"`, `"clientSecret"`, `"opaque"`, `"messageExtra"`, `"attachmentExtra"`, `"originExtra"`, `"queueExtra"`, `"steerExtra"`, `"activeExtra"`} {
		if strings.Contains(wire, private) {
			t.Fatalf("public HTTP payload contains %q: %s", private, wire)
		}
	}
}

func requireConfidentialChatContent(t *testing.T, wire string) {
	t.Helper()
	requireConfidentialPublicWire(t, wire)
	var chat map[string]any
	if err := json.Unmarshal([]byte(wire), &chat); err != nil {
		t.Fatal(err)
	}
	turn := chat["turns"].([]any)[0].(map[string]any)
	if chat["title"] != "Public chat" || turn["id"] != "turn-1" || turn["state"] != "complete" {
		t.Fatalf("public chat/turn identity or state changed: %v", turn)
	}
	attachments := turn["message"].(map[string]any)["attachments"].([]any)
	if len(attachments) != 2 || !reflect.DeepEqual(attachments[1], map[string]any{"type": "future-attachment"}) {
		t.Fatalf("attachment order/discriminator changed: %v", attachments)
	}
	parts := turn["responseParts"].([]any)
	var kinds []string
	for _, p := range parts {
		kinds = append(kinds, p.(map[string]any)["kind"].(string))
	}
	wantKinds := []string{"markdown", "toolCall", "reasoning", "toolCall", "future-part", "toolCall", "markdown"}
	if !reflect.DeepEqual(kinds, wantKinds) {
		t.Fatalf("response order/kinds = %v, want %v", kinds, wantKinds)
	}
	auth := parts[1].(map[string]any)["toolCall"].(map[string]any)
	done := parts[3].(map[string]any)["toolCall"].(map[string]any)
	if auth["toolCallId"] != "auth-tool" || auth["toolName"] != "search" || auth["status"] != "auth-required" ||
		done["toolCallId"] != "done-tool" || done["toolName"] != "read" || done["status"] != "completed" || done["success"] != true {
		t.Fatalf("public tool identity/status lost: %v / %v", auth, done)
	}
	// The SDK's required auth field may marshal a zero-value challenge;
	// the original challenge and OAuth credentials must never survive.
	if strings.Contains(wire, "https://example.invalid/mcp") || strings.Contains(wire, "https://example.invalid/oauth") || strings.Contains(wire, "private-client") {
		t.Fatal("public auth-required tool retained its private challenge")
	}
	if !reflect.DeepEqual(parts[4], map[string]any{"kind": "future-part"}) ||
		!reflect.DeepEqual(parts[5].(map[string]any)["toolCall"], map[string]any{"status": "future-status"}) {
		t.Fatal("unknown variants did not retain only their discriminators")
	}
	queue := chat["queuedMessages"].([]any)
	if len(queue) != 2 || queue[0].(map[string]any)["id"] != "queue-1" || queue[1].(map[string]any)["id"] != "queue-2" {
		t.Fatalf("queue order changed: %v", queue)
	}
	for _, public := range []string{"Public question", "Public attachment", "Public model text", "Public before", "Public after", "Public reasoning", "Public invocation", "Public partial result", "Public result", "Public read finished", "Public nested", `"value":42`, "Public error detail", "Public active", "Public active response", "Public queued first", "Public queued second", "Public steering"} {
		if !strings.Contains(wire, public) {
			t.Fatalf("public content %q lost: %s", public, wire)
		}
	}
}

// All recorder accesses occur on the handler's goroutine. Emit only after the
// stream subscribes; cancel only after a complete live chat frame is written.
type confidentialSSERecorder struct {
	*httptest.ResponseRecorder
	onConnected func()
	cancel      context.CancelFunc
}

func (w *confidentialSSERecorder) Write(p []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(p)
	if strings.Contains(string(p), ": connected\n\n") && w.onConnected != nil {
		emit := w.onConnected
		w.onConnected = nil
		emit()
	}
	if strings.Contains(string(p), "event: chat.updated\n") && strings.Contains(string(p), `"revision":1`) {
		w.cancel()
	}
	return n, err
}

func TestConfidentialProjectionHTTPChatAndSSE(t *testing.T) {
	e, b, secrets, hosts := confidentialHTTPFixture(t)
	body := fmt.Sprintf(`{"id":"private-host","label":"Public host","endpoint":%q,"enabled":false}`, confidentialEndpoint+"&ToKeN="+confidentialToken)
	registered := confidentialHTTPRequest(t, e, http.MethodPost, "/api/v1/hosts", body, http.StatusCreated)
	requireConfidentialPublicWire(t, registered.Body.String())
	var host model.Host
	if err := json.Unmarshal(registered.Body.Bytes(), &host); err != nil {
		t.Fatal(err)
	}
	if host.Endpoint != confidentialEndpoint || host.Enabled || !host.HasCredential {
		t.Fatalf("incorrect public registration: %+v", host)
	}
	if token, err := secrets.Get(context.Background(), host.ID); err != nil || token != confidentialToken {
		t.Fatal("embedded token was not stored separately")
	}
	b.mu.Lock()
	connects := b.connects
	b.mu.Unlock()
	if connects != 0 {
		t.Fatal("disabled registration connected automatically")
	}
	confidentialHTTPRequest(t, e, http.MethodPost, "/api/v1/hosts/private-host/connect", "", http.StatusNoContent)
	b.mu.Lock()
	connected, token, cb, connects := b.connected, b.token, b.callback, b.connects
	b.mu.Unlock()
	if connects != 1 || connected.Endpoint != confidentialEndpoint || token != confidentialToken || cb == nil {
		t.Fatal("Connect did not receive a sanitized endpoint and separate token")
	}
	stored, err := hosts.List(context.Background())
	if err != nil || len(stored) != 1 || stored[0].Endpoint != confidentialEndpoint {
		t.Fatalf("registry endpoint not sanitized: %+v, %v", stored, err)
	}
	listed := confidentialHTTPRequest(t, e, http.MethodGet, "/api/v1/hosts", "", http.StatusOK)
	requireConfidentialPublicWire(t, listed.Body.String())
	if !strings.Contains(listed.Body.String(), confidentialEndpoint) || !strings.Contains(listed.Body.String(), `"status":"connected"`) {
		t.Fatal("public hosts lost endpoint or connected status")
	}
	path := "/api/v1/hosts/private-host/sessions/" + model.Handle(confidentialSessionURI) + "/chats/" + model.Handle(confidentialChatURI)
	chat := confidentialHTTPRequest(t, e, http.MethodGet, path, "", http.StatusOK)
	requireConfidentialChatContent(t, chat.Body.String())

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stream := &confidentialSSERecorder{ResponseRecorder: httptest.NewRecorder(), cancel: cancel, onConnected: func() {
		cb(service.Update{Kind: "chat", HostID: host.ID, URI: confidentialChatURI, Generation: 1, Revision: 1, State: json.RawMessage(confidentialChatJSON)})
	}}
	request := httptest.NewRequest(http.MethodGet, "/api/v1/events?host=private-host", nil).WithContext(ctx)
	request.Header.Set(echo.HeaderAuthorization, "Bearer local-http-test-token")
	e.ServeHTTP(stream, request)
	wire := stream.Body.String() // Handler has returned; no concurrent reads.
	if stream.Code != http.StatusOK || !strings.HasPrefix(stream.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("not an SSE response: %d %s", stream.Code, wire)
	}
	requireConfidentialPublicWire(t, wire)
	found := false
	for _, frame := range strings.Split(wire, "\n\n") {
		if !strings.Contains(frame, "event: chat.updated\n") {
			continue
		}
		for _, line := range strings.Split(frame, "\n") {
			if payload, ok := strings.CutPrefix(line, "data: "); ok {
				requireConfidentialChatContent(t, payload)
				if strings.Contains(payload, `"revision":1`) {
					found = true // Require the live update, not only the cached snapshot.
				}
			}
		}
	}
	if !found {
		t.Fatalf("no live chat.updated payload: %s", wire)
	}
	backendWire, err := json.Marshal(b.chat)
	if err != nil || !strings.Contains(string(backendWire), "PRIVATE_SENTINEL_OAUTH_CLIENT_SECRET") || !strings.Contains(string(backendWire), "PRIVATE_SENTINEL_MESSAGE_EXTRA") {
		t.Fatal("projection mutated private backend state")
	}
}

func TestConfidentialProjectionHTTPRegistrationRejectsOtherAliases(t *testing.T) {
	e, b, secrets, hosts := confidentialHTTPFixture(t)
	aliases := []string{"accessToken", "auth-token", "bearer", "bearer_token", "authorization", "auth", "api.key", "key", "password", "passwd", "secret", "clientSecret", "credential", "credentials", "customToken", "customSecret", "customPassword", "t_k_n"}
	for _, alias := range aliases {
		t.Run(alias, func(t *testing.T) {
			for _, value := range []string{"PRIVATE_SENTINEL_REJECTED", ""} {
				endpoint := confidentialEndpoint + "&" + url.QueryEscape(alias) + "=" + value + "&token=" + confidentialToken
				body := fmt.Sprintf(`{"id":"rejected-host","endpoint":%q}`, endpoint) // Defaults enabled: rejection must prevent autoconnect.
				w := confidentialHTTPRequest(t, e, http.MethodPost, "/api/v1/hosts", body, http.StatusBadRequest)
				requireConfidentialPublicWire(t, w.Body.String())
				if !strings.Contains(w.Body.String(), "invalid_request") || strings.Contains(w.Body.String(), "example.invalid") {
					t.Fatalf("unsafe or incorrect registration error: %s", w.Body.String())
				}
			}
		})
	}
	stored, err := hosts.List(context.Background())
	if err != nil || len(stored) != 0 {
		t.Fatalf("rejection changed registry: %+v, %v", stored, err)
	}
	if token, err := secrets.Get(context.Background(), "rejected-host"); err != nil || token != "" {
		t.Fatal("rejection stored a credential")
	}
	listed := confidentialHTTPRequest(t, e, http.MethodGet, "/api/v1/hosts", "", http.StatusOK)
	if strings.TrimSpace(listed.Body.String()) != "[]" {
		t.Fatalf("rejection changed public hosts: %s", listed.Body.String())
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.connects != 0 || b.callback != nil {
		t.Fatal("rejected registration reached backend")
	}
}
