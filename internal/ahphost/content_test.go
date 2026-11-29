package ahphost

import (
	"encoding/base64"
	"fmt"
	"os"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestContentReadAndDisposal(t *testing.T) {
	h := New(Options{}, nil)
	t.Cleanup(func() { h.CloseContentsLocked() })
	owner := ChangesetURI("test")
	h.CreateChangesetLocked(owner, &ahptypes.ChangesetState{Status: ahptypes.ChangesetStatusReady, Files: []ahptypes.ChangesetFile{}})
	uri := "zot-content:/test/blob"
	if err := h.StoreContentsLocked(owner, map[URI][]byte{uri: []byte("hello"), "zot-content:/test/empty": {}}); err != nil {
		t.Fatal(err)
	}
	if err := h.StoreContentsLocked(owner, map[URI][]byte{uri: []byte("must not replace")}); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		pos, length int64
		want        string
	}{{0, 5, "hello"}, {1, 2, "el"}, {99, 10, ""}, {0, 0, ""}} {
		result, err := h.readContentLocked(ahptypes.ResourceReadParams{Uri: uri, Position: &tt.pos, Length: &tt.length})
		if err != nil {
			t.Fatal(err)
		}
		r := result.(ahptypes.ResourceReadResult)
		if r.Data != tt.want || r.Size == nil || *r.Size != 5 {
			t.Fatalf("read: %+v", r)
		}
	}
	enc := ahptypes.ContentEncodingBase64
	result, err := h.readContentLocked(ahptypes.ResourceReadParams{Uri: uri, Encoding: &enc})
	if err != nil || result.(ahptypes.ResourceReadResult).Data != base64.StdEncoding.EncodeToString([]byte("hello")) {
		t.Fatal("base64 read failed")
	}
	negative := int64(-1)
	if _, err := h.readContentLocked(ahptypes.ResourceReadParams{Uri: uri, Position: &negative}); err == nil {
		t.Fatal("negative offset accepted")
	}
	if _, err := h.readContentLocked(ahptypes.ResourceReadParams{Uri: "zot-content:/test/empty"}); err != nil {
		t.Fatalf("empty content: %v", err)
	}
	binaryURI := "zot-content:/test/binary"
	if err := h.StoreContentsLocked(owner, map[URI][]byte{binaryURI: {0, 255}}); err != nil {
		t.Fatal(err)
	}
	binary, err := h.readContentLocked(ahptypes.ResourceReadParams{Uri: binaryURI})
	if err != nil || binary.(ahptypes.ResourceReadResult).Encoding != ahptypes.ContentEncodingBase64 || binary.(ahptypes.ResourceReadResult).Data != "AP8=" {
		t.Fatalf("binary content: %+v %v", binary, err)
	}
	dir := h.contentDirs[owner]
	h.DeleteChannelLocked(owner)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("temporary content directory not removed: %v", err)
	}
	if _, err := h.readContentLocked(ahptypes.ResourceReadParams{Uri: uri}); err == nil {
		t.Fatal("disposed content still readable")
	}
}

func TestContentLimitIsAtomic(t *testing.T) {
	h := New(Options{}, nil)
	owner := ChangesetURI("limit")
	h.CreateChangesetLocked(owner, &ahptypes.ChangesetState{})
	data := make([]byte, 1<<20)
	blobs := map[URI][]byte{}
	for i := 0; i < 129; i++ {
		blobs[fmt.Sprintf("zot-content:/limit/%d", i)] = data
	}
	if err := h.StoreContentsLocked(owner, blobs); err == nil {
		t.Fatal("content limit not enforced")
	}
	if len(h.contents[owner]) != 0 {
		t.Fatal("partial content committed")
	}
}
