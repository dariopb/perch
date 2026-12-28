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
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type pickerBackend struct {
	*browserBackend
	callback           func(service.Update)
	changes            []map[string]json.RawMessage
	inferenceAvailable bool
	inferenceChanges   []model.InferenceConfig
}

func (b *pickerBackend) InferenceSupported(context.Context, string, string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.inferenceAvailable, nil
}
func (b *pickerBackend) ConfigureInference(_ context.Context, host, session string, patch model.InferenceConfig) error {
	if host != "webtest" || session != browserSessionURI {
		return b.reject("unscoped management write")
	}
	b.mu.Lock()
	if !b.inferenceAvailable {
		b.mu.Unlock()
		return model.Err("unsupported", "No management capability")
	}
	b.inferenceChanges = append(b.inferenceChanges, patch)
	var meta struct {
		Model     *ahptypes.SessionModelInfo `json:"model"`
		Reasoning string                     `json:"reasoning"`
	}
	_ = json.Unmarshal(b.state.Session.Meta["zot"], &meta)
	if patch.Model != nil {
		for _, entry := range b.state.Root.Agents[0].Models {
			if entry.Id == *patch.Model {
				copy := browserClone(entry)
				meta.Model = &copy
			}
		}
	}
	if patch.Reasoning != nil {
		meta.Reasoning = *patch.Reasoning
		if meta.Reasoning == "off" {
			meta.Reasoning = ""
		}
	}
	raw, _ := json.Marshal(meta)
	b.state.Session.Meta["zot"] = raw
	data, _ := json.Marshal(b.state.Session)
	callback, generation := b.callback, b.generation
	revision := uint64(2 + len(b.inferenceChanges))
	b.mu.Unlock()
	callback(service.Update{Kind: "session", HostID: host, URI: session, Generation: generation, Revision: revision, State: data})
	return nil
}

func (b *pickerBackend) Connect(ctx context.Context, host model.Host, token string, callback func(service.Update)) error {
	b.mu.Lock()
	b.callback = callback
	b.mu.Unlock()
	return b.browserBackend.Connect(ctx, host, token, callback)
}

func (b *pickerBackend) Dispatch(_ context.Context, host, channel string, action ahptypes.StateAction) (service.DispatchResult, error) {
	change, ok := action.Value.(*ahptypes.SessionConfigChangedAction)
	if !ok || host != "webtest" || channel != browserSessionURI || len(change.Config) != 1 {
		return service.DispatchResult{}, b.reject("non-session configuration write")
	}
	for key := range change.Config {
		if key != "model" && key != "reasoningEffort" {
			return service.DispatchResult{}, b.reject("unexpected config property")
		}
	}
	b.mu.Lock()
	b.changes = append(b.changes, browserClone(change.Config))
	for key, value := range change.Config {
		b.state.Session.Config.Values[key] = value
	}
	state, callback := browserClone(b.state.Session), b.callback
	seq, generation := int64(len(b.changes)), b.generation
	b.mu.Unlock()
	data, _ := json.Marshal(state)
	callback(service.Update{Kind: "session", HostID: host, URI: channel, Generation: generation, Revision: uint64(seq + 1), State: data})
	callback(service.Update{Kind: "action", HostID: host, Generation: generation, Envelope: &ahptypes.ActionEnvelope{Channel: ahptypes.URI(channel), Action: action, Origin: &ahptypes.ActionOrigin{ClientId: "picker-fixture", ClientSeq: seq}}})
	return service.DispatchResult{Generation: generation, ClientID: "picker-fixture", ClientSeq: seq}, nil
}

func TestBrowserSessionPickers(t *testing.T) {
	if os.Getenv("AHP_CLIENT_BROWSER_E2E") != "1" {
		t.Skip("requires Firefox/geckodriver and AHP_CLIENT_BROWSER_E2E=1; fixture only")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	state := browserModelState()
	config := `{"schema":{"type":"object","properties":{"model":{"type":"string","title":"Model","enum":["model-a","model-b"],"enumLabels":["Model A","Model B"],"sessionMutable":true},"reasoningEffort":{"type":"string","title":"Reasoning effort","enum":["medium","high"],"sessionMutable":true}}},"values":{"model":"model-a","reasoningEffort":"medium"}}`
	if err := json.Unmarshal([]byte(config), &state.Session.Config); err != nil {
		t.Fatal(err)
	}
	backend := &pickerBackend{browserBackend: &browserBackend{state: state}}
	svc, err := service.New(service.Options{Backend: backend, AllowInsecureUpstream: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })
	if _, err := svc.Register(ctx, model.HostInput{ID: "webtest", Label: "Picker fixture", Endpoint: "ws://example.invalid/ahp"}); err != nil {
		t.Fatal(err)
	}
	e := echo.New()
	token := model.NewID()
	if err := httpserver.Register(e.Group(""), svc, httpserver.Options{Token: token}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	d := startBrowser(t, ctx)
	d.command("POST", "/url", map[string]string{"url": srv.URL + "/"}, nil)
	d.wait("login", `!document.getElementById('login').hidden`)
	d.script(`document.getElementById('login-token').value=arguments[0];`, token)
	d.click("#login-form button")
	d.wait("fixture session", `!!document.querySelector('#sessions button')`)
	d.click("#sessions button")
	d.wait("AHP model/reasoning labels", `!document.getElementById('session-model').disabled && document.getElementById('session-model').textContent.includes('Model A') && document.getElementById('session-reasoning').textContent.includes('medium')`)
	if d.script(`const model=document.getElementById('session-model'),reason=document.getElementById('session-reasoning'),mode=document.getElementById('mode');return !!(model.compareDocumentPosition(reason)&Node.DOCUMENT_POSITION_FOLLOWING) && !!(reason.compareDocumentPosition(mode)&Node.DOCUMENT_POSITION_FOLLOWING) && getComputedStyle(model).backgroundColor==='rgba(0, 0, 0, 0)';`) != true {
		t.Fatal("picker order or transparent styling")
	}
	d.script(`document.getElementById('draft').value='private picker draft';document.getElementById('draft').dispatchEvent(new Event('input',{bubbles:true}));`)
	d.click("#session-model")
	d.wait("model popup", `document.getElementById('dialog').open && document.getElementById('dialog-submit').textContent==='Apply' && document.getElementById('dialog-close').textContent==='Cancel'`)
	if d.script(`return Array.from(document.querySelectorAll('#dialog-fields option')).map(n=>n.textContent).join(',')==='Model A,Model B';`) != true {
		t.Fatal("model options must come from AHP enum labels")
	}
	d.script(`document.querySelector('#dialog-fields select').value=JSON.stringify('model-b');`)
	d.click("#dialog-close")
	backend.mu.Lock()
	writes := len(backend.changes)
	backend.mu.Unlock()
	if writes != 0 {
		t.Fatal("Cancel sent a configuration mutation")
	}
	d.click("#session-model")
	d.script(`document.querySelector('#dialog-fields select').value=JSON.stringify('model-b');`)
	d.click("#dialog-submit")
	d.wait("model applied to session", `!document.getElementById('dialog').open && document.getElementById('session-model').textContent.includes('Model B')`)
	d.click("#session-reasoning")
	d.wait("reasoning popup", `document.getElementById('dialog').open`)
	d.script(`document.querySelector('#dialog-fields select').value=JSON.stringify('high');`)
	d.click("#dialog-submit")
	d.wait("reasoning applied to session", `!document.getElementById('dialog').open && document.getElementById('session-reasoning').textContent.includes('high')`)
	if d.script(`return document.getElementById('draft').value==='private picker draft';`) != true {
		t.Fatal("picker changed private draft")
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.changes) != 2 || string(backend.changes[0]["model"]) != `"model-b"` || string(backend.changes[1]["reasoningEffort"]) != `"high"` || len(backend.unexpected) != 0 {
		t.Fatal("expected exactly two session config actions; no other writes")
	}
	t.Log("verified real Firefox AHP-derived labels/options, transparent buttons before New turn, native Cancel/Apply and typed session model/reasoning updates; no live host or prompts")
}

func TestBrowserBridgeModelStateDisplay(t *testing.T) {
	if os.Getenv("AHP_CLIENT_BROWSER_E2E") != "1" {
		t.Skip("requires Firefox/geckodriver; fixture only")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	state := browserModelState()
	state.Session.Provider = "fixture"
	state.Session.Config = nil // Real bridge: these are NOT session config values.
	metadata := `{"model":{"id":"running","provider":"fixture","name":"Actual Running Model","configSchema":{"type":"object","properties":{"reasoning":{"type":"string","title":"Reasoning","enum":["off","medium","high"],"enumLabels":["Off","Medium","High"],"default":"high"}}}},"reasoning":"medium","usage":{"private":"PRIVATE_USAGE"},"secret":"PRIVATE_OTHER"}`
	state.Session.Meta = map[string]json.RawMessage{"zot": json.RawMessage(metadata)}
	state.Chat.Draft = &ahptypes.Message{Text: "unsent", Model: &ahptypes.ModelSelection{Id: "unsent-model"}}
	var advertised struct {
		Model *ahptypes.SessionModelInfo `json:"model"`
	}
	_ = json.Unmarshal([]byte(metadata), &advertised)
	state.Root.Agents[0].Models = []ahptypes.SessionModelInfo{*advertised.Model, {Id: "alternative", Name: "Alternative Model", Provider: "fixture", ConfigSchema: advertised.Model.ConfigSchema}}
	backend := &pickerBackend{browserBackend: &browserBackend{state: state}}
	svc, err := service.New(service.Options{Backend: backend, AllowInsecureUpstream: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })
	if _, err := svc.Register(ctx, model.HostInput{ID: "webtest", Endpoint: "ws://example.invalid/ahp"}); err != nil {
		t.Fatal(err)
	}
	e := echo.New()
	token := model.NewID()
	if err := httpserver.Register(e.Group(""), svc, httpserver.Options{Token: token}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	d := startBrowser(t, ctx)
	d.command("POST", "/url", map[string]string{"url": srv.URL + "/"}, nil)
	d.wait("login", `!document.getElementById('login').hidden`)
	d.script(`document.getElementById('login-token').value=arguments[0];`, token)
	d.click("#login-form button")
	d.wait("fixture session", `!!document.querySelector('#sessions button')`)
	d.click("#sessions button")
	d.wait("metadata-backed running labels", `document.getElementById('session-model').textContent.includes('Actual Running Model') && document.getElementById('session-reasoning').textContent.includes('Medium')`)
	d.click("#session-model")
	d.wait("root model options", `document.getElementById('dialog').open && document.querySelectorAll('#dialog-fields option').length===2`)
	if d.script(`return Array.from(document.querySelectorAll('#dialog-fields option')).map(n=>n.textContent).join(',')==='Actual Running Model,Alternative Model' && document.getElementById('dialog-submit').disabled;`) != true {
		t.Fatal("wrong model source or unsupported session write enabled")
	}
	d.click("#dialog-close")
	d.click("#session-reasoning")
	d.wait("model-specific reasoning options", `document.getElementById('dialog').open && document.querySelectorAll('#dialog-fields option').length===3`)
	if d.script(`return document.querySelector('#dialog-fields select').value===JSON.stringify('medium') && document.getElementById('dialog-submit').disabled;`) != true {
		t.Fatal("reasoning came from schema default instead of running state")
	}
	d.click("#dialog-close")
	backend.mu.Lock()
	backend.state.Session.Meta["zot"] = json.RawMessage(strings.Replace(metadata, `"reasoning":"medium"`, `"reasoning":"high"`, 1))
	raw, _ := json.Marshal(backend.state.Session)
	callback, generation := backend.callback, backend.generation
	backend.mu.Unlock()
	callback(service.Update{Kind: "session", HostID: "webtest", URI: browserSessionURI, Generation: generation, Revision: 2, State: raw})
	d.wait("idle metaChanged refresh", `document.getElementById('session-reasoning').textContent.includes('High')`)
	if d.script(`return !document.body.innerText.includes('PRIVATE_') && !document.getElementById('session-model').textContent.includes('unsent-model');`) != true {
		t.Fatal("private metadata or draft model leaked into running display")
	}
	backend.mu.Lock()
	if len(backend.changes) != 0 || len(backend.unexpected) != 0 || len(backend.inferenceChanges) != 0 {
		backend.mu.Unlock()
		t.Fatal("read-only model inspection sent an upstream write")
	}
	backend.inferenceAvailable = true
	backend.mu.Unlock()
	d.click("#settings-panel > summary")
	d.click("#refresh")
	d.wait("management capability detected", `!document.getElementById('session-model').title.includes('read-only')`)
	d.click("#session-model")
	d.wait("management Apply enabled", `document.getElementById('dialog').open && !document.getElementById('dialog-submit').disabled`)
	d.script(`document.querySelector('#dialog-fields select').value=JSON.stringify('alternative');`)
	d.click("#dialog-submit")
	d.wait("management model applied", `!document.getElementById('dialog').open && document.getElementById('session-model').textContent.includes('Alternative Model')`)
	d.click("#session-reasoning")
	d.wait("reasoning management popup", `document.getElementById('dialog').open && !document.getElementById('dialog-submit').disabled`)
	d.script(`document.querySelector('#dialog-fields select').value=JSON.stringify('off');`)
	d.click("#dialog-submit")
	d.wait("management reasoning applied", `!document.getElementById('dialog').open && document.getElementById('session-reasoning').textContent.includes('Off')`)
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.inferenceChanges) != 2 || *backend.inferenceChanges[0].Model != "alternative" || *backend.inferenceChanges[1].Reasoning != "off" || len(backend.changes) != 0 || len(backend.unexpected) != 0 {
		t.Fatal("expected two typed management writes and no AHP config changes/prompts")
	}
	t.Log("verified bridge metadata display, idle updates, read-only fallback, detected management capability and session model/reasoning Apply without turns")
}
