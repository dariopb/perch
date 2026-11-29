package ahphost

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// ResourceHandler serves the connection-level `resource*` commands.
type ResourceHandler interface {
	Handle(method string, params json.RawMessage) (any, error)
}

// LocalFiles serves host-local `file:` resources. Clients use it to browse
// for a working directory and to open files the agent touched. Writes are
// refused: zot edits files itself, through its own tools.
type LocalFiles struct {
	// Roots, when non-empty, restricts access to these directories.
	Roots []string
	// MaxRead caps a single read (default 16 MiB).
	MaxRead int64
}

// Handle implements ResourceHandler.
func (l *LocalFiles) Handle(method string, raw json.RawMessage) (any, error) {
	switch method {
	case "resourceRead":
		p, err := decode[ahptypes.ResourceReadParams](raw)
		if err != nil {
			return nil, err
		}
		return l.read(p)
	case "resourceList":
		p, err := decode[ahptypes.ResourceListParams](raw)
		if err != nil {
			return nil, err
		}
		return l.list(p.Uri)
	case "resourceResolve":
		p, err := decode[ahptypes.ResourceResolveParams](raw)
		if err != nil {
			return nil, err
		}
		return l.resolve(p.Uri, p.FollowSymlinks == nil || *p.FollowSymlinks)
	case "resourceMkdir":
		p, err := decode[ahptypes.ResourceMkdirParams](raw)
		if err != nil {
			return nil, err
		}
		path, err := l.path(p.Uri)
		if err != nil {
			return nil, err
		}
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return nil, Errorf(ahptypes.ErrorCodeAlreadyExists, "Not a directory: "+p.Uri)
		}
		if err := os.MkdirAll(path, 0o755); err != nil {
			return nil, fsError(err)
		}
		return struct{}{}, nil
	}
	return nil, Errorf(ahptypes.ErrorCodePermissionDenied, method+" is not supported by this host")
}

// FileURIToPath converts an absolute file: URI or local path to a local path.
func FileURIToPath(uri string) (string, error) {
	if !strings.HasPrefix(uri, "file:") {
		if filepath.IsAbs(uri) {
			return filepath.Clean(uri), nil
		}
		return "", invalidParams("Expected an absolute local path or file: URI: " + uri)
	}
	u, err := url.Parse(uri)
	if err != nil {
		return "", invalidParams("malformed URI: " + uri)
	}
	if u.Host != "" && u.Host != "localhost" {
		return "", invalidParams("remote file URIs are not supported: " + uri)
	}
	if u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil || strings.ContainsRune(u.Path, '\x00') {
		return "", invalidParams("Expected an absolute file: URI without query or fragment: " + uri)
	}
	p := u.Path
	if runtime.GOOS == "windows" {
		p = strings.TrimPrefix(p, "/")
		p = filepath.FromSlash(p)
	}
	if !filepath.IsAbs(p) {
		return "", invalidParams("Expected an absolute file: URI: " + uri)
	}
	return filepath.Clean(p), nil
}

// PathToFileURI converts a local absolute path to a file: URI.
func PathToFileURI(path string) URI {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return (&url.URL{Scheme: "file", Path: p}).String()
}

func (l *LocalFiles) path(uri string) (string, error) {
	if !strings.HasPrefix(uri, "file:") {
		return "", Errorf(ahptypes.ErrorCodeNotFound, "Only file: resources are served: "+uri)
	}
	p, err := FileURIToPath(uri)
	if err != nil {
		return "", err
	}
	p = filepath.Clean(p)
	if len(l.Roots) == 0 {
		return p, nil
	}
	// Check both the lexical path and its symlink target. For mkdir, resolve
	// the nearest existing ancestor so a missing child cannot bypass Roots.
	real, err := realPathForAccess(p)
	if err != nil {
		return "", fsError(err)
	}
	for _, root := range l.Roots {
		root, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		realRoot, err := filepath.EvalSymlinks(root)
		if err == nil && within(root, p) && within(realRoot, real) {
			return p, nil
		}
	}
	return "", Errorf(ahptypes.ErrorCodePermissionDenied, "Outside the allowed roots: "+uri)
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func realPathForAccess(path string) (string, error) {
	real, err := filepath.EvalSymlinks(path)
	if err == nil {
		return real, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	// Do not treat a dangling link as an ordinary missing child.
	if info, statErr := os.Lstat(path); statErr == nil && info.Mode()&fs.ModeSymlink != 0 {
		return "", err
	}
	parent := filepath.Dir(path)
	if parent == path {
		return "", err
	}
	real, err = realPathForAccess(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(real, filepath.Base(path)), nil
}

func fsError(err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Errorf(ahptypes.ErrorCodeNotFound, err.Error())
	case errors.Is(err, fs.ErrPermission):
		return Errorf(ahptypes.ErrorCodePermissionDenied, err.Error())
	case errors.Is(err, fs.ErrExist):
		return Errorf(ahptypes.ErrorCodeAlreadyExists, err.Error())
	case errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.EISDIR):
		return invalidParams(err.Error())
	}
	return err
}

func (l *LocalFiles) read(p ahptypes.ResourceReadParams) (any, error) {
	if (p.Position != nil && *p.Position < 0) || (p.Length != nil && *p.Length < 0) {
		return nil, invalidParams("Read position and length must be non-negative")
	}
	path, err := l.path(p.Uri)
	if err != nil {
		return nil, err
	}
	// Reject FIFOs/devices before opening them: opening a FIFO can block
	// the protocol connection indefinitely.
	if info, err := os.Stat(path); err != nil {
		return nil, fsError(err)
	} else if !info.Mode().IsRegular() {
		return nil, invalidParams("Not a regular file: " + p.Uri)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fsError(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fsError(err)
	}
	if !info.Mode().IsRegular() {
		return nil, invalidParams("Not a regular file: " + p.Uri)
	}
	max := l.MaxRead
	if max <= 0 {
		max = 16 << 20
	}
	if p.Position != nil && *p.Position > 0 {
		if _, err := f.Seek(*p.Position, io.SeekStart); err != nil {
			return nil, fsError(err)
		}
	}
	limit := max
	if p.Length != nil && *p.Length >= 0 && *p.Length < limit {
		limit = *p.Length
	}
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil, fsError(err)
	}
	size := info.Size()
	res := ahptypes.ResourceReadResult{Size: &size}
	if ct := mime.TypeByExtension(filepath.Ext(path)); ct != "" {
		res.ContentType = &ct
	}
	wantUTF8 := p.Encoding != nil && *p.Encoding == ahptypes.ContentEncodingUtf8
	if (wantUTF8 || p.Encoding == nil) && utf8.Valid(data) {
		res.Data, res.Encoding = string(data), ahptypes.ContentEncodingUtf8
	} else {
		res.Data, res.Encoding = base64.StdEncoding.EncodeToString(data), ahptypes.ContentEncodingBase64
	}
	return res, nil
}

func (l *LocalFiles) list(uri string) (any, error) {
	path, err := l.path(uri)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, fsError(err)
	}
	out := make([]ahptypes.DirectoryEntry, 0, len(entries))
	for _, e := range entries {
		typ := "file"
		if e.IsDir() {
			typ = "directory"
		} else if e.Type()&fs.ModeSymlink != 0 {
			if st, err := os.Stat(filepath.Join(path, e.Name())); err == nil && st.IsDir() {
				typ = "directory"
			}
		}
		out = append(out, ahptypes.DirectoryEntry{Name: e.Name(), Type: typ})
	}
	return ahptypes.ResourceListResult{Entries: out}, nil
}

func (l *LocalFiles) resolve(uri string, follow bool) (any, error) {
	path, err := l.path(uri)
	if err != nil {
		return nil, err
	}
	var info os.FileInfo
	if follow {
		path, err = filepath.EvalSymlinks(path)
		if err != nil {
			return nil, fsError(err)
		}
		info, err = os.Stat(path)
	} else {
		info, err = os.Lstat(path)
	}
	if err != nil {
		return nil, fsError(err)
	}
	typ := ahptypes.ResourceTypeFile
	switch {
	case info.IsDir():
		typ = ahptypes.ResourceTypeDirectory
	case info.Mode()&fs.ModeSymlink != 0:
		typ = ahptypes.ResourceTypeSymlink
	}
	size := info.Size()
	mtime := info.ModTime().UTC().Format(time.RFC3339Nano)
	resolvedURI := uri
	if follow {
		resolvedURI = PathToFileURI(path)
	}
	return ahptypes.ResourceResolveResult{Uri: resolvedURI, Type: typ, Size: &size, Mtime: &mtime}, nil
}
