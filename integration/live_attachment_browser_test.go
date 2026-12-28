package integration

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/ahpclient"
	"github.com/dariopb/perch/pkg/config"
	"github.com/dariopb/perch/pkg/httpserver"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/service"
	"github.com/labstack/echo/v4"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type liveReadOnlyBackend struct {
	service.Backend
	writes atomic.Int32
}

func (b *liveReadOnlyBackend) Dispatch(context.Context, string, string, ahptypes.StateAction) (service.DispatchResult, error) {
	b.writes.Add(1)
	return service.DispatchResult{}, model.Err("forbidden", "Live validation is read-only")
}
func (b *liveReadOnlyBackend) Request(ctx context.Context, host, method string, params, out any) error {
	if method != "resourceRead" {
		b.writes.Add(1)
		return model.Err("forbidden", "Live validation permits only attachment reads")
	}
	return b.Backend.Request(ctx, host, method, params, out)
}

// Unlike fixture d.wait, this never dumps live conversation text on failure.
func livePrivateWait(t *testing.T, d *browserDriver, label, predicate string, args ...any) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && d.ctx.Err() == nil {
		if d.script("return !!("+predicate+");", args...) == true {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("live read-only browser check failed: %s (private page content withheld)", label)
}

func TestLiveAttachmentBrowserReadOnly(t *testing.T) {
	path, name := os.Getenv("AHP_CLIENT_LIVE_ATTACHMENT_CONFIG"), os.Getenv("AHP_CLIENT_LIVE_ATTACHMENT_SESSION")
	if path == "" || name == "" {
		t.Skip("requires explicit private config and existing session name; no uploads/prompts/screenshots")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		t.Fatal("invalid configuration path")
	}
	t.Chdir(filepath.Dir(path))
	opts, err := config.Load(path, nil, nil)
	if err != nil {
		t.Fatal("could not load private configuration")
	}
	var selected *config.Host
	for _, host := range opts.Hosts {
		if host.Enabled == nil || *host.Enabled {
			selected = &host
			break
		}
	}
	if selected == nil {
		t.Fatal("no configured enabled host")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	backend := &liveReadOnlyBackend{Backend: ahpclient.New(ahpclient.Options{DialTimeout: 10 * time.Second, RequestTimeout: 10 * time.Second})}
	svc, err := service.New(service.Options{Backend: backend, AllowInsecureUpstream: opts.AllowInsecureUpstream, RequestTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal("service setup failed")
	}
	t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })
	disabled := false
	if _, err := svc.Register(ctx, model.HostInput{ID: "live-read-only", Endpoint: selected.Endpoint, Token: &selected.Token, Enabled: &disabled}); err != nil {
		t.Fatal("local host setup failed")
	}
	if err := svc.Connect(ctx, "live-read-only"); err != nil {
		t.Fatalf("read-only connection failed: %s", model.ErrorCode(err))
	}
	catalog, err := svc.Sessions(ctx, "live-read-only")
	if err != nil {
		t.Fatal("catalog read failed")
	}
	found := false
	for _, session := range catalog.Sessions {
		if session.Title == name {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("named existing session not found")
	}
	e := echo.New()
	if err := httpserver.Register(e.Group(""), svc, httpserver.Options{AllowUnauthenticated: true}); err != nil {
		t.Fatal("temporary HTTP setup failed")
	}
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	for _, client := range []string{"read-only-client", "fresh-client"} {
		t.Run(client, func(t *testing.T) {
			d := startBrowser(t, ctx)
			d.command("POST", "/url", map[string]string{"url": srv.URL + "/"}, nil)
			livePrivateWait(t, d, "named session catalog", `Array.from(document.querySelectorAll('#sessions button')).some(b=>b.textContent===arguments[0])`, name)
			d.script(`const button=Array.from(document.querySelectorAll('#sessions button')).find(b=>b.textContent===arguments[0]);button.click();`, name)
			livePrivateWait(t, d, "attachment image element", `!!document.querySelector('.message-attachments img')`)
			d.script(`document.querySelector('.message-attachments img').scrollIntoView({block:'center'});`)
			livePrivateWait(t, d, "JPEG thumbnail", `!!Array.from(document.querySelectorAll('.message-attachments img')).find(i=>i.complete&&i.naturalWidth>0&&i.src.startsWith('data:image/jpeg;base64,'))`)
			d.script(`const img=Array.from(document.querySelectorAll('.message-attachments img')).find(i=>i.complete&&i.naturalWidth>0&&i.src.startsWith('data:image/jpeg;base64,'));window.__liveThumbWidth=img.getBoundingClientRect().width;img.closest('button').click();`)
			livePrivateWait(t, d, "enlarged photo", `document.getElementById('dialog').open&&document.querySelector('.attachment-preview-image')?.complete&&document.querySelector('.attachment-preview-image').naturalWidth>0`)
			if d.script(`return document.querySelector('.attachment-preview-image').getBoundingClientRect().width>window.__liveThumbWidth;`) != true {
				t.Fatal("photo did not open larger; image content withheld")
			}
			d.click("#dialog-close")
			if d.script(`return document.getElementById('draft').value===''&&document.getElementById('draft-attachments').hidden;`) != true {
				t.Fatal("read-only validation changed local draft")
			}
			// Never capture screenshots, filenames, data URLs, or conversation text.
			t.Log("live JPEG thumbnail and enlarged preview verified without submitting a message")
		})
	}
	if backend.writes.Load() != 0 {
		t.Fatal("unexpected mutation attempted during read-only validation")
	}
}
