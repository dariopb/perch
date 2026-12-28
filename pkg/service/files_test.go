package service

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestSessionFilePathContainment(t *testing.T) {
	for _, p := range []string{"../secret", "a/../b", "/etc/passwd", "a\\b", "a//b", "a/./b", "x\x00", "a/"} {
		if relativeFile(p) {
			t.Fatalf("accepted invalid path %q", p)
		}
	}
	for _, p := range []string{"", "notes #%.txt", "dir/file.txt", "https:filename"} {
		if !relativeFile(p) {
			t.Fatal("valid relative path rejected")
		}
	}
	for _, u := range []string{"file:///work-other/a", "file:///work/../secret", "file:///work/%2e%2e/secret", "file://other/work/a", "https://example/work/a", "file:///work/a?query", "file:///work/a#fragment"} {
		if containedURI("file:///work", u) {
			t.Fatal("escaped canonical root")
		}
	}
	if !containedURI("file:///work", "file:///work/notes%20%23%25.txt") {
		t.Fatal("encoded file not contained")
	}
}
func TestSessionFilesBoundDownloadsAndSymlinkEscapes(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one", "two")
	session := model.Handle(testSessionURI)
	ctx := context.Background()
	b.mu.Lock()
	b.sessions["one"][testSessionURI].WorkingDirectories = []string{"file:///work"}
	b.mu.Unlock()
	reads := 0
	oversized := false
	b.requestHook = func(_ context.Context, host, method string, params, out any) error {
		if host != "one" {
			t.Fatal("wrong host")
		}
		switch method {
		case "resourceResolve":
			p := params.(ahptypes.ResourceResolveParams)
			typ := ahptypes.ResourceTypeFile
			u := p.Uri
			if u == "file:///work" {
				typ = ahptypes.ResourceTypeDirectory
			}
			if u == "file:///work/escape" {
				u = "file:///other/private"
			}
			v := ahptypes.ResourceResolveResult{Uri: u, Type: typ}
			if oversized {
				n := int64(maxToolContentBytes + 1)
				v.Size = &n
			}
			*out.(*ahptypes.ResourceResolveResult) = v
		case "resourceList":
			*out.(*ahptypes.ResourceListResult) = ahptypes.ResourceListResult{Entries: []ahptypes.DirectoryEntry{{Name: "a.txt", Type: "file"}, {Name: "../private", Type: "file"}}}
		case "resourceRead":
			reads++
			*out.(*ahptypes.ResourceReadResult) = ahptypes.ResourceReadResult{Data: "fixture", Encoding: ahptypes.ContentEncodingUtf8}
		default:
			t.Fatal("unexpected request")
		}
		return nil
	}
	entries, err := s.Files(ctx, "one", session, model.FileSelection{})
	if err != nil || len(entries) != 1 {
		t.Fatal("directory filtering failed", err)
	}
	preview, err := s.FileContent(ctx, "one", session, model.FileSelection{Path: "a.txt"})
	if err != nil || preview.Label != "a.txt" || !strings.HasPrefix(preview.ContentType, "text/plain") {
		t.Fatal("scoped file preview failed", err)
	}
	beforePreview := reads
	for _, in := range []model.FileSelection{{Path: "escape"}, {Path: "../private"}, {Path: ""}, {Path: "a.txt", Paths: []string{"a.txt"}}, {Root: 1, Path: "a.txt"}} {
		if _, err := s.FileContent(ctx, "one", session, in); err == nil {
			t.Fatal("invalid file opened")
		}
	}
	if reads != beforePreview {
		t.Fatal("invalid preview reached resourceRead")
	}
	data, name, err := s.FilesDownload(ctx, "one", session, model.FileSelection{Paths: []string{"a.txt"}})
	if err != nil || name != "a.txt" || string(data) != "fixture" {
		t.Fatal("single download failed", err)
	}
	data, name, err = s.FilesDownload(ctx, "one", session, model.FileSelection{Paths: []string{"a.txt", "dir/b.txt"}})
	if err != nil || name != "selected-files.zip" {
		t.Fatal("zip failed", err)
	}
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(z.File) != 2 {
		t.Fatal("invalid zip")
	}
	r, _ := z.File[1].Open()
	content, _ := io.ReadAll(r)
	r.Close()
	if z.File[1].Name != "dir/b.txt" || string(content) != "fixture" {
		t.Fatal("wrong zip content")
	}
	before := reads
	for _, paths := range [][]string{{"escape"}, {"../secret"}, {"a.txt", "a.txt"}, make([]string, 33), {}} {
		if _, _, err := s.FilesDownload(ctx, "one", session, model.FileSelection{Paths: paths}); err == nil {
			t.Fatal("invalid selection accepted")
		}
	}
	// A duplicate may cause an authorized first read but never return a partial ZIP.
	if reads > before+1 {
		t.Fatal("escaped resource was read")
	}
	oversized = true
	before = reads
	if _, _, err = s.FilesDownload(ctx, "one", session, model.FileSelection{Paths: []string{"a.txt"}}); err == nil || reads != before {
		t.Fatal("oversized resource read")
	}
	if _, err = s.Files(ctx, "two", session, model.FileSelection{}); err == nil {
		t.Fatal("unadvertised root accepted")
	}
}

type changesFake struct {
	*fakeBackend
	lock  sync.Mutex
	state ahptypes.ChangesetState
}

func (b *changesFake) Changeset(_ context.Context, host, uri string) (*ahptypes.ChangesetState, error) {
	b.lock.Lock()
	defer b.lock.Unlock()
	if host != "one" || uri != "ahp-changeset:/fixture" {
		return nil, model.Err("not_found", "")
	}
	v := detached(b.state)
	return &v, nil
}
func TestChangesOperationsScopedStaleConfirmedAndNoRetry(t *testing.T) {
	base := newFakeBackend()
	b := &changesFake{fakeBackend: base}
	s, err := New(Options{Backend: b, RequestTimeout: time.Second, OperationTimeout: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	for _, id := range []string{"one", "two"} {
		base.seed(id, id)
		disabled := false
		if _, err := s.Register(context.Background(), model.HostInput{ID: id, Endpoint: "wss://" + id + ".example/ahp", Enabled: &disabled}); err != nil {
			t.Fatal(err)
		}
		if err := s.Connect(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	session := model.Handle(testSessionURI)
	base.mu.Lock()
	base.sessions["one"][testSessionURI].Changesets = []ahptypes.Changeset{{Label: "Fixture changes", UriTemplate: "ahp-changeset:/fixture"}}
	base.mu.Unlock()
	nonce := "v1"
	confirmation := ahptypes.NewStringOrMarkdownPlain("Host confirmation")
	b.state = ahptypes.ChangesetState{Status: ahptypes.ChangesetStatusReady, Files: []ahptypes.ChangesetFile{{Id: "file:///work/a.txt", Nonce: &nonce, Meta: map[string]json.RawMessage{"secret": json.RawMessage(`"private"`)}, Edit: ahptypes.FileEdit{After: &ahptypes.FileEditSide{Uri: "file:///work/a.txt", Content: ahptypes.ContentRef{Uri: "immutable:/after"}}}}}, Operations: []ahptypes.ChangesetOperation{{Id: "reject", Label: "Reject", Status: ahptypes.ChangesetOperationStatusIdle, Confirmation: &confirmation, Scopes: []ahptypes.ChangesetOperationScope{ahptypes.ChangesetOperationScopeResource}}}}
	view, err := s.Changes(ctx, "one", session, model.ChangeSelection{})
	if err != nil || view.State.Files[0].Meta != nil {
		t.Fatal("changes projection failed", err)
	}
	contentReads := 0
	base.requestHook = func(_ context.Context, host, method string, params, out any) error {
		p, ok := params.(ahptypes.ResourceReadParams)
		if !ok || method != "resourceRead" || host != "one" || p.Uri != "immutable:/after" {
			t.Fatal("unscoped change content read")
		}
		contentReads++
		mime := "text/plain"
		*out.(*ahptypes.ResourceReadResult) = ahptypes.ResourceReadResult{Data: "fixture", Encoding: ahptypes.ContentEncodingUtf8, ContentType: &mime}
		return nil
	}
	preview := model.ChangeSelection{File: "file:///work/a.txt", Side: "after", Revision: view.Revision}
	if _, err := s.ChangeContent(ctx, "one", session, preview); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []model.ChangeSelection{{File: preview.File, Side: "after", Revision: "stale"}, {File: "file:///etc/passwd", Side: "after", Revision: view.Revision}, {File: preview.File, Side: "before", Revision: view.Revision}, {File: preview.File, Side: "unknown", Revision: view.Revision}} {
		if _, err := s.ChangeContent(ctx, "one", session, bad); err == nil {
			t.Fatal("unauthorized change content accepted")
		}
	}
	if contentReads != 1 {
		t.Fatal("invalid content selection reached backend")
	}
	calls := 0
	base.requestHook = func(_ context.Context, host, method string, params, out any) error {
		if method != "invokeChangesetOperation" {
			t.Fatal("unexpected mutation")
		}
		p := params.(ahptypes.InvokeChangesetOperationParams)
		target := p.Target.Value.(*ahptypes.ChangesetOperationResourceTarget)
		if host != "one" || p.Channel != "ahp-changeset:/fixture" || target.Resource != "file:///work/a.txt" || target.Nonce == nil || *target.Nonce != "v1" {
			t.Fatal("incorrect observed target")
		}
		b.lock.Lock()
		calls++
		b.state.Files = nil
		b.lock.Unlock()
		return nil
	}
	in := model.ChangeSelection{File: "file:///work/a.txt", Revision: view.Revision, Operation: "reject", Confirmed: true}
	b.lock.Lock()
	v2 := "v2"
	b.state.Files[0].Nonce = &v2
	b.lock.Unlock()
	staleRaw, _ := json.Marshal(in)
	if _, err := s.Execute(ctx, model.Command{HostID: "one", Session: session, Kind: "changeset.invoke", Body: staleRaw}); model.ErrorCode(err) != "conflict" {
		t.Fatal("changed nonce did not fence review")
	}
	b.lock.Lock()
	b.state.Files[0].Nonce = &nonce
	b.lock.Unlock()
	for _, bad := range []model.ChangeSelection{{File: in.File, Revision: in.Revision, Operation: "reject"}, {File: in.File, Revision: "stale", Operation: "reject", Confirmed: true}, {File: in.File, Revision: in.Revision, Operation: "accept", Confirmed: true}, {Revision: in.Revision, Operation: "reject", Confirmed: true}, {File: "other", Revision: in.Revision, Operation: "reject", Confirmed: true}} {
		raw, _ := json.Marshal(bad)
		if _, err := s.Execute(ctx, model.Command{HostID: "one", Session: session, Kind: "changeset.invoke", Body: raw}); err == nil {
			t.Fatal("invalid operation accepted")
		}
	}
	raw, _ := json.Marshal(in)
	cmd := model.Command{Principal: "fixture", IdempotencyKey: "once", HostID: "one", Session: session, Kind: "changeset.invoke", Body: raw}
	op, err := s.Execute(ctx, cmd)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		op, _ = s.Operation("fixture", op.ID)
		if op.State != "pending" {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if op.State != "confirmed" {
		t.Fatal("authoritative removal not confirmed", op.State)
	}
	if _, err = s.Execute(ctx, cmd); err != nil {
		t.Fatal(err)
	}
	b.lock.Lock()
	count := calls
	b.lock.Unlock()
	if count != 1 {
		t.Fatal("invocation retried")
	}
	for _, tc := range []struct{ mode, want string }{{"rpc-error", "failed"}, {"stream-error", "failed"}, {"accepted-only", "unknown"}} {
		t.Run(tc.mode, func(t *testing.T) {
			b.lock.Lock()
			b.state = detached(view.State)
			b.lock.Unlock()
			base.mu.Lock()
			base.requestHook = func(_ context.Context, _ string, method string, _ any, _ any) error {
				if method != "invokeChangesetOperation" {
					return model.Err("unsupported", "")
				}
				b.lock.Lock()
				calls++
				if tc.mode == "stream-error" {
					b.state.Operations[0].Status = ahptypes.ChangesetOperationStatusError
				}
				b.lock.Unlock()
				if tc.mode == "rpc-error" {
					return model.Err("upstream_error", "Fixture error")
				}
				return nil
			}
			base.mu.Unlock()
			fresh, err := s.Changes(ctx, "one", session, model.ChangeSelection{})
			if err != nil {
				t.Fatal(err)
			}
			decision := in
			decision.Revision = fresh.Revision
			raw, _ := json.Marshal(decision)
			next := cmd
			next.IdempotencyKey = tc.mode
			next.Body = raw
			b.lock.Lock()
			before := calls
			b.lock.Unlock()
			op, err := s.Execute(ctx, next)
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) {
				op, _ = s.Operation("fixture", op.ID)
				if op.State != "pending" {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if op.State != tc.want {
				t.Fatalf("outcome %s, want %s", op.State, tc.want)
			}
			if _, err := s.Execute(ctx, next); err != nil {
				t.Fatal(err)
			}
			b.lock.Lock()
			after := calls
			b.lock.Unlock()
			if after != before+1 {
				t.Fatal("invocation retried")
			}
		})
	}
}
