package bridge_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestAcceptChangesRoundTrip(t *testing.T) {
	e := startHost(t)
	if err := os.WriteFile(filepath.Join(e.workdir, "deleted.txt"), []byte("gone\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := e.connect("accept-client", true)
	_, chat, sub, mirror := c.newSession("accept", e.workdir)
	csSub, state := subscribeChangeset(t, c, "accept")
	startTurn(t, c, chat, "t1", "change-files", nil)
	waitAction(t, sub, turnEnded, mirror)
	waitChangeset(t, csSub, state, changesetReady)
	if len(state.Files) != 3 {
		t.Fatalf("files: %+v", state.Files)
	}
	uri := ahphost.PathToFileURI(filepath.Join(e.workdir, "README.md"))
	var file ahptypes.ChangesetFile
	for _, f := range state.Files {
		if f.Id == uri {
			file = f
		}
	}
	if file.Edit.After == nil || file.Nonce == nil {
		t.Fatal("missing published version")
	}
	saved := file.Edit.After.Content.Uri
	invoke := func(target *ahptypes.ChangesetOperationTarget) error {
		return c.Request(ctxT(), "invokeChangesetOperation", ahptypes.InvokeChangesetOperationParams{
			Channel: ahphost.ChangesetURI("accept"), OperationId: "accept", Target: target,
		}, nil)
	}
	stale := "stale"
	if err := invoke(&ahptypes.ChangesetOperationTarget{Value: &ahptypes.ChangesetOperationResourceTarget{Kind: "resource", Resource: uri, Nonce: &stale}}); err == nil {
		t.Fatal("stale nonce accepted")
	}
	if err := invoke(&ahptypes.ChangesetOperationTarget{Value: &ahptypes.ChangesetOperationRangeTarget{Kind: "range", Resource: uri}}); err == nil {
		t.Fatal("range accepted")
	}
	if err := invoke(&ahptypes.ChangesetOperationTarget{Value: &ahptypes.ChangesetOperationResourceTarget{Kind: "resource", Resource: "file:/outside"}}); err == nil {
		t.Fatal("unknown file accepted")
	}
	contentChanged := func(e ahptypes.ActionEnvelope) bool {
		_, ok := e.Action.Value.(*ahptypes.ChangesetContentChangedAction)
		return ok
	}
	if err := invoke(&ahptypes.ChangesetOperationTarget{Value: &ahptypes.ChangesetOperationResourceTarget{Kind: "resource", Resource: uri, Nonce: file.Nonce}}); err != nil {
		t.Fatal(err)
	}
	waitChangeset(t, csSub, state, contentChanged)
	if len(state.Files) != 2 {
		t.Fatalf("per-file accept: %+v", state.Files)
	}
	if err := invoke(nil); err != nil {
		t.Fatal(err)
	}
	waitChangeset(t, csSub, state, contentChanged)
	if len(state.Files) != 0 || readSaved(t, c, saved) != "# changed\n" {
		t.Fatal("accept all did not clear files or discarded saved content")
	}
	// Accept never writes files and leaves the conversation intact. An idle
	// turn must not rediscover accepted modifications, additions or deletions.
	if data, err := os.ReadFile(filepath.Join(e.workdir, "README.md")); err != nil || string(data) != "# changed\n" {
		t.Fatalf("accept changed disk content: %q %v", data, err)
	}
	startTurn(t, c, chat, "t2", "hi", nil)
	waitAction(t, sub, turnEnded, mirror)
	waitChangeset(t, csSub, state, changesetReady)
	if len(state.Files) != 0 || len(mirror.Turns) != 2 {
		t.Fatal("accepted changes reappeared or conversation was lost")
	}
	// New modifications diff against the accepted version.
	if err := os.WriteFile(filepath.Join(e.workdir, "README.md"), []byte("later\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	startTurn(t, c, chat, "t3", "hi", nil)
	waitAction(t, sub, turnEnded, mirror)
	waitChangeset(t, csSub, state, changesetReady)
	if len(state.Files) != 1 || readSaved(t, c, state.Files[0].Edit.Before.Content.Uri) != "# changed\n" || readSaved(t, c, state.Files[0].Edit.After.Content.Uri) != "later\n" {
		t.Fatalf("later changes: %+v", state.Files)
	}
	fresh, _, err := c.Subscribe(ctxT(), ahphost.ChangesetURI("accept"))
	if err != nil || canonical(t, fresh.Snapshot.State.Changeset) != canonical(t, state) {
		t.Fatal("changeset reducer diverged after acceptance")
	}
}
