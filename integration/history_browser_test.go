package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/httpserver"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/service"
	"github.com/labstack/echo/v4"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const historyWorker = "ahp-chat:/history-worker"

type historyBrowserBackend struct {
	*browserBackend
	callback func(service.Update)
	fetches  map[string]int
	photo    string
}

func (b *historyBrowserBackend) Connect(ctx context.Context, host model.Host, token string, callback func(service.Update)) error {
	b.mu.Lock()
	b.callback = callback
	b.mu.Unlock()
	return b.browserBackend.Connect(ctx, host, token, callback)
}
func historyTurn(id string) ahptypes.Turn {
	return ahptypes.Turn{Id: id, State: ahptypes.TurnStateComplete, Message: ahptypes.Message{Text: id + "\n" + strings.Repeat("history question line\n", 12)}, ResponseParts: []ahptypes.ResponsePart{{Value: &ahptypes.MarkdownResponsePart{Kind: ahptypes.ResponsePartKindMarkdown, Id: id + "-answer", Content: "Answer for " + id}}}}
}
func (b *historyBrowserBackend) Request(ctx context.Context, host, method string, params, out any) error {
	if method == "resourceRead" {
		p, ok := params.(ahptypes.ResourceReadParams)
		if !ok || host != "webtest" || p.Uri != "zot-attachment:/older-photo" {
			return b.reject("unexpected history attachment read")
		}
		mime := "image/png"
		*out.(*ahptypes.ResourceReadResult) = ahptypes.ResourceReadResult{Data: b.photo, Encoding: ahptypes.ContentEncodingBase64, ContentType: &mime}
		return nil
	}
	p, ok := params.(*ahptypes.FetchTurnsParams)
	if !ok || method != "fetchTurns" || host != "webtest" || p.Cursor == nil {
		return b.reject("non-history mutation")
	}
	b.mu.Lock()
	state := b.state.Chat
	if p.Channel == historyWorker {
		state = b.workers[historyWorker]
	} else if p.Channel != browserChatURI {
		b.mu.Unlock()
		return b.reject("wrong history channel")
	}
	if state.TurnsNextCursor == nil || *state.TurnsNextCursor != *p.Cursor {
		b.mu.Unlock()
		return b.reject("wrong history cursor")
	}
	b.fetches[p.Channel]++
	turns := []ahptypes.Turn{}
	var next *string
	if p.Channel == historyWorker {
		turns = []ahptypes.Turn{historyTurn("worker-old")}
	} else if *p.Cursor == "page-1" {
		turns = []ahptypes.Turn{historyTurn("older-a"), historyTurn("older-b"), historyTurn("r0")}
		mime := "image/png"
		turns[0].Message.Attachments = []ahptypes.MessageAttachment{{Value: &ahptypes.MessageResourceAttachment{Type: ahptypes.MessageAttachmentKindResource, Label: "older-photo.png", ContentType: &mime, Uri: "zot-attachment:/older-photo"}}}
		value := "page-2"
		next = &value
	} else {
		turns = []ahptypes.Turn{historyTurn("oldest")}
	}
	ahp.ApplyActionToChat(state, ahptypes.StateAction{Value: &ahptypes.ChatTurnsLoadedAction{Type: ahptypes.ActionTypeChatTurnsLoaded, Turns: turns, TurnsNextCursor: next}})
	raw, _ := json.Marshal(state)
	callback, generation, revision := b.callback, b.generation, uint64(b.fetches[p.Channel]+1)
	b.mu.Unlock()
	// Publication precedes the HTTP response, exercising the SSE/HTTP race.
	callback(service.Update{Kind: "chat", HostID: host, URI: p.Channel, Generation: generation, Revision: revision, State: raw})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(250 * time.Millisecond):
		return nil
	}
}

func TestBrowserOlderHistoryAnchorsAndReadOnlyChild(t *testing.T) {
	if os.Getenv("AHP_CLIENT_BROWSER_E2E") != "1" {
		t.Skip("requires Firefox/geckodriver; fixture only")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	state := browserModelState()
	state.Chat.Turns = nil
	for _, id := range []string{"r0", "r1", "r2", "r3"} {
		state.Chat.Turns = append(state.Chat.Turns, historyTurn(id))
	}
	var tool, spawn ahptypes.ResponsePart
	_ = json.Unmarshal([]byte(`{"kind":"toolCall","toolCall":{"toolCallId":"kept-tool","toolName":"read","status":"completed","success":true,"content":[{"type":"text","text":"Expanded tool result"}]}}`), &tool)
	_ = json.Unmarshal([]byte(`{"kind":"toolCall","toolCall":{"toolCallId":"worker","status":"completed","content":[{"type":"subagent","resource":"`+historyWorker+`","title":"Read-only worker"}]}}`), &spawn)
	state.Chat.Turns[0].ResponseParts = append(state.Chat.Turns[0].ResponseParts, tool, spawn)
	state.Chat.ActiveTurn = &ahptypes.ActiveTurn{Id: "active", Message: ahptypes.Message{Text: "Active turn unchanged"}, ResponseParts: []ahptypes.ResponsePart{{Value: &ahptypes.MarkdownResponsePart{Kind: ahptypes.ResponsePartKindMarkdown, Id: "active-answer", Content: "Still streaming"}}}}
	state.Chat.Status = ahptypes.SessionStatusInProgress
	state.Session.Status = ahptypes.SessionStatusInProgress
	cursor, childCursor := "page-1", "child-page"
	state.Chat.TurnsNextCursor = &cursor
	readOnly := ahptypes.ChatInteractivityReadOnly
	worker := &ahptypes.ChatState{Resource: historyWorker, Status: ahptypes.SessionStatusIdle, Interactivity: &readOnly, Turns: []ahptypes.Turn{historyTurn("worker-recent")}, TurnsNextCursor: &childCursor}
	var photo bytes.Buffer
	if err := png.Encode(&photo, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	backend := &historyBrowserBackend{browserBackend: &browserBackend{state: state, workers: map[string]*ahptypes.ChatState{historyWorker: worker}}, fetches: map[string]int{}, photo: base64.StdEncoding.EncodeToString(photo.Bytes())}
	svc, err := service.New(service.Options{Backend: backend, AllowInsecureUpstream: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })
	if _, err := svc.Register(ctx, model.HostInput{ID: "webtest", Endpoint: "ws://example.invalid/ahp"}); err != nil {
		t.Fatal(err)
	}
	e := echo.New()
	if err := httpserver.Register(e.Group(""), svc, httpserver.Options{AllowUnauthenticated: true}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	d := startBrowser(t, ctx)
	d.command("POST", "/url", map[string]string{"url": srv.URL + "/"}, nil)
	d.wait("session", `!!document.querySelector('#sessions button')`)
	d.click("#sessions button")
	d.wait("older history control", `!document.getElementById('history-controls').hidden&&!document.getElementById('load-older').disabled&&document.querySelector('#turns .subagent-node')`)
	d.script(`document.getElementById('timeline').scrollTop=0;document.getElementById('draft').value='HISTORY_PRIVATE_DRAFT';document.getElementById('draft').dispatchEvent(new Event('input',{bubbles:true}));`)
	d.click("#turns > .turn-group:first-child > .agent-node > summary")
	d.click("#turns > .turn-group:first-child .tool-call-card > details > summary")
	d.script(`window.__historyAnchor=document.querySelector('#turns > .turn-group');window.__keptTool=window.__historyAnchor.querySelector('.tool-call-card > details');window.__historyOffset=window.__historyAnchor.getBoundingClientRect().top-document.getElementById('timeline').getBoundingClientRect().top;`)
	d.click("#load-older")
	d.script(`document.getElementById('load-older').onclick();`)
	d.wait("first page published", `document.querySelectorAll('#turns > .turn-group').length===7&&!document.getElementById('load-older').disabled`)
	if d.script(`return Math.abs(window.__historyAnchor.getBoundingClientRect().top-document.getElementById('timeline').getBoundingClientRect().top-window.__historyOffset)<2&&window.__keptTool.open&&window.__historyAnchor.isConnected&&document.getElementById('draft').value==='HISTORY_PRIVATE_DRAFT';`) != true {
		t.Fatal("first prepend changed scroll anchor/draft/tool expansion")
	}
	d.script(`document.getElementById('advanced-panel').open=true;document.getElementById('timeline').scrollTop=document.getElementById('timeline').scrollHeight;`)
	d.wait("history available from composer", `!document.getElementById('load-older-menu').disabled&&document.getElementById('load-older').getBoundingClientRect().bottom<document.getElementById('timeline').getBoundingClientRect().top`)
	d.click("#load-older-menu")
	d.wait("shortcut reveals last page", `document.getElementById('history-controls').hidden&&document.querySelectorAll('#turns > .turn-group').length===8&&document.getElementById('timeline').scrollTop===0&&document.getElementById('load-older-menu').disabled`)
	if d.script(`return window.__keptTool.open&&document.getElementById('draft').value==='HISTORY_PRIVATE_DRAFT';`) != true {
		t.Fatal("history shortcut changed draft/tool expansion")
	}
	d.script(`document.getElementById('timeline').scrollTop=0;document.querySelector('.message-attachment').scrollIntoView({block:'center'});`)
	d.wait("older attachment recovered", `document.querySelector('.message-attachment img')?.complete&&document.querySelector('.message-attachment img').naturalWidth===2`)
	d.click("#turns .subagent-node > summary")
	d.wait("read-only child history control", `Array.from(document.querySelectorAll('.child-history')).some(b=>!b.hidden&&!b.disabled)`)
	d.script(`const button=Array.from(document.querySelectorAll('.child-history')).find(b=>!b.hidden&&!b.disabled);button.scrollIntoView({block:'start'});window.__childAnchor=button.parentElement.querySelector('.turn-group');window.__childOffset=window.__childAnchor.getBoundingClientRect().top-document.getElementById('timeline').getBoundingClientRect().top;`)
	d.click(".child-history")
	d.wait("child history exhausted", `document.querySelector('.child-history').hidden&&document.querySelectorAll('#turns .subagent-node > .agent-steps > .turn-group').length===2`)
	if d.script(`return Math.abs(window.__childAnchor.getBoundingClientRect().top-document.getElementById('timeline').getBoundingClientRect().top-window.__childOffset)<2&&document.getElementById('draft').value==='HISTORY_PRIVATE_DRAFT';`) != true {
		t.Fatal("child prepend changed scroll anchor or draft")
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.fetches[browserChatURI] != 2 || backend.fetches[historyWorker] != 1 || backend.state.Chat.ActiveTurn == nil || backend.state.Chat.ActiveTurn.Id != "active" || len(backend.unexpected) != 0 {
		t.Fatal("duplicate history requests, changed active turn or unexpected model mutation")
	}
	t.Log("verified root/child history, SSE-before-response, duplicate-click protection, scroll anchors, cursor exhaustion, attachments, active turn and tool/draft preservation")
}
