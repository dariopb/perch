package ahphost

import (
	"os"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestTemporaryContentStorage(t *testing.T) {
	h := New(Options{}, nil)
	t.Cleanup(h.CloseContentsLocked)
	owner := ChangesetURI("disk")
	h.CreateChangesetLocked(owner, &ahptypes.ChangesetState{})
	if err := h.StoreContentsLocked(owner, nil); err != nil {
		t.Fatal(err)
	}
	if len(h.contentDirs) != 0 {
		t.Fatal("unchanged files allocated temporary storage")
	}
	uri := "zot-content:/disk/blob"
	data := []byte("original")
	if err := h.StoreContentsLocked(owner, map[URI][]byte{uri: data}); err != nil {
		t.Fatal(err)
	}
	data[0] = 'X'
	content := h.contents[owner][uri]
	got, err := os.ReadFile(content.path)
	if err != nil || string(got) != "original" {
		t.Fatalf("disk backup: %q %v", got, err)
	}
	for path, mode := range map[string]os.FileMode{h.contentDirs[owner]: 0o700, content.path: 0o600} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("private permissions: %s %v %v", path, info, err)
		}
	}
	if err := h.StoreContentsLocked(owner, map[URI][]byte{uri: []byte("replacement")}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(h.contentDirs[owner])
	if err != nil || len(entries) != 1 {
		t.Fatal("backup was not deduplicated")
	}
	for _, corrupt := range []string{"truncated", "modified", "much longer corrupted content"} {
		if err := os.WriteFile(content.path, []byte(corrupt), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := h.ContentLocked(uri); err == nil {
			t.Fatal("corrupt backup was readable")
		}
	}
	h.CloseContentsLocked()
	if _, err := os.Stat(content.path); !os.IsNotExist(err) {
		t.Fatal("shutdown left backup on disk")
	}
}

func TestTemporaryStorageFailureDoesNotPublish(t *testing.T) {
	h := New(Options{}, nil)
	t.Cleanup(h.CloseContentsLocked)
	owner := ChangesetURI("failure")
	h.CreateChangesetLocked(owner, &ahptypes.ChangesetState{})
	if err := h.StoreContentsLocked(owner, map[URI][]byte{"old": []byte("saved")}); err != nil {
		t.Fatal(err)
	}
	dir := h.contentDirs[owner]
	// Simulate the temporary directory being removed externally.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := h.StoreContentsLocked(owner, map[URI][]byte{"new": []byte("new")}); err == nil {
		t.Fatal("storage failure ignored")
	}
	if _, exists := h.contents[owner]["new"]; exists {
		t.Fatal("failed backup was published")
	}
	if len(h.contents[owner]) != 1 {
		t.Fatal("previous references were discarded")
	}
}
