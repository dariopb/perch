package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/httpserver"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/service"
	"github.com/dariopb/perch/pkg/webui"
	"github.com/labstack/echo/v4"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestBrowserToolPromptReplies(t *testing.T) {
	if os.Getenv("AHP_CLIENT_BROWSER_E2E") != "1" {
		t.Skip("requires AHP_CLIENT_BROWSER_E2E=1, Firefox and geckodriver; no live host")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	srv := httptest.NewServer(http.FileServer(http.FS(webui.Assets())))
	t.Cleanup(srv.Close)
	d := startBrowser(t, ctx)
	d.command("POST", "/url", map[string]string{"url": srv.URL + "/"}, nil)
	d.script(`
		window.promptResult = null;
		(async () => {
			const {renderTimeline} = await import('/js/timeline.js');
			const pane = document.createElement('div'), calls = [];
			document.body.append(pane);
			const context = {actionable:true, command:async (...args) => calls.push(args)};
			for (const status of ['pending-confirmation','pending-result-confirmation']) {
				for (const approved of [true,false]) {
					const turnId = status + approved;
					renderTimeline(pane,{activeTurn:{id:turnId,responseParts:[
						{kind:'toolCall',toolCall:{toolCallId:'tool/x',displayName:'Test',status}}
					]}},context);
					const card = pane.querySelector('.tool-call-card');
					await card.buttons[approved ? 0 : 1].onclick();
					const expected = ['tools/tool%2Fx/confirmation','POST',{approved,turnId}];
					if (JSON.stringify(calls.pop()) !== JSON.stringify(expected)) {
						throw Error('Tool reply failed: ' + card.feedback.textContent);
					}
				}
			}
			const options = [
				{id:'once',label:'Allow once',kind:'approve'},
				{id:'always',label:'Always allow',kind:'approve'},
				{id:'deny',label:'Deny',kind:'deny'}
			];
			const optionChat = {activeTurn:{id:'options',responseParts:[
				{kind:'toolCall',toolCall:{toolCallId:'tool/x',displayName:'Test',status:'pending-confirmation',options}}
			]}};
			renderTimeline(pane,optionChat,context);
			const optionCard = pane.querySelector('.tool-call-card');
			if (JSON.stringify(optionCard.buttons.map(button=>button.textContent)) !== JSON.stringify(options.map(option=>option.label))) {
				throw Error('Advertised option labels not rendered');
			}
			for (let i=0; i<options.length; i++) {
				await optionCard.buttons[i].onclick();
				const expected = ['tools/tool%2Fx/confirmation','POST',{
					approved:options[i].kind==='approve',turnId:'options',selectedOptionId:options[i].id
				}];
				if (JSON.stringify(calls.pop()) !== JSON.stringify(expected)) throw Error('Selected option not forwarded');
			}
			renderTimeline(pane,optionChat,{...context,actionable:false});
			if (optionCard.buttons.some(button=>!button.disabled)) throw Error('Stale options enabled');
			const input = {kind:'inputRequest',request:{id:'question',questions:[
				{id:'answer',kind:'text',message:'Answer',required:true}
			]}};
			const chat = {activeTurn:{id:'input-turn',responseParts:[input]}};
			renderTimeline(pane,chat,context);
			const form = pane.querySelector('form');
			form.querySelector('input').value = 'reply';
			form.dispatchEvent(new Event('submit',{cancelable:true}));
			await new Promise(resolve => setTimeout(resolve,0));
			const expected = ['inputs/question/answers','POST',{answers:{
				answer:{state:'submitted',value:{kind:'text',value:'reply'}}
			}}];
			if (JSON.stringify(calls.pop()) !== JSON.stringify(expected)) throw Error('Input reply failed');
			input.response = 'accept';
			renderTimeline(pane,chat,context);
			if (!form.querySelector('button').disabled) throw Error('Answered input remains enabled');
			window.promptResult = 'passed';
		})().catch(error => { window.promptResult = String(error); });
	`)
	d.wait("prompt replies finish", `window.promptResult !== null`)
	if result := d.script(`return window.promptResult`); result != "passed" {
		t.Fatalf("real-browser prompt replies: %v", result)
	}
}

type toolPreviewBackend struct {
	*browserBackend
	image string
	reads atomic.Int32
}

func (b *toolPreviewBackend) Request(ctx context.Context, host, method string, params, out any) error {
	p, ok := params.(ahptypes.ResourceReadParams)
	if method != "resourceRead" || host != "webtest" || !ok || p.Uri != "fixture-content:/image" || p.Length == nil || *p.Length > 4<<20+1 {
		return b.reject("unscoped result read")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	b.reads.Add(1)
	mime := "image/png"
	*out.(*ahptypes.ResourceReadResult) = ahptypes.ResourceReadResult{Data: b.image, Encoding: ahptypes.ContentEncodingBase64, ContentType: &mime}
	return nil
}

func TestBrowserTypedToolResults(t *testing.T) {
	if os.Getenv("AHP_CLIENT_BROWSER_E2E") != "1" {
		t.Skip("requires AHP_CLIENT_BROWSER_E2E=1, Firefox and geckodriver; no live host")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var encoded bytes.Buffer
	pixel := image.NewRGBA(image.Rect(0, 0, 1, 1))
	pixel.SetRGBA(0, 0, color.RGBA{R: 80, G: 160, B: 255, A: 255})
	if err := png.Encode(&encoded, pixel); err != nil {
		t.Fatal(err)
	}
	data := base64.StdEncoding.EncodeToString(encoded.Bytes())
	state := browserModelState()
	toolJSON, _ := json.Marshal(map[string]any{"kind": "toolCall", "toolCall": map[string]any{
		"toolCallId": "preview", "toolName": "read", "displayName": "Read result", "status": "completed", "success": true,
		"content": []any{
			map[string]any{"type": "text", "text": "Actual result text\n<script>window.TOOL_XSS=true</script>"},
			map[string]any{"type": "embeddedResource", "data": data, "contentType": "image/png"},
			map[string]any{"type": "resource", "uri": "fixture-content:/image", "contentType": "image/png"},
		},
	}})
	var part ahptypes.ResponsePart
	if err := json.Unmarshal(toolJSON, &part); err != nil {
		t.Fatal(err)
	}
	state.Chat.Turns[0].ResponseParts = append(state.Chat.Turns[0].ResponseParts, part)
	backend := &toolPreviewBackend{browserBackend: &browserBackend{state: state}, image: data}
	svc, err := service.New(service.Options{Backend: backend, AllowInsecureUpstream: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })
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
	d.wait("workspace", `!document.getElementById('workspace').hidden`)
	d.script(`window.__toolErrors=[];addEventListener('error',e=>__toolErrors.push(String(e.message)));document.addEventListener('securitypolicyviolation',e=>__toolErrors.push(e.violatedDirective));`)
	d.click("#add-host")
	d.wait("host dialog", `document.getElementById('dialog').open`)
	d.script(`const inputs=document.querySelectorAll('#dialog-fields input');['webtest','Tool fixture','ws://example.invalid/ahp'].forEach((value,i)=>inputs[i].value=value);`)
	d.click("#dialog-submit")
	d.wait("session", `!document.getElementById('dialog').open && document.querySelector('#sessions button')`)
	d.click("#sessions button")
	d.wait("tool row", `!!document.querySelector('.tool-call-card')`)
	d.click(".turn-group > .agent-node > summary")
	d.click(".tool-call-card > details > summary")
	d.script(`document.querySelector('.tool-output img').scrollIntoView({block:'center'});`)
	d.wait("inline PNG decodes", `document.querySelector('.tool-output img')?.complete && document.querySelector('.tool-output img').naturalWidth===1`)
	if d.script(`const output=document.querySelector('.tool-output');return output.innerText.includes('Actual result text\n<script>window.TOOL_XSS=true</script>') && !output.innerText.includes('toolCallId') && !window.TOOL_XSS && document.querySelector('.tool-raw').open===false;`) != true {
		t.Fatal("tool text/raw/safety rendering failed")
	}
	if backend.reads.Load() != 0 {
		t.Fatal("referenced result was loaded without explicit action")
	}
	d.click(".tool-output button")
	d.wait("referenced PNG decodes", `document.querySelectorAll('.tool-output img').length===2 && Array.from(document.querySelectorAll('.tool-output img')).every(i=>i.complete&&i.naturalWidth===1)`)
	if backend.reads.Load() != 1 || d.script(`return window.__toolErrors.length===0 && Array.from(document.querySelectorAll('.tool-output img')).every(i=>i.src.startsWith('data:image/png;base64,'));`) != true {
		t.Fatal("unexpected result fetch, runtime error, remote image or CSP violation")
	}
	backend.mu.Lock()
	unexpected := len(backend.unexpected)
	backend.mu.Unlock()
	if unexpected != 0 {
		t.Fatal("unexpected backend mutation")
	}
	t.Log("verified real Firefox text output, inline PNG decoding, explicit scoped reference loading, raw-details separation and XSS/CSP protection; no live host")
}
