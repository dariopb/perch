package integration

import (
	"context"
	"encoding/base64"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/httpserver"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/service"
	"github.com/labstack/echo/v4"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type filesBrowserBackend struct {
	*browserBackend
	root           string
	changes        ahptypes.ChangesetState
	invokes, reads int
	lists          int
}

func fileFixtureURI(p string) string { return (&url.URL{Scheme: "file", Path: p}).String() }
func (b *filesBrowserBackend) Changeset(_ context.Context, host, uri string) (*ahptypes.ChangesetState, error) {
	if host != "webtest" || uri != "ahp-changeset:/files-fixture" {
		return nil, b.reject("changeset scope")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	v := browserClone(b.changes)
	return &v, nil
}
func (b *filesBrowserBackend) Request(_ context.Context, host, method string, params, out any) error {
	if host != "webtest" {
		return b.reject("file host")
	}
	switch method {
	case "resourceResolve":
		p := params.(ahptypes.ResourceResolveParams)
		u, err := url.Parse(p.Uri)
		if err != nil || u.Scheme != "file" {
			return b.reject("resolve scheme")
		}
		canonical, err := filepath.EvalSymlinks(u.Path)
		if err != nil {
			return model.Err("not_found", "Fixture file missing")
		}
		info, err := os.Stat(canonical)
		if err != nil {
			return err
		}
		typ := ahptypes.ResourceTypeFile
		if info.IsDir() {
			typ = ahptypes.ResourceTypeDirectory
		}
		size := info.Size()
		*out.(*ahptypes.ResourceResolveResult) = ahptypes.ResourceResolveResult{Uri: fileFixtureURI(canonical), Type: typ, Size: &size}
		return nil
	case "resourceList":
		p := params.(ahptypes.ResourceListParams)
		u, _ := url.Parse(p.Uri)
		if u.Path != b.root && u.Path != filepath.Join(b.root, "nested") {
			return b.reject("list outside fixture")
		}
		b.mu.Lock()
		b.lists++
		b.mu.Unlock()
		entries, err := os.ReadDir(u.Path)
		if err != nil {
			return err
		}
		v := ahptypes.ResourceListResult{Entries: []ahptypes.DirectoryEntry{}}
		for _, entry := range entries {
			typ := "file"
			if entry.IsDir() {
				typ = "directory"
			}
			v.Entries = append(v.Entries, ahptypes.DirectoryEntry{Name: entry.Name(), Type: typ})
		}
		*out.(*ahptypes.ResourceListResult) = v
		return nil
	case "resourceRead":
		p := params.(ahptypes.ResourceReadParams)
		mime := "text/plain"
		var data []byte
		if p.Uri == "fixture-content:/before" {
			data = []byte("baseline <script>literal</script>")
		} else if p.Uri == "fixture-content:/after" {
			data = []byte("changed <script>literal</script>")
		} else {
			u, _ := url.Parse(p.Uri)
			if u.Scheme != "file" || !strings.HasPrefix(u.Path, b.root+string(os.PathSeparator)) {
				return b.reject("read escaped root")
			}
			var err error
			data, err = os.ReadFile(u.Path)
			if err != nil {
				return err
			}
		}
		b.mu.Lock()
		b.reads++
		b.mu.Unlock()
		*out.(*ahptypes.ResourceReadResult) = ahptypes.ResourceReadResult{Data: base64.StdEncoding.EncodeToString(data), Encoding: ahptypes.ContentEncodingBase64, ContentType: &mime}
		return nil
	case "invokeChangesetOperation":
		p := params.(ahptypes.InvokeChangesetOperationParams)
		if p.Channel != "ahp-changeset:/files-fixture" || (p.OperationId != "accept" && p.OperationId != "reject") {
			return b.reject("unadvertised change operation")
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		b.invokes++
		if p.Target != nil {
			target := p.Target.Value.(*ahptypes.ChangesetOperationResourceTarget)
			if target.Resource != fileFixtureURI(filepath.Join(b.root, "a.txt")) || target.Nonce == nil || *target.Nonce != "fixture-v1" {
				return model.Err("conflict", "Wrong fixture nonce")
			}
			if p.OperationId == "reject" {
				if err := os.WriteFile(filepath.Join(b.root, "a.txt"), []byte("baseline"), 0600); err != nil {
					return err
				}
			}
		}
		b.changes.Files = nil
		*out.(*ahptypes.InvokeChangesetOperationResult) = ahptypes.InvokeChangesetOperationResult{}
		return nil
	}
	return b.reject("non-file request")
}
func TestBrowserSessionFilesDownloadReviewAndReject(t *testing.T) {
	if os.Getenv("AHP_CLIENT_BROWSER_E2E") != "1" {
		t.Skip("requires Firefox/geckodriver; fixture only")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.txt", "nested/b.txt", "nested/" + strings.Repeat("long-name-", 18) + ".txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("changed"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "private.txt"), []byte("outside fixture root"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "private.txt"), filepath.Join(root, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	state := browserModelState()
	state.Session.WorkingDirectories = []string{fileFixtureURI(root)}
	state.Session.Changesets = []ahptypes.Changeset{{Label: "Fixture changes", UriTemplate: "ahp-changeset:/files-fixture"}}
	nonce := "fixture-v1"
	prompt := ahptypes.NewStringOrMarkdownPlain("Host says: confirm rejecting the fixture edit.")
	fileURI := fileFixtureURI(filepath.Join(root, "a.txt"))
	b := &filesBrowserBackend{browserBackend: &browserBackend{state: state}, root: root, changes: ahptypes.ChangesetState{Status: ahptypes.ChangesetStatusReady, Files: []ahptypes.ChangesetFile{{Id: fileURI, Nonce: &nonce, Edit: ahptypes.FileEdit{Before: &ahptypes.FileEditSide{Uri: fileURI, Content: ahptypes.ContentRef{Uri: "fixture-content:/before"}}, After: &ahptypes.FileEditSide{Uri: fileURI, Content: ahptypes.ContentRef{Uri: "fixture-content:/after"}}}}}, Operations: []ahptypes.ChangesetOperation{{Id: "reject", Label: "Reject", Confirmation: &prompt, Status: ahptypes.ChangesetOperationStatusIdle, Scopes: []ahptypes.ChangesetOperationScope{ahptypes.ChangesetOperationScopeChangeset, ahptypes.ChangesetOperationScopeResource}}}}}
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
	d.wait("session", `!!document.querySelector('#sessions button')`)
	d.click("#sessions button")
	d.wait("files enabled", `!document.getElementById('session-files').disabled`)
	if d.script(`return !document.getElementById('advanced-panel').open&&document.getElementById('session-files').closest('#advanced-panel')!==null&&document.getElementById('session-changes').closest('#advanced-panel')!==null;`) != true {
		t.Fatal("files controls must stay collapsed by default")
	}
	d.script(`document.getElementById('advanced-panel').open=true;document.getElementById('draft').value='FILES_PRIVATE_DRAFT';document.getElementById('draft').dispatchEvent(new Event('input',{bubbles:true}));`)
	d.click("#session-files")
	d.wait("file list", `document.querySelectorAll('.file-row').length===2&&document.querySelectorAll('.file-folder').length===2&&document.getElementById('dialog-title').textContent==='File explorer'`)
	d.script(`window.__escape=Array.from(document.querySelectorAll('.file-row')).find(r=>r.querySelector('.file-name').textContent==='escape.txt').querySelector('input');window.__escape.click();Array.from(document.querySelectorAll('.files-panel button')).find(b=>b.textContent==='Download selected').click();`)
	d.wait("symlink escape rejected", `document.querySelector('.files-status').textContent.includes('Access denied')`)
	b.mu.Lock()
	escapedReads := b.reads
	b.mu.Unlock()
	if escapedReads != 0 {
		t.Fatal("symlink escape was read")
	}
	d.script(`window.__escape.click();`)
	d.click(`.file-open[title="a.txt"]`)
	d.wait("filename opens contents", `document.querySelector('.workspace-file-text')?.textContent==='changed'`)
	if d.script(`return !document.querySelector('.file-row input[title="a.txt"]').checked&&document.querySelector('.file-selection-count').textContent==='0 selected';`) != true {
		t.Fatal("opening filename changed selection")
	}
	d.script(`Array.from(document.querySelectorAll('.workspace-preview button')).find(b=>b.textContent==='Close file').click();`)
	d.script(`window.__blobDownload=null;const create=URL.createObjectURL;URL.createObjectURL=function(blob){window.__downloadBlob=blob;return create.call(URL,blob);};const original=HTMLAnchorElement.prototype.click;HTMLAnchorElement.prototype.click=function(){if(this.href.startsWith('blob:')){const name=this.download;window.__downloadBlob.arrayBuffer().then(bytes=>{window.__blobDownload={name,bytes:Array.from(new Uint8Array(bytes))};});}else original.call(this);};const row=Array.from(document.querySelectorAll('.file-row')).find(r=>r.querySelector('.file-name').textContent==='a.txt');row.querySelector('input').click();Array.from(document.querySelectorAll('.files-panel button')).find(b=>b.textContent==='Download selected').click();`)
	d.wait("single file download", `window.__blobDownload?.name==='a.txt'&&new TextDecoder().decode(Uint8Array.from(window.__blobDownload.bytes))==='changed'`)
	d.script(`window.__keptA=Array.from(document.querySelectorAll('.file-row')).find(r=>r.querySelector('.file-name').textContent==='a.txt');window.__nested=document.querySelector('summary[title="nested"]');window.__nested.click();`)
	d.wait("nested tree folder", `document.querySelectorAll('.file-row').length===4&&!!document.querySelector('.file-children .file-children .file-row')`)
	if d.script(`return Array.from(document.querySelectorAll('.file-row')).every(row=>{const name=row.querySelector('.file-name'),button=row.querySelector('.file-open'),check=row.querySelector('input');const b=button.getBoundingClientRect(),c=check.getBoundingClientRect();return getComputedStyle(name).whiteSpace==='nowrap'&&c.left>=b.right&&Math.abs((b.top+b.bottom)/2-(c.top+c.bottom)/2)<2;})&&document.querySelector('.files-tree').scrollWidth<=document.querySelector('.files-tree').clientWidth+2;`) != true {
		t.Fatal("file rows wrapped or checkbox is not beside filename")
	}
	d.script(`document.querySelector('.file-children .file-children .file-row input').click();window.__nested.click();`)
	if d.script(`return window.__keptA.isConnected&&window.__keptA.querySelector('input').checked&&document.querySelector('.file-selection-count').textContent==='2 selected'&&!window.__nested.parentElement.open;`) != true {
		t.Fatal("tree collapse lost sibling or selection")
	}
	d.script(`window.__nested.focus();window.__nested.dispatchEvent(new KeyboardEvent('keydown',{key:'ArrowRight',bubbles:true}));`)
	d.wait("keyboard tree expansion", `window.__nested.parentElement.open&&document.querySelector('.file-children .file-children input').checked`)
	b.mu.Lock()
	lists := b.lists
	b.mu.Unlock()
	if lists != 2 {
		t.Fatal("folder reexpansion fetched duplicate listings")
	}
	d.script(`window.__blobDownload=null;Array.from(document.querySelectorAll('.files-panel button')).find(b=>b.textContent==='Download selected').click();`)
	d.wait("selected ZIP download", `window.__blobDownload?.name==='selected-files.zip'&&window.__blobDownload.bytes[0]===80&&window.__blobDownload.bytes[1]===75`)
	d.click("#dialog-close")
	if d.script(`return document.activeElement.id==='session-files'&&document.getElementById('draft').value==='FILES_PRIVATE_DRAFT';`) != true {
		t.Fatal("explorer close lost focus or draft")
	}
	d.click("#session-changes")
	d.wait("changes loaded", `!!document.querySelector('.change-file')&&document.getElementById('dialog-title').textContent==='Review changes'`)
	d.script(`document.querySelector('.change-file button').click();`)
	d.wait("before after", `document.querySelectorAll('.change-content').length===2`)
	if d.script(`return document.querySelectorAll('.change-previews script').length===0&&document.querySelector('.change-content').textContent==='baseline <script>literal</script>'&&document.querySelectorAll('.change-content')[1].textContent==='changed <script>literal</script>'&&document.querySelector('.files-panel').textContent.includes('Host says: confirm rejecting the fixture edit.');`) != true {
		t.Fatal("unsafe or incorrect review")
	}
	b.mu.Lock()
	count := b.invokes
	b.mu.Unlock()
	if count != 0 {
		t.Fatal("review mutated fixture")
	}
	d.script(`window.__perFile=document.querySelector('.files-panel > div:last-child > div:nth-child(2)');const boxes=Array.from(document.querySelectorAll('.files-panel fieldset'));window.__fileBox=boxes.find(f=>f.querySelector('legend').textContent==='Reject file');`)
	if d.script(`return !!window.__fileBox&&window.__fileBox.querySelector('button').disabled;`) != true {
		t.Fatal("missing explicit confirmation")
	}
	d.script(`window.__fileBox.querySelector('input').click();window.__fileBox.querySelector('button').click();`)
	d.wait("tracked submission", `document.querySelector('.files-status').textContent.includes('Submitted to host')`)
	d.script(`Array.from(document.querySelectorAll('.files-panel button')).find(b=>b.textContent==='Refresh changes').click();`)
	d.wait("authoritative removal", `document.querySelector('.files-panel').textContent.includes('No changed files.')`)
	d.command("POST", "/window/rect", map[string]int{"width": 390, "height": 844}, nil)
	if d.script(`return document.getElementById('dialog').scrollWidth<=document.getElementById('dialog').clientWidth+2&&document.querySelector('.change-previews')===null;`) != true {
		t.Fatal("mobile dialog overflow")
	}
	d.command("POST", "/window/rect", map[string]int{"width": 1200, "height": 900}, nil)
	d.click("#dialog-close")
	if d.script(`return document.getElementById('draft').value==='FILES_PRIVATE_DRAFT'&&document.activeElement.id==='session-changes';`) != true {
		t.Fatal("dialog changed draft or lost focus")
	}
	data, err := os.ReadFile(filepath.Join(root, "a.txt"))
	if err != nil || string(data) != "baseline" {
		t.Fatal("fixture rejection did not restore baseline")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.invokes != 1 || len(b.unexpected) != 0 {
		t.Fatal("duplicate or unexpected host operations")
	}
}
