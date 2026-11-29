package bridge_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestRejectChangesRoundTrip(t *testing.T) {
	e := startHost(t)
	deleted := filepath.Join(e.workdir, "deleted.txt")
	readme := filepath.Join(e.workdir, "README.md")
	added := filepath.Join(e.workdir, "new # %.txt")
	if err := os.WriteFile(deleted, []byte("gone\n"), 0o751); err != nil {
		t.Fatal(err)
	}
	c := e.connect("reject-client", true)
	_, chat, sub, mirror := c.newSession("reject", e.workdir)
	csSub, state := subscribeChangeset(t, c, "reject")
	turn := func(id, prompt string) {
		startTurn(t, c, chat, id, prompt, nil)
		waitAction(t, sub, turnEnded, mirror)
		waitChangeset(t, csSub, state, changesetReady)
	}
	invoke := func(op string, target *ahptypes.ChangesetOperationTarget) error {
		return c.Request(ctxT(), "invokeChangesetOperation", ahptypes.InvokeChangesetOperationParams{
			Channel: ahphost.ChangesetURI("reject"), OperationId: op, Target: target,
		}, nil)
	}
	turn("t1", "change-files")
	if len(state.Files) != 3 {
		t.Fatalf("files: %+v", state.Files)
	}
	var file ahptypes.ChangesetFile
	for _, f := range state.Files {
		if f.Id == ahphost.PathToFileURI(readme) {
			file = f
		}
	}
	saved := file.Edit.After.Content.Uri
	target := &ahptypes.ChangesetOperationTarget{Value: &ahptypes.ChangesetOperationResourceTarget{Kind: "resource", Resource: file.Id, Nonce: file.Nonce}}
	stale := "stale"
	if err := invoke("reject", &ahptypes.ChangesetOperationTarget{Value: &ahptypes.ChangesetOperationResourceTarget{Kind: "resource", Resource: file.Id, Nonce: &stale}}); err == nil {
		t.Fatal("stale nonce accepted")
	}
	if err := invoke("reject", &ahptypes.ChangesetOperationTarget{Value: &ahptypes.ChangesetOperationRangeTarget{Kind: "range", Resource: file.Id}}); err == nil {
		t.Fatal("range accepted")
	}
	// Whole-changeset preflight must not restore other files if any is stale.
	if err := os.WriteFile(readme, []byte("manual\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := invoke("reject", nil); err == nil {
		t.Fatal("manual edits overwritten")
	}
	if data, _ := os.ReadFile(readme); string(data) != "manual\n" {
		t.Fatal("manual content changed")
	}
	if _, err := os.Stat(deleted); !os.IsNotExist(err) {
		t.Fatal("partial revert during preflight")
	}
	if _, err := os.Stat(added); err != nil {
		t.Fatal("added file removed during preflight")
	}
	if err := os.WriteFile(readme, []byte("# changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := invoke("reject", target); err != nil {
		t.Fatal(err)
	}
	waitChangeset(t, csSub, state, changesetReady)
	if len(state.Files) != 2 {
		t.Fatalf("per-file reject: %+v", state.Files)
	}
	if data, _ := os.ReadFile(readme); string(data) != "# hello\n" {
		t.Fatal("baseline not restored")
	}
	// Revert is an alias, not a second identical UI operation.
	if err := invoke("revert", nil); err != nil {
		t.Fatal(err)
	}
	waitChangeset(t, csSub, state, changesetReady)
	if len(state.Files) != 0 {
		t.Fatalf("remaining files: %+v", state.Files)
	}
	if data, _ := os.ReadFile(deleted); string(data) != "gone\n" {
		t.Fatal("deleted file not restored")
	}
	if info, err := os.Stat(deleted); err != nil || info.Mode().Perm() != 0o751 {
		t.Fatalf("permissions: %v %v", info, err)
	}
	if _, err := os.Stat(added); !os.IsNotExist(err) {
		t.Fatal("added file not deleted")
	}
	if readSaved(t, c, saved) != "# changed\n" {
		t.Fatal("historical diff discarded")
	}
	turn("t2", "hi")
	if len(state.Files) != 0 || len(mirror.Turns) != 2 {
		t.Fatal("rejected edits reappeared or history lost")
	}
	// Accepted versions, rather than session-start or Git versions, are restored.
	if err := os.WriteFile(readme, []byte("accepted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	turn("t3", "hi")
	if err := invoke("accept", nil); err != nil {
		t.Fatal(err)
	}
	waitChangeset(t, csSub, state, func(e ahptypes.ActionEnvelope) bool {
		_, ok := e.Action.Value.(*ahptypes.ChangesetContentChangedAction)
		return ok
	})
	if err := os.WriteFile(readme, []byte("later\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	turn("t4", "hi")
	if err := invoke("reject", nil); err != nil {
		t.Fatal(err)
	}
	waitChangeset(t, csSub, state, changesetReady)
	if data, _ := os.ReadFile(readme); string(data) != "accepted\n" {
		t.Fatal("accepted baseline not restored")
	}
	fresh, _, err := c.Subscribe(ctxT(), ahphost.ChangesetURI("reject"))
	if err != nil || canonical(t, fresh.Snapshot.State.Changeset) != canonical(t, state) {
		t.Fatal("changeset reducer diverged after reject")
	}
}
