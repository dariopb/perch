package service

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"mime"
	"net/url"
	"path"
	"strings"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type ChangesetBackend interface {
	Changeset(context.Context, string, string) (*ahptypes.ChangesetState, error)
}

func relativeFile(p string) bool {
	if len(p) > 4096 || strings.ContainsAny(p, "\\\x00\r\n") || strings.HasPrefix(p, "/") {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." || part == "." || part == "" && p != "" {
			return false
		}
	}
	return true
}
func containedURI(root, target string) bool {
	r, e := url.Parse(root)
	if e != nil {
		return false
	}
	t, e := url.Parse(target)
	return e == nil && strings.HasPrefix(r.Path, "/") && path.Clean(r.Path) == r.Path && path.Clean(t.Path) == t.Path && r.User == nil && t.User == nil && r.Scheme == "file" && t.Scheme == r.Scheme && r.Host == t.Host && r.RawQuery == "" && t.RawQuery == "" && r.Fragment == "" && t.Fragment == "" && (t.Path == r.Path || strings.HasPrefix(t.Path, strings.TrimSuffix(r.Path, "/")+"/"))
}

// Resolve both ends on the host, rejecting symlink escapes. No local filesystem
// operations occur here. Hosts remain responsible for safe opens against races.
func (s *Service) workspace(ctx context.Context, host, session string, in model.FileSelection) (*hostState, uint64, uint64, ahptypes.ResourceResolveResult, error) {
	var zero ahptypes.ResourceResolveResult
	if !relativeFile(in.Path) || in.Root < 0 {
		return nil, 0, 0, zero, commandInvalid("Invalid relative path")
	}
	p, err := s.Session(ctx, host, session)
	if err != nil {
		return nil, 0, 0, zero, err
	}
	if p.Stale || in.Root >= len(p.WorkingDirectories) {
		return nil, 0, 0, zero, model.Err("not_found", "Working directory unavailable")
	}
	root := p.WorkingDirectories[in.Root]
	if strings.HasPrefix(root, "/") {
		root = (&url.URL{Scheme: "file", Path: root}).String()
	}
	u, err := url.Parse(root)
	if err != nil || u.Scheme != "file" || u.Host != "" || !strings.HasPrefix(u.Path, "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, 0, 0, zero, model.Err("unsupported", "Working directory is not a file resource")
	}
	s.mu.Lock()
	h, err := s.availableLocked(host)
	if err != nil {
		s.unlockAndEmit()
		return nil, 0, 0, zero, err
	}
	generation, epoch := h.host.Generation, h.epoch
	s.unlockAndEmit()
	resolve := func(uri string) (ahptypes.ResourceResolveResult, error) {
		var out ahptypes.ResourceResolveResult
		follow := true
		err := s.opts.Backend.Request(ctx, host, "resourceResolve", ahptypes.ResourceResolveParams{Channel: ahptypes.RootResourceURI, Uri: uri, FollowSymlinks: &follow}, &out)
		return out, safe(err)
	}
	r, err := resolve(root)
	if err != nil {
		return nil, 0, 0, zero, err
	}
	if r.Type != ahptypes.ResourceTypeDirectory {
		return nil, 0, 0, zero, model.Err("not_found", "Working directory unavailable")
	}
	u.Path = path.Join(u.Path, in.Path)
	u.RawPath = ""
	t, err := resolve(u.String())
	if err != nil {
		return nil, 0, 0, zero, err
	}
	if !containedURI(r.Uri, t.Uri) {
		return nil, 0, 0, zero, model.Err("forbidden", "Resource is outside session working directory")
	}
	return h, generation, epoch, t, nil
}
func (s *Service) filesCurrent(host string, h *hostState, generation, epoch uint64) error {
	s.mu.Lock()
	defer s.unlockAndEmit()
	if s.hosts[host] != h || h.host.Generation != generation || h.epoch != epoch || h.host.Status != "connected" {
		return model.Err("host_unavailable", "Host changed")
	}
	return nil
}
func (s *Service) Files(ctx context.Context, host, session string, in model.FileSelection) ([]ahptypes.DirectoryEntry, error) {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	ctx, cancel := s.requestContext(ctx)
	defer cancel()
	h, g, e, t, err := s.workspace(ctx, host, session, in)
	if err != nil {
		return nil, err
	}
	if t.Type != ahptypes.ResourceTypeDirectory {
		return nil, commandInvalid("Not a directory")
	}
	var out ahptypes.ResourceListResult
	if err := s.opts.Backend.Request(ctx, host, "resourceList", ahptypes.ResourceListParams{Channel: ahptypes.RootResourceURI, Uri: t.Uri}, &out); err != nil {
		return nil, safe(err)
	}
	if err := s.filesCurrent(host, h, g, e); err != nil {
		return nil, err
	}
	if len(out.Entries) > 2048 {
		return nil, model.Err("limit_exceeded", "Directory exceeds 2048 entries")
	}
	entries := []ahptypes.DirectoryEntry{}
	for _, v := range out.Entries {
		if v.Name != "" && relativeFile(v.Name) && !strings.Contains(v.Name, "/") && (v.Type == "file" || v.Type == "directory") {
			entries = append(entries, v)
		}
	}
	return publicProjection(entries), nil
}

// FileContent reads only a relative regular file under the selected session root.
func (s *Service) FileContent(ctx context.Context, host, session string, in model.FileSelection) (model.ToolContent, error) {
	if in.Path == "" || len(in.Paths) != 0 {
		return model.ToolContent{}, commandInvalid("Select a single file")
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	ctx, cancel := s.requestContext(ctx)
	defer cancel()
	h, g, e, t, err := s.workspace(ctx, host, session, in)
	if err != nil {
		return model.ToolContent{}, err
	}
	if t.Type != ahptypes.ResourceTypeFile {
		return model.ToolContent{}, commandInvalid("Only regular files can be opened")
	}
	value, err := s.readReferencedContent(ctx, host, h, g, e, t.Uri, t.ContentType, t.Size)
	if err != nil {
		return model.ToolContent{}, err
	}
	if value.ContentType == "application/octet-stream" {
		if guessed := mime.TypeByExtension(path.Ext(in.Path)); guessed != "" {
			value.ContentType = guessed
		}
	}
	value.Label = path.Base(in.Path)
	return value, nil
}
func (s *Service) FilesDownload(ctx context.Context, host, session string, in model.FileSelection) ([]byte, string, error) {
	if len(in.Paths) == 0 || len(in.Paths) > 32 {
		return nil, "", commandInvalid("Select 1 to 32 files")
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	ctx, cancel := s.requestContext(ctx)
	defer cancel()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	total := 0
	seen := map[string]bool{}
	for _, p := range in.Paths {
		if p == "" || !relativeFile(p) || seen[p] {
			return nil, "", commandInvalid("Invalid file selection")
		}
		seen[p] = true
	}
	var single []byte
	for _, p := range in.Paths {
		in.Path = p
		h, g, e, t, err := s.workspace(ctx, host, session, in)
		if err != nil {
			return nil, "", err
		}
		if t.Type != ahptypes.ResourceTypeFile {
			return nil, "", commandInvalid("Only regular files can be downloaded")
		}
		content, err := s.readReferencedContent(ctx, host, h, g, e, t.Uri, t.ContentType, t.Size)
		if err != nil {
			return nil, "", err
		}
		data, err := base64.StdEncoding.DecodeString(content.Data)
		if err != nil {
			return nil, "", model.Err("upstream_error", "Invalid file data")
		}
		total += len(data)
		if total > 16<<20 {
			return nil, "", model.Err("limit_exceeded", "Selection exceeds 16 MiB")
		}
		if len(in.Paths) == 1 {
			single = data
		} else {
			entry, err := writer.Create(p)
			if err != nil {
				return nil, "", err
			}
			if _, err = entry.Write(data); err != nil {
				return nil, "", err
			}
		}
	}
	if len(in.Paths) == 1 {
		return single, path.Base(in.Paths[0]), nil
	}
	if err := writer.Close(); err != nil {
		return nil, "", err
	}
	return buffer.Bytes(), "selected-files.zip", nil
}
func (s *Service) changes(ctx context.Context, host, session string, index int) (model.ChangesView, string, error) {
	p, err := s.Session(ctx, host, session)
	if err != nil {
		return model.ChangesView{}, "", err
	}
	if p.Stale || index < 0 || index >= len(p.Changesets) {
		return model.ChangesView{}, "", model.Err("not_found", "Changeset unavailable")
	}
	uri := p.Changesets[index].UriTemplate
	if !strings.HasPrefix(uri, "ahp-changeset:/") || strings.ContainsAny(uri, "{}\x00\r\n") {
		return model.ChangesView{}, "", model.Err("unsupported", "Only static session changesets are supported")
	}
	b, ok := s.opts.Backend.(ChangesetBackend)
	if !ok {
		return model.ChangesView{}, "", model.Err("unsupported", "Changesets unavailable")
	}
	s.mu.Lock()
	h, err := s.availableLocked(host)
	if err != nil {
		s.unlockAndEmit()
		return model.ChangesView{}, "", err
	}
	g, e := h.host.Generation, h.epoch
	s.unlockAndEmit()
	state, err := b.Changeset(ctx, host, uri)
	if err != nil {
		return model.ChangesView{}, "", safe(err)
	}
	if state == nil {
		return model.ChangesView{}, "", model.Err("not_found", "Changeset unavailable")
	}
	if err = s.filesCurrent(host, h, g, e); err != nil {
		return model.ChangesView{}, "", err
	}
	s.mu.Lock()
	latest := h.sessions[session]
	associated := index < len(latest.Changesets) && latest.Changesets[index].UriTemplate == uri && !latest.Stale
	s.unlockAndEmit()
	if !associated {
		return model.ChangesView{}, "", model.Err("conflict", "Changeset association changed")
	}
	clean := publicProjection(*state)
	raw, _ := json.Marshal(struct {
		URI               string
		Generation, Epoch uint64
		State             ahptypes.ChangesetState
	}{uri, g, e, clean})
	hash := sha256.Sum256(raw)
	return model.ChangesView{Revision: hex.EncodeToString(hash[:]), State: clean}, uri, nil
}
func (s *Service) Changes(ctx context.Context, host, session string, in model.ChangeSelection) (model.ChangesView, error) {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	ctx, cancel := s.requestContext(ctx)
	defer cancel()
	v, _, err := s.changes(ctx, host, session, in.Changeset)
	return v, err
}
func (s *Service) ChangeContent(ctx context.Context, host, session string, in model.ChangeSelection) (model.ToolContent, error) {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	ctx, cancel := s.requestContext(ctx)
	defer cancel()
	v, _, err := s.changes(ctx, host, session, in.Changeset)
	if err != nil {
		return model.ToolContent{}, err
	}
	if v.Revision != in.Revision {
		return model.ToolContent{}, model.Err("conflict", "Changes changed; refresh review")
	}
	for _, f := range v.State.Files {
		if f.Id == in.File {
			var side *ahptypes.FileEditSide
			if in.Side == "before" {
				side = f.Edit.Before
			} else if in.Side == "after" {
				side = f.Edit.After
			} else {
				return model.ToolContent{}, commandInvalid("Invalid edit side")
			}
			if side == nil {
				return model.ToolContent{}, model.Err("not_found", "No content on this side")
			}
			s.mu.Lock()
			h, err := s.availableLocked(host)
			if err != nil {
				s.unlockAndEmit()
				return model.ToolContent{}, err
			}
			g, e := h.host.Generation, h.epoch
			s.unlockAndEmit()
			return s.readReferencedContent(ctx, host, h, g, e, side.Content.Uri, side.Content.ContentType, side.Content.SizeHint)
		}
	}
	return model.ToolContent{}, model.Err("not_found", "Changed file unavailable")
}
func (s *Service) prepareChange(ctx context.Context, c model.Command, in *model.ChangeSelection) (prepared, error) {
	if c.Chat != "" || c.Target != "" || !in.Confirmed || in.Side != "" || (in.Operation != "accept" && in.Operation != "reject") {
		return prepared{}, commandInvalid("Explicit confirmation and advertised accept/reject required")
	}
	session, err := s.Session(ctx, c.HostID, c.Session)
	if err != nil {
		return prepared{}, err
	}
	if session.Stale || session.Lifecycle != ahptypes.SessionLifecycleReady || session.Status&^(ahptypes.SessionStatusIsRead|ahptypes.SessionStatusIsArchived) != ahptypes.SessionStatusIdle {
		return prepared{}, model.Err("conflict", "Session must be idle before reviewing changes")
	}
	v, uri, err := s.changes(ctx, c.HostID, c.Session, in.Changeset)
	if err != nil {
		return prepared{}, err
	}
	if v.Revision != in.Revision || v.State.Status != ahptypes.ChangesetStatusReady || len(v.State.Files) == 0 {
		return prepared{}, model.Err("conflict", "Changes changed or are not ready; refresh review")
	}
	for _, f := range v.State.Files {
		if f.Status != nil && *f.Status&ahptypes.ChangesetFileStatusEditing != 0 {
			return prepared{}, model.Err("conflict", "Host reports ongoing file edits")
		}
	}
	scope := ahptypes.ChangesetOperationScopeChangeset
	if in.File != "" {
		scope = ahptypes.ChangesetOperationScopeResource
	}
	allowed := false
	for _, op := range v.State.Operations {
		if op.Id == in.Operation && op.Status == ahptypes.ChangesetOperationStatusIdle {
			for _, sc := range op.Scopes {
				if sc == scope {
					allowed = true
				}
			}
		}
	}
	if !allowed {
		return prepared{}, model.Err("unsupported", "Operation is not currently advertised and idle")
	}
	params := ahptypes.InvokeChangesetOperationParams{Channel: uri, OperationId: in.Operation}
	if in.File != "" {
		found := false
		for _, f := range v.State.Files {
			if f.Id == in.File {
				found = true
				params.Target = &ahptypes.ChangesetOperationTarget{Value: &ahptypes.ChangesetOperationResourceTarget{Kind: "resource", Resource: f.Id, Nonce: f.Nonce}}
			}
		}
		if !found {
			return prepared{}, model.Err("not_found", "Changed file unavailable")
		}
	}
	return prepared{channel: uri, method: "invokeChangesetOperation", params: params, change: in}, nil
}
