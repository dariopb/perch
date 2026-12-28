package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/httpserver"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/service"
	"github.com/labstack/echo/v4"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type attachmentBrowserBackend struct {
	*browserBackend
	callback func(service.Update)
	messages []ahptypes.Message
	received chan struct{}
}

func (b *attachmentBrowserBackend) Connect(ctx context.Context, h model.Host, token string, callback func(service.Update)) error {
	b.mu.Lock()
	b.callback = callback
	b.mu.Unlock()
	return b.browserBackend.Connect(ctx, h, token, callback)
}
func (b *attachmentBrowserBackend) Dispatch(_ context.Context, host, channel string, action ahptypes.StateAction) (service.DispatchResult, error) {
	turn, ok := action.Value.(*ahptypes.ChatTurnStartedAction)
	if !ok || host != "webtest" || channel != browserChatURI {
		return service.DispatchResult{}, b.reject("unexpected attachment action")
	}
	b.mu.Lock()
	b.messages = append(b.messages, browserClone(turn.Message))
	callback, generation, seq := b.callback, b.generation, int64(len(b.messages))
	b.mu.Unlock()
	callback(service.Update{Kind: "action", HostID: host, Generation: generation, Envelope: &ahptypes.ActionEnvelope{Channel: ahptypes.URI(channel), Action: action, Origin: &ahptypes.ActionOrigin{ClientId: "attachment-fixture", ClientSeq: seq}}})
	select {
	case b.received <- struct{}{}:
	default:
	}
	return service.DispatchResult{Generation: generation, ClientID: "attachment-fixture", ClientSeq: seq}, nil
}

func TestBrowserAttachments(t *testing.T) {
	if os.Getenv("AHP_CLIENT_BROWSER_E2E") != "1" {
		t.Skip("requires Firefox/geckodriver; fixture only, no physical camera")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	backend := &attachmentBrowserBackend{browserBackend: &browserBackend{state: browserModelState()}, received: make(chan struct{}, 1)}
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
	d.wait("attach enabled", `!document.getElementById('attach-file').disabled`)
	if d.script(`const add=document.getElementById('attach-file'),mode=document.getElementById('mode');return add.previousElementSibling.id==='send' && getComputedStyle(add).backgroundColor===getComputedStyle(mode).backgroundColor && document.getElementById('attachment-camera').getAttribute('capture')==='environment';`) != true {
		t.Fatal("plus/camera affordances missing")
	}
	d.click("#attach-file")
	d.wait("attachment popup", `document.getElementById('dialog').open`)
	if d.script(`return Array.from(document.querySelectorAll('#dialog-fields button')).map(b=>b.textContent).join('|')==='Choose photo / document|Take photo';`) != true {
		t.Fatal("file/camera choices missing")
	}
	d.click("#dialog-close")
	// Supply an actual multi-megabyte raster through the native file-input API.
	// This tests decoding/canvas compression, not a mocked thumbnail/blob size.
	d.command("POST", "/execute/async", map[string]any{"script": `const done=arguments[arguments.length-1],canvas=document.createElement('canvas');canvas.width=2048;canvas.height=1536;const ctx=canvas.getContext('2d'),image=ctx.createImageData(canvas.width,canvas.height);let seed=123456;for(let i=0;i<image.data.length;i+=4){seed=(Math.imul(seed,1664525)+1013904223)|0;image.data[i]=seed&255;image.data[i+1]=(seed>>>8)&255;image.data[i+2]=(seed>>>16)&255;image.data[i+3]=255;}ctx.putImageData(image,0,0);canvas.toBlob(blob=>{window.__originalPhotoBytes=blob.size;const transfer=new DataTransfer();transfer.items.add(new File([blob],'camera.jpg',{type:'image/jpeg'}));const input=document.getElementById('attachment-camera');input.files=transfer.files;input.dispatchEvent(new Event('change',{bubbles:true}));done(blob.size);},'image/jpeg',1);`, "args": []any{}}, nil)
	d.wait("compressed photo preview", `document.querySelector('#draft-attachments img')?.complete && document.querySelector('#draft-attachments img').naturalWidth>0 && document.getElementById('attachment-status').hidden`)
	if d.script(`const img=document.querySelector('#draft-attachments img');return window.__originalPhotoBytes>1024*1024 && img.naturalWidth<=1280 && img.naturalHeight<=1280 && atob(img.src.split(',')[1]).length<=256*1024 && !document.getElementById('send').disabled;`) != true {
		t.Fatal("camera photo not compressed to bounded inline JPEG/PNG")
	}
	d.script(`const transfer=new DataTransfer();transfer.items.add(new File(['PRIVATE_ATTACHMENT_SENTINEL'],'note.txt',{type:'text/plain'}));const input=document.getElementById('attachment-files');input.files=transfer.files;input.dispatchEvent(new Event('change',{bubbles:true}));`)
	d.wait("document attached locally", `document.querySelectorAll('#draft-attachments .draft-attachment').length===2 && document.getElementById('attachment-status').hidden`)
	backend.mu.Lock()
	sent := len(backend.messages)
	backend.mu.Unlock()
	if sent != 0 {
		t.Fatal("files sent before Submit")
	}
	d.click("#draft-attachments .draft-attachment:last-child button")
	d.wait("document removed", `document.querySelectorAll('#draft-attachments .draft-attachment').length===1`)
	d.script(`const transfer=new DataTransfer();transfer.items.add(new File(['PRIVATE_ATTACHMENT_SENTINEL'],'note.txt',{type:'text/plain'}));const input=document.getElementById('attachment-files');input.files=transfer.files;input.dispatchEvent(new Event('change',{bubbles:true}));`)
	d.wait("document reattached", `document.querySelectorAll('#draft-attachments .draft-attachment').length===2 && !document.getElementById('send').disabled`)
	// Firefox strips files from constructed ClipboardEvents; supply a fixture
	// clipboard payload without accessing the system clipboard.
	var pastePrevented bool
	d.command("POST", "/execute/async", map[string]any{"script": `const done=arguments[arguments.length-1],canvas=document.createElement('canvas');canvas.width=32;canvas.height=32;canvas.getContext('2d').fillRect(0,0,32,32);canvas.toBlob(blob=>{const transfer=new DataTransfer();transfer.items.add(new File([blob],'pasted.png',{type:'image/png'}));const event=new Event('paste',{bubbles:true,cancelable:true});Object.defineProperty(event,'clipboardData',{value:transfer});document.getElementById('draft').dispatchEvent(event);done(event.defaultPrevented);},'image/png');`, "args": []any{}}, &pastePrevented)
	if !pastePrevented {
		t.Fatal("image paste was not handled")
	}
	d.wait("pasted image preview", `document.querySelectorAll('#draft-attachments .draft-attachment').length===3 && document.getElementById('attachment-status').hidden && Array.from(document.querySelectorAll('#draft-attachments img')).filter(img=>!img.hidden).every(img=>img.complete&&img.naturalWidth>0)`)
	d.script(`const draft=document.getElementById('draft');draft.value='first';draft.dispatchEvent(new Event('input',{bubbles:true}));draft.focus();draft.setSelectionRange(5,5);const event=new KeyboardEvent('keydown',{key:'Enter',isComposing:true,bubbles:true,cancelable:true});draft.dispatchEvent(event);if(event.defaultPrevented)throw Error('Composition Enter intercepted');`)
	d.command("POST", "/actions", map[string]any{"actions": []any{map[string]any{"type": "key", "id": "composer-keyboard", "actions": []any{
		map[string]string{"type": "keyDown", "value": "\ue008"},
		map[string]string{"type": "keyDown", "value": "\ue007"},
		map[string]string{"type": "keyUp", "value": "\ue007"},
		map[string]string{"type": "keyUp", "value": "\ue008"},
	}}}}, nil)
	d.wait("Shift Enter inserts a newline", `document.getElementById('draft').value==='first\n'`)
	backend.mu.Lock()
	sent = len(backend.messages)
	backend.mu.Unlock()
	if sent != 0 {
		t.Fatal("paste, composition or Shift Enter sent a message")
	}
	d.script(`const draft=document.getElementById('draft');draft.value+='second';draft.dispatchEvent(new Event('input',{bubbles:true}));`)
	d.command("POST", "/actions", map[string]any{"actions": []any{map[string]any{"type": "key", "id": "composer-keyboard", "actions": []any{
		map[string]string{"type": "keyDown", "value": "\ue007"},
		map[string]string{"type": "keyUp", "value": "\ue007"},
	}}}}, nil)
	d.wait("submitted attachments cleared", `document.getElementById('draft-attachments').hidden`)
	select {
	case <-backend.received:
	case <-time.After(5 * time.Second):
		t.Fatal("typed AHP attachment message not received")
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.messages) != 1 || len(backend.messages[0].Attachments) != 3 || backend.messages[0].Text != "first\nsecond" || len(backend.unexpected) != 0 {
		t.Fatal("expected one Enter-submitted message with three attachments, no other upstream action")
	}
	photo, ok := backend.messages[0].Attachments[0].Value.(*ahptypes.MessageEmbeddedResourceAttachment)
	if !ok {
		t.Fatal("photo was not an embeddedResource attachment")
	}
	raw, err := base64.StdEncoding.DecodeString(photo.Data)
	if err != nil || len(raw) > 256<<10 {
		t.Fatal("photo payload is invalid or too large")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width > 1280 || cfg.Height > 1280 {
		t.Fatal("upstream photo dimensions are not bounded")
	}
	doc, ok := backend.messages[0].Attachments[1].Value.(*ahptypes.MessageEmbeddedResourceAttachment)
	if !ok || doc.ContentType != "text/plain" {
		t.Fatal("document MIME/content lost")
	}
	text, _ := base64.StdEncoding.DecodeString(doc.Data)
	if string(text) != "PRIVATE_ATTACHMENT_SENTINEL" {
		t.Fatal("document bytes lost")
	}
	pasted, ok := backend.messages[0].Attachments[2].Value.(*ahptypes.MessageEmbeddedResourceAttachment)
	if !ok || pasted.ContentType != "image/png" {
		t.Fatal("pasted image not delivered as PNG")
	}
	t.Logf("verified real browser photo compression, preview/removal, private local draft and typed image/document Submit; compressed image: %d bytes; physical camera picker not emulated", len(raw))
}
