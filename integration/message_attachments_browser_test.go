package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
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

type messageFileBackend struct {
	*browserBackend
	resources map[string]model.ToolContent
	reads     map[string]int
}

func (b *messageFileBackend) Request(ctx context.Context, host, method string, params, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, ok := params.(ahptypes.ResourceReadParams)
	if !ok || method != "resourceRead" || host != "webtest" || p.Channel != ahptypes.RootResourceURI || p.Length == nil || *p.Length != 4<<20+1 {
		return b.reject("unexpected attachment RPC")
	}
	b.mu.Lock()
	resource, ok := b.resources[p.Uri]
	if ok {
		b.reads[p.Uri]++
	}
	b.mu.Unlock()
	if !ok {
		return b.reject("foreign attachment URI")
	}
	mime := resource.ContentType
	*out.(*ahptypes.ResourceReadResult) = ahptypes.ResourceReadResult{Data: resource.Data, Encoding: ahptypes.ContentEncodingBase64, ContentType: &mime}
	return nil
}
func fixtureWAV() []byte {
	data := make([]byte, 44+4410)
	copy(data, "RIFF")
	binary.LittleEndian.PutUint32(data[4:], uint32(len(data)-8))
	copy(data[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(data[16:], 16)
	binary.LittleEndian.PutUint16(data[20:], 1)
	binary.LittleEndian.PutUint16(data[22:], 1)
	binary.LittleEndian.PutUint32(data[24:], 22050)
	binary.LittleEndian.PutUint32(data[28:], 44100)
	binary.LittleEndian.PutUint16(data[32:], 2)
	binary.LittleEndian.PutUint16(data[34:], 16)
	copy(data[36:], "data")
	binary.LittleEndian.PutUint32(data[40:], 4410)
	return data
}

func TestBrowserReportedMessageAttachments(t *testing.T) {
	if os.Getenv("AHP_CLIENT_BROWSER_E2E") != "1" {
		t.Skip("requires Firefox/geckodriver; reported attachment fixture only")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var encoded bytes.Buffer
	photo := image.NewRGBA(image.Rect(0, 0, 320, 180))
	for y := 0; y < 180; y++ {
		for x := 0; x < 320; x++ {
			photo.SetRGBA(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 160, A: 255})
		}
	}
	if err := png.Encode(&encoded, photo); err != nil {
		t.Fatal(err)
	}
	imageData := base64.StdEncoding.EncodeToString(encoded.Bytes())
	soundData := base64.StdEncoding.EncodeToString(fixtureWAV())
	textData := base64.StdEncoding.EncodeToString([]byte("document from another client\n<script>window.ATTACHMENT_XSS=true</script>"))
	state := browserModelState()
	embed := func(label, mime, data string) ahptypes.MessageAttachment {
		return ahptypes.MessageAttachment{Value: &ahptypes.MessageEmbeddedResourceAttachment{Type: ahptypes.MessageAttachmentKindEmbeddedResource, Label: label, ContentType: mime, Data: data}}
	}
	ref := func(label, mime, uri string) ahptypes.MessageAttachment {
		return ahptypes.MessageAttachment{Value: &ahptypes.MessageResourceAttachment{Type: ahptypes.MessageAttachmentKindResource, Label: label, ContentType: &mime, Uri: uri}}
	}
	state.Chat.Turns[0].Message.Attachments = []ahptypes.MessageAttachment{embed("uploaded photo.png", "image/png", imageData), ref("saved photo.png", "image/png", "zot-attachment:/image"), ref("sound.wav", "audio/wav", "zot-attachment:/sound"), ref("notes #%.txt", "text/plain", "zot-attachment:/text"), embed("paper.pdf", "application/pdf", base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\nfixture"))), embed("document.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", base64.StdEncoding.EncodeToString([]byte("PK\x03\x04fixture")))}
	backend := &messageFileBackend{browserBackend: &browserBackend{state: state}, resources: map[string]model.ToolContent{"zot-attachment:/image": {ContentType: "image/png", Data: imageData}, "zot-attachment:/sound": {ContentType: "audio/wav", Data: soundData}, "zot-attachment:/text": {ContentType: "text/plain", Data: textData}}, reads: map[string]int{}}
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
	for _, client := range []string{"other-client", "fresh-reconnection"} {
		t.Run(client, func(t *testing.T) {
			d := startBrowser(t, ctx)
			d.command("POST", "/url", map[string]string{"url": srv.URL + "/"}, nil)
			d.wait("session", `!!document.querySelector('#sessions button')`)
			d.click("#sessions button")
			d.wait("reported inline/reference thumbnails", `document.querySelectorAll('.message-attachments .message-attachment').length===6 && document.querySelectorAll('.message-attachments img').length===2 && Array.from(document.querySelectorAll('.message-attachments img')).every(i=>i.complete&&i.naturalWidth===320)`)
			if d.script(`return document.getElementById('draft').value==='' && document.getElementById('draft-attachments').hidden;`) != true {
				t.Fatal("history presentation depended on an uploading draft")
			}
			d.click(".message-attachment:first-child .message-attachment-open")
			d.wait("large image dialog", `document.getElementById('dialog').open && document.querySelector('.attachment-preview-image')?.complete`)
			if d.script(`return document.querySelector('.attachment-preview-image').getBoundingClientRect().width>document.querySelector('.message-attachments img').getBoundingClientRect().width && document.querySelector('.attachment-preview-image').naturalWidth===320;`) != true {
				t.Fatal("photo did not open larger")
			}
			d.click("#dialog-close")
			d.click(".message-attachment:nth-child(3) .message-attachment-open")
			d.wait("audio player dialog", `document.getElementById('dialog').open && document.querySelector('.attachment-preview-audio')?.controls`)
			d.script(`const audio=document.querySelector('.attachment-preview-audio');audio.preload='metadata';audio.load();`)
			d.wait("audio decoded", `Number.isFinite(document.querySelector('.attachment-preview-audio').duration)&&document.querySelector('.attachment-preview-audio').duration>0`)
			d.click("#dialog-close")
			d.click(".message-attachment:nth-child(4) .message-attachment-open")
			d.wait("literal document preview", `document.getElementById('dialog').open && document.querySelector('.attachment-preview-text')?.textContent.includes('document from another client')`)
			if d.script(`return !window.ATTACHMENT_XSS && document.querySelector('.attachment-preview-text').textContent.includes('<script>window.ATTACHMENT_XSS=true</script>');`) != true {
				t.Fatal("document content became active markup")
			}
			d.click("#dialog-close")
			for _, index := range []int{4, 5} {
				var result struct {
					Status      int    `json:"status"`
					Type        string `json:"type"`
					Disposition string `json:"disposition"`
				}
				d.command("POST", "/execute/async", map[string]any{"script": `const index=arguments[0],done=arguments[arguments.length-1],link=document.querySelectorAll('.message-attachment')[index].querySelector('.message-attachment-open');fetch(link.href,{credentials:'same-origin'}).then(r=>done({status:r.status,type:r.headers.get('Content-Type'),disposition:r.headers.get('Content-Disposition')})).catch(()=>done({status:0}));`, "args": []any{index}}, &result)
				if result.Status != 200 {
					t.Fatal("native file handler could not retrieve reported bytes")
				}
				if index == 4 && result.Type != "application/pdf" {
					t.Fatal("PDF did not select native PDF handler")
				}
				if index == 5 && result.Type != "application/octet-stream" {
					t.Fatal("Office file must use safe download handler")
				}
			}
		})
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.unexpected) != 0 || backend.reads["zot-attachment:/image"] != 2 || backend.reads["zot-attachment:/sound"] != 2 || backend.reads["zot-attachment:/text"] != 2 {
		t.Fatal("wrong resource recovery or unexpected upstream mutation")
	}
	t.Log("two isolated Firefox clients recovered reported attachments: photo thumbnails/enlargement, audio decoding, literal text preview and native PDF/download handlers; no uploads or model turns")
}
