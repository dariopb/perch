package bridge

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestRejectRequiresIdleReadySession(t *testing.T) {
	h := ahphost.New(ahphost.Options{}, nil)
	b := New(h, Options{})
	t.Cleanup(b.Shutdown)
	snapshot := &fileSnapshot{files: map[string][]byte{}, omitted: map[string]bool{}}
	s := &session{uri: ahphost.SessionURI("idle"), changeset: ahphost.ChangesetURI("idle"), cwd: t.TempDir(), baseline: snapshot, current: snapshot}
	b.sessions[s.uri] = s
	h.Do(func() {
		h.CreateChangesetLocked(s.changeset, &ahptypes.ChangesetState{Status: ahptypes.ChangesetStatusReady})
		for _, op := range []string{"reject", "revert"} {
			p := ahptypes.InvokeChangesetOperationParams{Channel: s.changeset, OperationId: op}
			for _, busy := range []*bool{&s.starting, &s.refreshing, &s.draining, &b.closing} {
				*busy = true
				if _, err := b.InvokeChangesetOperation(p); err == nil {
					t.Fatal("rejected while busy")
				}
				*busy = false
			}
			s.mapper = &turnMapper{}
			if _, err := b.InvokeChangesetOperation(p); err == nil {
				t.Fatal("rejected during turn")
			}
			s.mapper = nil
			s.deferred = []func(){func() {}}
			if _, err := b.InvokeChangesetOperation(p); err == nil {
				t.Fatal("rejected with pending prompt")
			}
			s.deferred = nil
			state := h.ChangesetLocked(s.changeset)
			state.Status = ahptypes.ChangesetStatusError
			if _, err := b.InvokeChangesetOperation(p); err == nil {
				t.Fatal("rejected after failed scan")
			}
			state.Status = ahptypes.ChangesetStatusReady
			if _, err := b.InvokeChangesetOperation(p); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestRejectPreflightSafety(t *testing.T) {
	for _, scenario := range []string{"symlink-file", "symlink-parent", "directory", "missing", "permissions", "recreated-deletion", "missing-backup"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "nested", "a.txt")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("before"), 0o644); err != nil {
				t.Fatal(err)
			}
			baseline, err := scanFiles(root)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "recreated-deletion" {
				err = os.Remove(path)
			} else {
				err = os.WriteFile(path, []byte("after"), 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
			current, err := scanFiles(root)
			if err != nil {
				t.Fatal(err)
			}
			h := ahphost.New(ahphost.Options{}, nil)
			b := New(h, Options{})
			t.Cleanup(b.Shutdown)
			s := &session{uri: ahphost.SessionURI("safe"), changeset: ahphost.ChangesetURI("safe"), cwd: root, baseline: baseline, current: current}
			b.sessions[s.uri] = s
			files, blobs := snapshotDiff("safe", root, baseline, current)
			h.Do(func() {
				h.CreateChangesetLocked(s.changeset, &ahptypes.ChangesetState{Status: ahptypes.ChangesetStatusReady, Files: files})
				if err := h.StoreContentsLocked(s.changeset, blobs); err != nil {
					t.Fatal(err)
				}
			})
			outside := t.TempDir()
			secret := filepath.Join(outside, "a.txt")
			if err := os.WriteFile(secret, []byte("after"), 0o644); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "symlink-file", "directory", "missing":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if scenario == "symlink-file" {
					err = os.Symlink(secret, path)
				}
				if scenario == "directory" {
					err = os.Mkdir(path, 0o755)
				}
			case "symlink-parent":
				if err := os.RemoveAll(filepath.Dir(path)); err != nil {
					t.Fatal(err)
				}
				err = os.Symlink(outside, filepath.Dir(path))
			case "permissions":
				err = os.Chmod(path, 0o600)
			case "recreated-deletion":
				err = os.WriteFile(path, []byte("new owner"), 0o644)
			case "missing-backup":
				h.Do(h.CloseContentsLocked)
			}
			if err != nil {
				t.Fatal(err)
			}
			h.Do(func() {
				if _, err := b.InvokeChangesetOperation(ahptypes.InvokeChangesetOperationParams{Channel: s.changeset, OperationId: "reject"}); err == nil {
					t.Fatal("unsafe reject succeeded")
				}
			})
			if data, _ := os.ReadFile(secret); string(data) != "after" {
				t.Fatal("outside file overwritten")
			}
			if scenario == "recreated-deletion" {
				if data, _ := os.ReadFile(path); string(data) != "new owner" {
					t.Fatal("recreated file overwritten")
				}
			}
			if scenario == "missing-backup" {
				if data, _ := os.ReadFile(path); string(data) != "after" {
					t.Fatal("restored without a disk backup")
				}
			}
		})
	}
}
