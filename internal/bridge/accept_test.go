package bridge

import (
	"testing"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestAcceptRequiresIdleReadySession(t *testing.T) {
	h := ahphost.New(ahphost.Options{}, nil)
	b := New(h, Options{})
	t.Cleanup(b.Shutdown)
	baseline := &fileSnapshot{files: map[string][]byte{"a.txt": []byte("before")}, omitted: map[string]bool{}}
	current := &fileSnapshot{files: map[string][]byte{"a.txt": []byte("displayed")}, omitted: map[string]bool{}}
	s := &session{uri: ahphost.SessionURI("accept"), changeset: ahphost.ChangesetURI("accept"), cwd: t.TempDir(), baseline: baseline, current: current}
	b.sessions[s.uri] = s
	files, blobs := snapshotDiff("accept", s.cwd, baseline, current)
	h.Do(func() {
		h.CreateChangesetLocked(s.changeset, &ahptypes.ChangesetState{Status: ahptypes.ChangesetStatusReady, Files: files, Operations: changesetOperations()})
		if err := h.StoreContentsLocked(s.changeset, blobs); err != nil {
			t.Fatal(err)
		}
		p := ahptypes.InvokeChangesetOperationParams{Channel: s.changeset, OperationId: "accept"}
		for _, busy := range []*bool{&s.starting, &s.refreshing, &s.draining, &b.closing} {
			*busy = true
			if _, err := b.InvokeChangesetOperation(p); err == nil {
				t.Fatal("accepted while busy")
			}
			*busy = false
		}
		s.mapper = &turnMapper{}
		if _, err := b.InvokeChangesetOperation(p); err == nil {
			t.Fatal("accepted during a turn")
		}
		s.mapper = nil
		state := h.ChangesetLocked(s.changeset)
		state.Status = ahptypes.ChangesetStatusError
		if _, err := b.InvokeChangesetOperation(p); err == nil {
			t.Fatal("accepted after failed scan")
		}
		state.Status = ahptypes.ChangesetStatusReady
		if _, err := b.InvokeChangesetOperation(p); err != nil {
			t.Fatal(err)
		}
		if string(s.baseline.files["a.txt"]) != "displayed" || string(baseline.files["a.txt"]) != "before" || len(state.Files) != 0 {
			t.Fatal("baseline was not advanced immutably")
		}
		// A subsequent scan can contain unseen edits. They must still appear,
		// comparing against exactly the version the user accepted.
		later := &fileSnapshot{files: map[string][]byte{"a.txt": []byte("unseen")}, omitted: map[string]bool{}}
		diff, _ := snapshotDiff("accept", s.cwd, s.baseline, later)
		if len(diff) != 1 || diff[0].Edit.Before.Content.Uri != files[0].Edit.After.Content.Uri {
			t.Fatal("later edit was swallowed by acceptance")
		}
		s.disposed = true
		if _, err := b.InvokeChangesetOperation(p); err == nil {
			t.Fatal("accepted disposed session")
		}
	})
}
