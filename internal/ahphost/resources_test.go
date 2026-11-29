package ahphost

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func resourceCall(t *testing.T, l *LocalFiles, method string, params any) (any, error) {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	return l.Handle(method, raw)
}

func requireCode(t *testing.T, err error, code int32) {
	t.Helper()
	var pe *ProtocolError
	if !errors.As(err, &pe) || pe.Code != code {
		t.Fatalf("want error code %d, got %v", code, err)
	}
}

func TestFileURIs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "project #1 % café")
	uri := PathToFileURI(path)
	got, err := FileURIToPath(uri)
	if err != nil || got != path {
		t.Fatalf("URI round trip: %q, %v", got, err)
	}
	for _, uri := range []string{"", "relative/path", "file:relative", "file:///tmp?x=1", "file:///tmp#fragment", "file://other-host/tmp", "file:///tmp/%00", "https://example.com/tmp"} {
		if _, err := FileURIToPath(uri); err == nil {
			t.Errorf("accepted invalid local directory URI %q", uri)
		}
	}
}

func TestDirectoryBrowsing(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "project #1 % café")
	if err := os.MkdirAll(filepath.Join(dir, "nested", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "README.md")
	if err := os.WriteFile(file, []byte("hello €\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	l := &LocalFiles{Roots: []string{root}}
	res, err := resourceCall(t, l, "resourceList", map[string]any{"uri": PathToFileURI(root)})
	if err != nil {
		t.Fatal(err)
	}
	entries := res.(ahptypes.ResourceListResult).Entries
	if len(entries) != 1 || entries[0].Name != filepath.Base(dir) || entries[0].Type != "directory" {
		t.Fatalf("parent entries: %+v", entries)
	}
	res, err = resourceCall(t, l, "resourceList", map[string]any{"uri": PathToFileURI(dir)})
	if err != nil {
		t.Fatal(err)
	}
	entries = res.(ahptypes.ResourceListResult).Entries
	if len(entries) != 2 || entries[0].Name != "README.md" || entries[0].Type != "file" || entries[1].Type != "directory" {
		t.Fatalf("project entries: %+v", entries)
	}
	res, err = resourceCall(t, l, "resourceList", map[string]any{"uri": PathToFileURI(filepath.Join(dir, "nested", "empty"))})
	if err != nil || res.(ahptypes.ResourceListResult).Entries == nil || len(res.(ahptypes.ResourceListResult).Entries) != 0 {
		t.Fatalf("empty directory: %+v, %v", res, err)
	}
	res, err = resourceCall(t, l, "resourceResolve", map[string]any{"uri": PathToFileURI(dir)})
	if err != nil || res.(ahptypes.ResourceResolveResult).Type != ahptypes.ResourceTypeDirectory {
		t.Fatalf("directory stat: %+v, %v", res, err)
	}
	for _, method := range []string{"resourceList", "resourceResolve", "resourceRead"} {
		_, err := resourceCall(t, l, method, map[string]any{"uri": PathToFileURI(filepath.Join(dir, "missing"))})
		requireCode(t, err, ahptypes.ErrorCodeNotFound)
	}
	_, err = resourceCall(t, l, "resourceList", map[string]any{"uri": PathToFileURI(file)})
	requireCode(t, err, ahptypes.ErrorCodeInvalidParams)
	_, err = resourceCall(t, l, "resourceMkdir", map[string]any{"uri": PathToFileURI(file)})
	requireCode(t, err, ahptypes.ErrorCodeAlreadyExists)
	_, err = resourceCall(t, l, "resourceMkdir", map[string]any{"uri": PathToFileURI(filepath.Join(dir, "new", "child"))})
	if err != nil {
		t.Fatal(err)
	}

	res, err = resourceCall(t, l, "resourceRead", map[string]any{"uri": PathToFileURI(file), "encoding": "base64", "position": 6, "length": 1})
	if err != nil {
		t.Fatal(err)
	}
	read := res.(ahptypes.ResourceReadResult)
	if read.Encoding != ahptypes.ContentEncodingBase64 || read.Data != base64.StdEncoding.EncodeToString([]byte{0xe2}) || read.Size == nil || *read.Size != 10 {
		t.Fatalf("ranged binary read: %+v", read)
	}
	// A partial UTF-8 character must be returned as base64, never invalid text.
	res, err = resourceCall(t, l, "resourceRead", map[string]any{"uri": PathToFileURI(file), "encoding": "utf-8", "position": 6, "length": 1})
	if err != nil || res.(ahptypes.ResourceReadResult).Encoding != ahptypes.ContentEncodingBase64 {
		t.Fatalf("partial UTF-8 read: %+v, %v", res, err)
	}
	_, err = resourceCall(t, l, "resourceRead", map[string]any{"uri": PathToFileURI(file), "position": -1})
	requireCode(t, err, ahptypes.ErrorCodeInvalidParams)
}

func TestSymlinkBrowsingAndRoots(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks may require elevated permissions")
	}
	root, outside := t.TempDir(), t.TempDir()
	dir := filepath.Join(root, "real")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	l := &LocalFiles{Roots: []string{root}}
	res, err := resourceCall(t, l, "resourceResolve", map[string]any{"uri": PathToFileURI(link)})
	if err != nil || res.(ahptypes.ResourceResolveResult).Uri != PathToFileURI(dir) {
		t.Fatalf("canonical directory: %+v, %v", res, err)
	}
	res, err = resourceCall(t, l, "resourceResolve", map[string]any{"uri": PathToFileURI(link), "followSymlinks": false})
	if err != nil || res.(ahptypes.ResourceResolveResult).Type != ahptypes.ResourceTypeSymlink {
		t.Fatalf("link stat: %+v, %v", res, err)
	}
	escape := filepath.Join(root, "escape")
	if err := os.Symlink(outside, escape); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"resourceList", "resourceResolve", "resourceMkdir"} {
		uri := escape
		if method == "resourceMkdir" {
			uri = filepath.Join(escape, "new", "child")
		}
		_, err := resourceCall(t, l, method, map[string]any{"uri": PathToFileURI(uri)})
		requireCode(t, err, ahptypes.ErrorCodePermissionDenied)
	}
}
