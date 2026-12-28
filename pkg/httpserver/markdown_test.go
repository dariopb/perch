package httpserver

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/events"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/webui"
	"github.com/labstack/echo/v4"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type markdownAPI struct {
	*fakeAPI
	fetches atomic.Int32
}

func (f *markdownAPI) Chat(ctx context.Context, h, s, c string) (model.Chat, error) {
	f.fetches.Add(1)
	return f.fakeAPI.Chat(ctx, h, s, c)
}

func TestChatGETAndSSERenderSanitizedProjectionWithoutRefetch(t *testing.T) {
	f := &markdownAPI{fakeAPI: newFake()}
	f.chat.Revision = 7
	f.chat.ActiveTurn = &ahptypes.ActiveTurn{Id: "turn", ResponseParts: []ahptypes.ResponsePart{{Value: &ahptypes.MarkdownResponsePart{Kind: "markdown", Id: "part", Content: "**bold**\n\n```go\nx < y\n```\n\n![tracker](https://evil.test/track) [bad](javascript:alert%281%29) <img src=x onerror=alert(1)>"}}}}
	// Simulate malicious upstream map and per-part hints. Typed reconstruction
	// must ignore both, even though unknown protocol variants can retain raw JSON.
	payload := map[string]any{}
	if err := json.Unmarshal(jsonBytes(f.chat), &payload); err != nil {
		t.Fatal(err)
	}
	payload["renderedMarkdown"] = map[string]string{"turn:0": `<img src="https://evil.test/forged" onerror="bad()">`, "forged:0": "<script>bad()</script>"}
	active := payload["activeTurn"].(map[string]any)
	part := active["responseParts"].([]any)[0].(map[string]any)
	part["html"] = "<script>bad()</script>"
	good := events.Event{Kind: "chat.updated", HostID: f.chat.HostID, Resource: f.chat.Handle, Data: jsonBytes(payload)}
	deniedChat := f.chat
	deniedChat.Handle = "denied"
	denied := events.Event{Kind: "chat.updated", HostID: deniedChat.HostID, Resource: deniedChat.Handle, Data: jsonBytes(deniedChat)}
	f.initial = []events.Event{good, denied}
	e := echo.New()
	if err := RegisterAPI(e.Group("/mount"), f, Options{Token: "bootstrap-secret", Authorizer: policy(func(r Resource) bool { return r.Chat != "denied" })}); err != nil {
		t.Fatal(err)
	}
	get := request(e, "GET", "/mount/api/v1/hosts/h/sessions/"+f.chat.Session+"/chats/"+f.chat.Handle, "", bearer)
	requireStatus(t, get, 200)
	assertRendered := func(raw []byte) {
		t.Helper()
		var chat webui.RenderedChat
		if err := json.Unmarshal(raw, &chat); err != nil {
			t.Fatal(err)
		}
		if chat.Handle != f.chat.Handle || chat.Revision != 7 || chat.ActiveTurn == nil {
			t.Fatalf("lost chat projection: %s", raw)
		}
		html := chat.RenderedMarkdown["turn:0"]
		if !strings.Contains(html, "<strong>bold</strong>") || !strings.Contains(html, `<pre><code class="language-go">`) || !strings.Contains(html, "x &lt; y") {
			t.Fatalf("not rendered markdown: %s", html)
		}
		if len(chat.RenderedMarkdown) != 1 || strings.Contains(html, "<img") || strings.Contains(html, "<script") || strings.Contains(html, "javascript:") {
			t.Fatalf("unsafe enrichment: %s", html)
		}
	}
	assertRendered(get.Body.Bytes())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := httptest.NewRequest("GET", "http://localhost/mount/api/v1/events", nil).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer bootstrap-secret")
	w := &notifyingWriter{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 32)}
	done := make(chan struct{})
	go func() { e.ServeHTTP(w, r); close(done) }()
	waitFlush(t, w) // connected
	waitFlush(t, w) // reset
	f.hub.Publish(good)
	waitFlush(t, w) // live event
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stream did not cancel")
	}
	if f.fetches.Load() != 1 {
		t.Fatalf("SSE refetched chat %d times", f.fetches.Load()-1)
	}
	kind := ""
	reset, live := false, false
	for _, line := range strings.Split(w.Body.String(), "\n") {
		if strings.HasPrefix(line, "event: ") {
			kind = strings.TrimPrefix(line, "event: ")
		}
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		raw := []byte(strings.TrimPrefix(line, "data: "))
		if kind == "reset" {
			var initial []events.Event
			if err := json.Unmarshal(raw, &initial); err != nil {
				t.Fatal(err)
			}
			if len(initial) != 1 || initial[0].Resource != good.Resource {
				t.Fatalf("denied event escaped: %s", raw)
			}
			assertRendered(initial[0].Data)
			reset = true
		} else if kind == "chat.updated" {
			assertRendered(raw)
			live = true
		}
	}
	if !reset || !live {
		t.Fatalf("missing enriched reset/live event: %s", w.Body.String())
	}
}

func TestBrowserEventRejectsDeniedOrMalformedChat(t *testing.T) {
	for _, tc := range []struct {
		data    string
		allowed bool
	}{{`{"renderedMarkdown":{"t:0":"<script>bad</script>"}}`, false}, {`not-json`, true}} {
		if _, ok := browserEvent(events.Event{Kind: "chat.updated", Data: []byte(tc.data)}, func(events.Event) bool { return tc.allowed }); ok {
			t.Fatal("invalid/unauthorized chat projected")
		}
	}
}
