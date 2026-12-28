package integration

import (
	"context"
	"encoding/json"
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

type agentsBrowserBackend struct {
	*browserBackend
	callback      func(service.Update)
	sessionStates map[string]*ahptypes.SessionState
	chatStates    map[string]*ahptypes.ChatState
	created       []ahptypes.CreateSessionParams
	messages      []ahptypes.Message
	reasoning     []string
	permissions   []string
	seq           int64
}

func (b *agentsBrowserBackend) Connect(ctx context.Context, host model.Host, token string, cb func(service.Update)) error {
	b.mu.Lock()
	b.callback = cb
	b.mu.Unlock()
	return b.browserBackend.Connect(ctx, host, token, cb)
}
func (b *agentsBrowserBackend) Session(_ context.Context, host, uri string) (*ahptypes.SessionState, error) {
	if host != "webtest" {
		return nil, b.reject("wrong agent host")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := b.sessionStates[uri]; s != nil {
		return browserClone(s), nil
	}
	return nil, model.Err("not_found", "")
}
func (b *agentsBrowserBackend) Chat(_ context.Context, host, uri string) (*ahptypes.ChatState, error) {
	if host != "webtest" {
		return nil, b.reject("wrong chat host")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if c := b.chatStates[uri]; c != nil {
		return browserClone(c), nil
	}
	return nil, model.Err("not_found", "")
}

func (b *agentsBrowserBackend) InferenceSupported(context.Context, string, string) (bool, error) {
	return true, nil
}

func (b *agentsBrowserBackend) ConfigureInference(_ context.Context, host, uri string, patch model.InferenceConfig) error {
	if patch.Permissions != nil {
		if host != "webtest" || uri != browserSessionURI || patch.Model != nil || patch.Reasoning != nil || (*patch.Permissions != "on" && *patch.Permissions != "off") {
			return b.reject("unexpected Copilot permission change")
		}
		b.mu.Lock()
		b.permissions = append(b.permissions, *patch.Permissions)
		var meta map[string]json.RawMessage
		_ = json.Unmarshal(b.sessionStates[uri].Meta["copilot.permissions"], &meta)
		meta["value"], _ = json.Marshal(*patch.Permissions)
		b.sessionStates[uri].Meta["copilot.permissions"], _ = json.Marshal(meta)
		raw, _ := json.Marshal(b.sessionStates[uri])
		b.seq++
		revision, generation, cb := uint64(b.seq+10), b.generation, b.callback
		b.mu.Unlock()
		cb(service.Update{Kind: "session", HostID: host, URI: uri, Generation: generation, Revision: revision, State: raw})
		return nil
	}
	if host != "webtest" || uri != browserSessionURI || patch.Model != nil || patch.Reasoning == nil || *patch.Reasoning != "high" {
		return b.reject("unexpected Copilot reasoning change")
	}
	b.mu.Lock()
	b.reasoning = append(b.reasoning, *patch.Reasoning)
	var meta map[string]json.RawMessage
	_ = json.Unmarshal(b.sessionStates[uri].Meta["copilot.reasoning"], &meta)
	meta["value"], _ = json.Marshal(*patch.Reasoning)
	b.sessionStates[uri].Meta["copilot.reasoning"], _ = json.Marshal(meta)
	raw, _ := json.Marshal(b.sessionStates[uri])
	b.seq++
	revision, generation, cb := uint64(b.seq+10), b.generation, b.callback
	b.mu.Unlock()
	cb(service.Update{Kind: "session", HostID: host, URI: uri, Generation: generation, Revision: revision, State: raw})
	return nil
}

func (b *agentsBrowserBackend) Request(_ context.Context, host, method string, params, out any) error {
	if host != "webtest" {
		return b.reject("wrong creation host")
	}
	if method == "resolveSessionConfig" {
		p := params.(*ahptypes.ResolveSessionConfigParams)
		if p.Provider == nil || (*p.Provider != "zot" && *p.Provider != "copilot") {
			return b.reject("unadvertised provider")
		}
		return json.Unmarshal([]byte(`{"schema":{"type":"object","properties":{}},"values":{}}`), out)
	}
	if method != "createSession" {
		return b.reject("unexpected agent request")
	}
	p := params.(*ahptypes.CreateSessionParams)
	if p.Provider == nil || (*p.Provider != "zot" && *p.Provider != "copilot") || len(p.WorkingDirectories) != 1 || p.WorkingDirectories[0] != "file:///fixture/copilot" {
		return b.reject("wrong selected agent/directory")
	}
	b.mu.Lock()
	b.created = append(b.created, browserClone(*p))
	chat := "ahp-chat:/" + strings.TrimPrefix(p.Channel, "ahp-session:/")
	provider := *p.Provider
	s := &ahptypes.SessionState{Provider: provider, Title: "New fixture", Lifecycle: ahptypes.SessionLifecycleReady, Status: ahptypes.SessionStatusIdle, WorkingDirectories: p.WorkingDirectories, Chats: []ahptypes.ChatSummary{{Resource: chat, Title: "New chat"}}, DefaultChat: &chat, Meta: map[string]json.RawMessage{"copilot.model": json.RawMessage(`"cp-one"`)}}
	b.sessionStates[p.Channel] = s
	b.chatStates[chat] = &ahptypes.ChatState{Resource: chat, Provider: &provider, Title: "New chat", Status: ahptypes.SessionStatusIdle, Turns: []ahptypes.Turn{}}
	b.state.Catalog = append(b.state.Catalog, ahptypes.SessionSummary{Resource: p.Channel, Provider: provider, Title: s.Title, Status: s.Status, WorkingDirectories: p.WorkingDirectories})
	raw, _ := json.Marshal(b.state.Catalog)
	cb, g := b.callback, b.generation
	b.mu.Unlock()
	cb(service.Update{Kind: "catalog", HostID: host, Generation: g, Revision: 2, State: raw})
	return nil
}
func (b *agentsBrowserBackend) Dispatch(_ context.Context, host, uri string, action ahptypes.StateAction) (service.DispatchResult, error) {
	if host != "webtest" {
		return service.DispatchResult{}, b.reject("wrong action host")
	}
	b.mu.Lock()
	b.seq++
	seq, g, cb := b.seq, b.generation, b.callback
	var kind string
	var state any
	switch a := action.Value.(type) {
	case *ahptypes.SessionTitleChangedAction:
		s := b.sessionStates[uri]
		if s == nil {
			b.mu.Unlock()
			return service.DispatchResult{}, b.reject("wrong title session")
		}
		s.Title = a.Title
		for i := range b.state.Catalog {
			if b.state.Catalog[i].Resource == uri {
				b.state.Catalog[i].Title = a.Title
			}
		}
		kind, state = "session", s
	case *ahptypes.ChatTurnStartedAction:
		c := b.chatStates[uri]
		if c == nil || uri != browserChatURI || a.Message.Model == nil || a.Message.Model.Id != "cp-two" {
			b.mu.Unlock()
			return service.DispatchResult{}, b.reject("wrong turn model")
		}
		b.messages = append(b.messages, browserClone(a.Message))
		ahp.ApplyActionToChat(c, action)
		kind, state = "chat", c
	default:
		b.mu.Unlock()
		return service.DispatchResult{}, b.reject("unexpected agent mutation")
	}
	raw, _ := json.Marshal(state)
	b.mu.Unlock()
	cb(service.Update{Kind: kind, HostID: host, URI: uri, Generation: g, Revision: uint64(seq + 10), State: raw})
	cb(service.Update{Kind: "action", HostID: host, URI: uri, Generation: g, Envelope: &ahptypes.ActionEnvelope{Channel: uri, Origin: &ahptypes.ActionOrigin{ClientId: "agents-fixture", ClientSeq: seq}, ServerSeq: seq, Action: action}})
	return service.DispatchResult{Generation: g, ClientID: "agents-fixture", ClientSeq: seq}, nil
}
func TestBrowserMultipleHostAgentsCreationAndPerTurnModel(t *testing.T) {
	if os.Getenv("AHP_CLIENT_BROWSER_E2E") != "1" {
		t.Skip("requires Firefox/geckodriver; fixtures only")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	state := browserModelState()
	state.Root.Agents = []ahptypes.AgentInfo{{Provider: "zot", DisplayName: "Zot", Capabilities: &ahptypes.AgentCapabilities{MultipleWorkingDirectories: &ahptypes.MultipleWorkingDirectoriesCapability{}}, Models: []ahptypes.SessionModelInfo{{Id: "zot-only", Provider: "zot", Name: "Zot Model"}}}, {Provider: "copilot", DisplayName: "GitHub Copilot", Models: []ahptypes.SessionModelInfo{{Id: "cp-one", Provider: "copilot", Name: "Copilot One"}, {Id: "cp-two", Provider: "copilot", Name: "Copilot Two"}}}}
	state.Session.Provider = "copilot"
	state.Session.Meta = map[string]json.RawMessage{"copilot.model": json.RawMessage(`"cp-one"`)}
	state.Catalog[0].Provider = "copilot"
	state.Catalog = append(state.Catalog, ahptypes.SessionSummary{Resource: "ahp-session:/zot-fixture", Provider: "zot", Title: "Zot fixture", Status: ahptypes.SessionStatusIdle})
	b := &agentsBrowserBackend{browserBackend: &browserBackend{state: state}, sessionStates: map[string]*ahptypes.SessionState{browserSessionURI: state.Session}, chatStates: map[string]*ahptypes.ChatState{browserChatURI: state.Chat}}
	svc, err := service.New(service.Options{Backend: b, AllowInsecureUpstream: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })
	if _, err = svc.Register(ctx, model.HostInput{ID: "webtest", Endpoint: "ws://example.invalid/ahp"}); err != nil {
		t.Fatal(err)
	}
	e := echo.New()
	if err = httpserver.Register(e.Group(""), svc, httpserver.Options{AllowUnauthenticated: true}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	d := startBrowser(t, ctx)
	d.command("POST", "/url", map[string]string{"url": srv.URL + "/"}, nil)
	d.wait("existing agent session", `!!document.querySelector('#sessions button')`)
	if d.script(`const groups=Array.from(document.querySelectorAll('#sessions > details'));return groups.length===2&&groups[0].querySelector('summary').textContent==='copilot (1)'&&groups[1].querySelector('summary').textContent==='zot (1)'&&groups.every(group=>group.open);`) != true {
		t.Fatal("sessions not grouped by backend agent")
	}
	d.script(`document.querySelectorAll('#sessions > details')[1].open=false;`)
	d.click("#sessions button")
	d.wait("Copilot model state", `document.getElementById('session-model').textContent.includes('Copilot One')&&!document.getElementById('session-model').disabled&&document.getElementById('session-reasoning').disabled&&document.getElementById('chat-title').textContent.includes('copilot')`)
	d.script(`document.getElementById('draft').value='FIXTURE_ONLY_AGENT_MESSAGE';document.getElementById('draft').dispatchEvent(new Event('input',{bubbles:true}));`)
	d.click("#session-model")
	d.script(`document.querySelector('#dialog-fields select').value='"cp-two"';`)
	d.click("#dialog-submit")
	d.wait("local turn model", `!document.getElementById('dialog').open&&document.getElementById('session-model').textContent.includes('Copilot Two')`)
	b.mu.Lock()
	before := len(b.messages) + len(b.created)
	b.mu.Unlock()
	if before != 0 {
		t.Fatal("model picker caused host work")
	}
	b.mu.Lock()
	b.sessionStates[browserSessionURI].Meta["copilot.reasoning"] = json.RawMessage(`{"value":"medium","schema":{"type":"string","title":"Reasoning","enum":["medium","high"],"enumLabels":["Medium","High"]}}`)
	b.sessionStates[browserSessionURI].Meta["copilot.permissions"] = json.RawMessage(`{"value":"off","schema":{"type":"string","title":"Permissions","enum":["off","auto","on"],"enumLabels":["Manual","Assisted","Allow All"]}}`)
	raw, _ := json.Marshal(b.sessionStates[browserSessionURI])
	b.seq++
	revision, generation, cb := uint64(b.seq+10), b.generation, b.callback
	b.mu.Unlock()
	cb(service.Update{Kind: "session", HostID: "webtest", URI: browserSessionURI, Generation: generation, Revision: revision, State: raw})
	d.wait("advertised Copilot reasoning", `!document.getElementById('session-reasoning').disabled&&document.getElementById('session-reasoning').textContent.includes('Medium')`)
	d.click("#session-reasoning")
	if d.script(`return Array.from(document.querySelector('#dialog-fields select').options).map(option=>option.textContent).join(',');`) != "Medium,High" {
		t.Fatal("reasoning picker invented options")
	}
	d.script(`document.querySelector('#dialog-fields select').value='"high"';`)
	d.click("#dialog-submit")
	d.wait("confirmed Copilot reasoning", `!document.getElementById('dialog').open&&document.getElementById('session-reasoning').textContent.includes('High')`)
	b.mu.Lock()
	prompted := len(b.messages) != 0 || len(b.reasoning) != 1
	b.mu.Unlock()
	if prompted {
		t.Fatal("reasoning change sent a prompt or was retried")
	}
	d.script(`document.getElementById('advanced-panel').open=true;`)
	d.wait("session permission control", `!document.getElementById('session-permissions').disabled&&document.getElementById('session-permissions').textContent.includes('Manual')`)
	d.click("#session-permissions")
	if d.script(`return Array.from(document.querySelector('select[aria-label="Permissions"]').options).map(option=>option.textContent).join(',');`) != "Manual,Assisted,Allow All" {
		t.Fatal("permission choices not advertised")
	}
	d.script(`document.querySelector('select[aria-label="Permissions"]').value='"on"';`)
	d.click("#dialog-submit")
	d.wait("explicit permission acknowledgement", `document.getElementById('dialog').open&&document.getElementById('dialog-error').textContent.includes('Confirm the session-wide')`)
	b.mu.Lock()
	writesBeforeAcknowledgement := len(b.permissions)
	b.mu.Unlock()
	if writesBeforeAcknowledgement != 0 {
		t.Fatal("permission change submitted without acknowledgement")
	}
	d.click("#dialog-close")
	b.mu.Lock()
	if len(b.permissions) != 0 {
		t.Error("cancel changed permission policy")
	}
	b.mu.Unlock()
	d.click("#session-permissions")
	d.script(`document.querySelector('select[aria-label="Permissions"]').value='"on"';document.querySelector('#dialog-fields input[type="checkbox"]').checked=true;`)
	d.click("#dialog-submit")
	d.wait("confirmed Allow All policy", `!document.getElementById('dialog').open&&document.getElementById('session-permissions').textContent.includes('Allow All')`)
	d.click("#session-permissions")
	d.script(`document.querySelector('select[aria-label="Permissions"]').value='"off"';document.querySelector('#dialog-fields input[type="checkbox"]').checked=true;`)
	d.click("#dialog-submit")
	d.wait("Manual policy restored", `!document.getElementById('dialog').open&&document.getElementById('session-permissions').textContent.includes('Manual')`)
	b.mu.Lock()
	policyPrompted := len(b.messages) != 0 || len(b.permissions) != 2
	b.mu.Unlock()
	if policyPrompted {
		t.Fatal("permissions sent a prompt or were retried")
	}
	d.click("#new-session")
	d.wait("host-specific agent selector", `document.querySelector('select[aria-label="Agent"]')?.options.length===3&&!document.querySelector('select[aria-label="Agent"]').disabled`)
	if d.script(`return document.querySelector('select[aria-label="Agent"]').value===''&&document.getElementById('dialog-fields').textContent.includes('Host: webtest');`) != true {
		t.Fatal("ambiguous creation default")
	}
	d.script(`const select=document.querySelector('select[aria-label="Agent"]');select.value='zot';select.dispatchEvent(new Event('change'));`)
	if d.script(`return document.getElementById('dialog-fields').textContent.includes('multiple working directories supported');`) != true {
		t.Fatal("agent directory capability missing")
	}
	d.script(`const select=document.querySelector('select[aria-label="Agent"]');select.value='copilot';select.dispatchEvent(new Event('change'));const fields=Array.from(document.querySelectorAll('#dialog-fields label'));fields.find(n=>n.firstChild.textContent==='Title').querySelector('input').value='Created Copilot fixture';fields.find(n=>n.firstChild.textContent.includes('Remote working directories')).querySelector('textarea').value='/fixture/copilot';`)
	if d.script(`return document.querySelectorAll('#dialog-fields textarea')[1].disabled&&document.getElementById('dialog-fields').textContent.includes('no extra client login');`) != true {
		t.Fatal("Copilot config/login handling incorrect")
	}
	d.click("#dialog-submit")
	d.wait("agent session created", `!document.getElementById('dialog').open&&document.querySelectorAll('#sessions button').length===3`)
	if d.script(`const groups=document.querySelectorAll('#sessions > details');return groups[0].querySelector('summary').textContent==='copilot (2)'&&!groups[1].open;`) != true {
		t.Fatal("session grouping count or disclosure lost after update")
	}
	b.mu.Lock()
	if len(b.created) != 1 || *b.created[0].Provider != "copilot" {
		b.mu.Unlock()
		t.Fatal("creation routed to wrong agent")
	}
	newHandle := model.Handle(b.created[0].Channel)
	b.mu.Unlock()
	d.script(`Array.from(document.querySelectorAll('#sessions button')).find(button=>button.handle===arguments[0]).click();`, newHandle)
	d.wait("new session isolated model", `document.getElementById('session-title').textContent==='Created Copilot fixture'&&document.getElementById('session-model').textContent.includes('Copilot One')&&document.getElementById('draft').value===''`)
	d.script(`Array.from(document.querySelectorAll('#sessions button')).find(button=>button.handle===arguments[0]).click();`, model.Handle(browserSessionURI))
	d.wait("original draft/model restored", `document.getElementById('draft').value==='FIXTURE_ONLY_AGENT_MESSAGE'&&document.getElementById('session-model').textContent.includes('Copilot Two')&&!document.getElementById('send').disabled`)
	d.click("#send")
	d.wait("typed fixture turn", `document.getElementById('cancel').hidden===false&&document.getElementById('draft').value===''`)
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.messages) != 1 || b.messages[0].Model.Id != "cp-two" || len(b.unexpected) != 0 {
		t.Fatal("wrong model or unexpected host operations")
	}
}

func TestBrowserBackgroundSessionAttention(t *testing.T) {
	if os.Getenv("AHP_CLIENT_BROWSER_E2E") != "1" {
		t.Skip("requires Firefox/geckodriver; fixtures only")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	state := browserModelState()
	state.Session.Provider = "copilot"
	state.Catalog[0].Provider = "copilot"
	state.Root.Agents = []ahptypes.AgentInfo{{Provider: "copilot", DisplayName: "Copilot"}}
	if err := json.Unmarshal([]byte(`[{"kind":"toolCall","toolCall":{"toolCallId":"shell","toolName":"bash","status":"completed","success":true,"content":[]}},{"kind":"reasoning","id":"thought","content":"Fixture reasoning"}]`), &state.Chat.Turns[0].ResponseParts); err != nil {
		t.Fatal(err)
	}
	const waitingURI = "ahp-session:/waiting"
	const waitingChatURI = "ahp-chat:/waiting"
	waiting := &ahptypes.SessionState{Provider: "copilot", Title: "Waiting fixture", Lifecycle: ahptypes.SessionLifecycleReady, Status: ahptypes.SessionStatusInputNeeded, DefaultChat: new(string)}
	*waiting.DefaultChat = waitingChatURI
	waiting.Chats = []ahptypes.ChatSummary{{Resource: waitingChatURI, Title: "Waiting chat"}}
	var waitingChat ahptypes.ChatState
	if err := json.Unmarshal([]byte(`{"resource":"ahp-chat:/waiting","title":"Waiting chat","status":24,"activeTurn":{"id":"pending","message":{"text":"Fixture prompt"},"responseParts":[{"kind":"toolCall","toolCall":{"toolCallId":"approval","toolName":"bash","status":"pending-confirmation"}}]}}`), &waitingChat); err != nil {
		t.Fatal(err)
	}
	state.Catalog = append(state.Catalog, ahptypes.SessionSummary{Resource: waitingURI, Provider: "copilot", Title: waiting.Title, Status: ahptypes.SessionStatusIdle})
	b := &agentsBrowserBackend{browserBackend: &browserBackend{state: state},
		sessionStates: map[string]*ahptypes.SessionState{browserSessionURI: state.Session, waitingURI: waiting},
		chatStates:    map[string]*ahptypes.ChatState{browserChatURI: state.Chat, waitingChatURI: &waitingChat}}
	svc, err := service.New(service.Options{Backend: b, AllowInsecureUpstream: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })
	if _, err = svc.Register(ctx, model.HostInput{ID: "webtest", Endpoint: "ws://example.invalid/ahp"}); err != nil {
		t.Fatal(err)
	}
	e := echo.New()
	if err = httpserver.Register(e.Group(""), svc, httpserver.Options{AllowUnauthenticated: true}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	d := startBrowser(t, ctx)
	d.command("POST", "/window/rect", map[string]int{"width": 1280, "height": 900}, nil)
	d.command("POST", "/url", map[string]string{"url": srv.URL + "/"}, nil)
	d.wait("session rows", `document.querySelectorAll('#sessions button').length===2`)
	d.click("#sessions button")
	d.wait("selected fixture", `document.getElementById('session-title').textContent===arguments[0]&&!!document.querySelector('#turns .agent-node > summary')`, browserTitle)
	d.click("#turns .agent-node > summary")
	if d.script(`const summaries=Array.from(document.querySelectorAll('#turns summary[data-action-icon]'));return summaries.map(node=>node.dataset.actionIcon).join(',')==='◈,>_,◇'&&summaries.every(node=>getComputedStyle(node).listStyleType==='none'&&getComputedStyle(node,'::before').content.includes(node.dataset.actionIcon));`) != true {
		t.Fatal("completed turn/action icons fell back to disclosure chevrons")
	}
	d.script(`document.getElementById('draft').value='PRIVATE_ATTENTION_DRAFT';document.getElementById('draft').dispatchEvent(new Event('input',{bubbles:true}));`)
	publish := func(status ahptypes.SessionStatus) {
		b.mu.Lock()
		b.state.Catalog[1].Status = status
		b.seq++
		revision, generation, cb := uint64(b.seq+100), b.generation, b.callback
		raw, _ := json.Marshal(b.state.Catalog)
		b.mu.Unlock()
		cb(service.Update{Kind: "catalog", HostID: "webtest", Generation: generation, Revision: revision, State: raw})
	}
	publish(ahptypes.SessionStatusInputNeeded)
	d.wait("yellow waiting session", `document.querySelectorAll('#sessions button')[1].dataset.needsInput==='true'&&getComputedStyle(document.querySelectorAll('#sessions button')[1]).backgroundColor==='rgb(255, 243, 191)'`)
	if d.script(`return document.getElementById('session-attention').hidden&&document.getElementById('draft').value==='PRIVATE_ATTENTION_DRAFT';`) != true {
		t.Fatal("visible prompt notification interrupted the selected draft")
	}
	d.script(`document.querySelector('#sessions details').open=false;`)
	d.wait("collapsed-group notification", `!document.getElementById('session-attention').hidden&&document.querySelector('#sessions summary').dataset.needsInput==='true'`)
	d.script(`document.querySelector('#sessions details').open=true;`)
	d.wait("expanded group clears notification", `document.getElementById('session-attention').hidden`)
	d.click("#sidebar-close")
	d.wait("closed-sidebar notification", `!document.getElementById('session-attention').hidden`)
	publish(ahptypes.SessionStatusInputNeeded)
	publish(ahptypes.SessionStatusInputNeeded)
	if d.script(`return document.querySelectorAll('#session-attention button').length;`) != float64(1) {
		t.Fatal("duplicate prompt notifications")
	}
	publish(ahptypes.SessionStatusInProgress)
	d.wait("resolved prompt clears attention", `document.getElementById('session-attention').hidden&&document.querySelectorAll('#sessions button')[1].dataset.needsInput==='false'`)
	publish(ahptypes.SessionStatusInputNeeded)
	d.wait("new prompt notification", `!document.getElementById('session-attention').hidden`)
	d.command("POST", "/window/rect", map[string]int{"width": 390, "height": 844}, nil)
	d.wait("mobile prompt notification", `matchMedia('(max-width:768px)').matches&&document.getElementById('sidebar').hidden&&!document.getElementById('session-attention').hidden`)
	d.click("#sidebar-toggle")
	d.wait("mobile sidebar shows waiting row", `!document.getElementById('sidebar').hidden&&document.getElementById('session-attention').hidden`)
	d.script(`document.querySelector('#sessions details').open=false;`)
	d.wait("mobile collapsed-group notification", `!document.getElementById('session-attention').hidden`)
	d.click("#session-attention button")
	d.wait("notification opens pending session", `document.getElementById('session-title').textContent==='Waiting fixture'&&document.getElementById('session-attention').hidden&&!!document.querySelector('#turns .tool-confirm-bar:not([hidden])')`)
	d.script(`Array.from(document.querySelectorAll('#sessions button')).find(button=>button.handle===arguments[0]).click();`, model.Handle(browserSessionURI))
	d.wait("original draft retained", `document.getElementById('session-title').textContent===arguments[0]&&document.getElementById('draft').value==='PRIVATE_ATTENTION_DRAFT'`, browserTitle)
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.messages) != 0 || len(b.created) != 0 || len(b.unexpected) != 0 {
		t.Fatal("attention caused unexpected upstream work")
	}
}
