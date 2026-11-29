package bridge_test

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func subscribeChangeset(t *testing.T, c *client, id string) (*ahp.Subscription, *ahptypes.ChangesetState) {
	t.Helper()
	snap, sub, err := c.Subscribe(ctxT(), ahphost.ChangesetURI(id))
	if err != nil {
		t.Fatal(err)
	}
	if snap.Snapshot.State.Changeset == nil {
		t.Fatalf("not a changeset: %+v", snap)
	}
	return sub, snap.Snapshot.State.Changeset
}

func waitChangeset(t *testing.T, sub *ahp.Subscription, state *ahptypes.ChangesetState, match func(ahptypes.ActionEnvelope) bool) {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case ev, ok := <-sub.Events():
			if !ok {
				t.Fatal("changeset subscription closed")
			}
			a, ok := ev.(ahp.SubscriptionEventAction)
			if !ok {
				continue
			}
			if a.Envelope.RejectionReason == nil {
				ahp.ApplyActionToChangeset(state, a.Envelope.Action)
			}
			if match(a.Envelope) {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for changeset")
		}
	}
}

func changesetReady(e ahptypes.ActionEnvelope) bool {
	a, ok := e.Action.Value.(*ahptypes.ChangesetStatusChangedAction)
	return ok && a.Status == ahptypes.ChangesetStatusReady
}

func readSaved(t *testing.T, c *client, uri string) string {
	t.Helper()
	var result ahptypes.ResourceReadResult
	if err := c.Request(ctxT(), "resourceRead", ahptypes.ResourceReadParams{Channel: ahphost.RootURI, Uri: uri}, &result); err != nil {
		t.Fatal(err)
	}
	return result.Data
}

func TestChangesetRoundTrip(t *testing.T) {
	e := startHost(t)
	if err := os.WriteFile(filepath.Join(e.workdir, "deleted.txt"), []byte("gone\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := e.connect("changes-client", true)
	sess, chat, sub, mirror := c.newSession("changes", e.workdir)
	if len(mirror.Changesets) != 1 || mirror.Changesets[0].UriTemplate != ahphost.ChangesetURI("changes") || mirror.Changesets[0].Capabilities != nil {
		t.Fatalf("catalogue: %+v", mirror.Changesets)
	}
	snap, _, err := c.Subscribe(ctxT(), sess)
	if err != nil || len(snap.Snapshot.State.Session.Changesets) != 1 {
		t.Fatalf("session catalogue: %+v %v", snap, err)
	}
	csSub, state := subscribeChangeset(t, c, "changes")
	if state.Status != ahptypes.ChangesetStatusReady || len(state.Files) != 0 || len(state.Operations) != 2 || state.Operations[0].Id != "accept" || state.Operations[1].Id != "reject" {
		t.Fatalf("initial: %+v", state)
	}
	startTurn(t, c, chat, "t1", "change-files", nil)
	waitAction(t, sub, turnEnded, mirror)
	waitChangeset(t, csSub, state, changesetReady)
	if len(state.Files) != 3 {
		t.Fatalf("files: %+v", state.Files)
	}
	var before, after string
	for _, file := range state.Files {
		switch file.Id {
		case ahphost.PathToFileURI(filepath.Join(e.workdir, "README.md")):
			before, after = file.Edit.Before.Content.Uri, file.Edit.After.Content.Uri
			if readSaved(t, c, before) != "# hello\n" || readSaved(t, c, after) != "# changed\n" {
				t.Fatal("incorrect diff sides")
			}
			if *file.Edit.Diff.Added != 1 || *file.Edit.Diff.Removed != 1 {
				t.Fatal("incorrect line stats")
			}
		case ahphost.PathToFileURI(filepath.Join(e.workdir, "deleted.txt")):
			if file.Edit.After != nil || readSaved(t, c, file.Edit.Before.Content.Uri) != "gone\n" {
				t.Fatal("deleted content unavailable")
			}
		case ahphost.PathToFileURI(filepath.Join(e.workdir, "new # %.txt")):
			if file.Edit.Before != nil || readSaved(t, c, file.Edit.After.Content.Uri) != "" {
				t.Fatal("empty creation unavailable")
			}
		default:
			t.Fatalf("unexpected file %s", file.Id)
		}
	}
	if before == "" || after == "" {
		t.Fatal("missing edited file")
	}
	fresh, _, err := c.Subscribe(ctxT(), ahphost.ChangesetURI("changes"))
	if err != nil || canonical(t, fresh.Snapshot.State.Changeset) != canonical(t, state) {
		t.Fatal("changeset reducer diverged from host snapshot")
	}

	// These are immutable resources, with metadata, byte ranges and base64 support.
	var resolved ahptypes.ResourceResolveResult
	if err := c.Request(ctxT(), "resourceResolve", map[string]any{"uri": after}, &resolved); err != nil {
		t.Fatal(err)
	}
	if resolved.Uri != after || resolved.Type != ahptypes.ResourceTypeFile || resolved.Size == nil || *resolved.Size != 10 {
		t.Fatalf("saved metadata: %+v", resolved)
	}
	pos, length := int64(2), int64(7)
	enc := ahptypes.ContentEncodingBase64
	var ranged ahptypes.ResourceReadResult
	if err := c.Request(ctxT(), "resourceRead", ahptypes.ResourceReadParams{Uri: after, Position: &pos, Length: &length, Encoding: &enc}, &ranged); err != nil {
		t.Fatal(err)
	}
	if ranged.Data != base64.StdEncoding.EncodeToString([]byte("changed")) {
		t.Fatalf("range: %+v", ranged)
	}
	if err := os.Remove(filepath.Join(e.workdir, "new # %.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.workdir, "README.md"), []byte("# hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.workdir, "deleted.txt"), []byte("gone\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if readSaved(t, c, after) != "# changed\n" {
		t.Fatal("saved content changed with the live file")
	}
	startTurn(t, c, chat, "t2", "hi", nil)
	waitAction(t, sub, turnEnded, mirror)
	waitChangeset(t, csSub, state, changesetReady)
	if len(state.Files) != 0 {
		t.Fatal("reverted files remain in changeset")
	}
	if readSaved(t, c, after) != "# changed\n" {
		t.Fatal("historical content was discarded")
	}

	// Client-authored content mutations and unknown operations are unsupported.
	a := &ahptypes.ChangesetContentChangedAction{Type: ahptypes.ActionTypeChangesetContentChanged, Files: []ahptypes.ChangesetFile{}}
	if _, err := c.Dispatch(ctxT(), ahphost.ChangesetURI("changes"), ahptypes.StateAction{Value: a}); err != nil {
		t.Fatal(err)
	}
	waitChangeset(t, csSub, state, func(e ahptypes.ActionEnvelope) bool { return e.RejectionReason != nil })
	if err := c.Request(ctxT(), "invokeChangesetOperation", map[string]any{"channel": ahphost.ChangesetURI("changes"), "operationId": "stage"}, nil); err == nil {
		t.Fatal("stage should not be available")
	}
	if err := c.Request(ctxT(), "resourceWrite", map[string]any{"uri": after, "data": "changed"}, nil); err == nil {
		t.Fatal("saved content must be read-only")
	}
	if err := c.Request(ctxT(), "disposeSession", map[string]any{"channel": sess}, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Subscribe(ctxT(), ahphost.ChangesetURI("changes")); err == nil {
		t.Fatal("disposed changeset still exists")
	}
	var result ahptypes.ResourceReadResult
	err = c.Request(ctxT(), "resourceRead", ahptypes.ResourceReadParams{Uri: after}, &result)
	var rpcErr *ahp.RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != ahptypes.ErrorCodeNotFound {
		t.Fatalf("disposed content: %v", err)
	}
}

func TestChangesetCancelAndCrash(t *testing.T) {
	for _, scenario := range []string{"slow", "crash"} {
		t.Run(scenario, func(t *testing.T) {
			e := startHost(t)
			c := e.connect("changes-"+scenario, true)
			_, chat, sub, mirror := c.newSession("changes-"+scenario, e.workdir)
			csSub, state := subscribeChangeset(t, c, "changes-"+scenario)
			startTurn(t, c, chat, "t1", "change-files "+scenario, nil)
			if scenario == "slow" {
				waitAction(t, sub, isType[*ahptypes.ChatResponsePartAction], mirror)
				a := &ahptypes.ChatTurnCancelledAction{Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: "t1"}
				if _, err := c.Dispatch(ctxT(), chat, ahptypes.StateAction{Value: a}); err != nil {
					t.Fatal(err)
				}
			}
			waitAction(t, sub, turnEnded, mirror)
			waitChangeset(t, csSub, state, changesetReady)
			if len(state.Files) != 2 {
				t.Fatalf("partial edits lost on %s: %+v", scenario, state)
			}
			startTurn(t, c, chat, "t2", "hi", nil)
			waitAction(t, sub, turnEnded, mirror)
			waitChangeset(t, csSub, state, changesetReady)
			if len(state.Files) != 2 {
				t.Fatal("baseline reset on process restart")
			}
		})
	}
}

func TestChangesetScanErrorPreservesFiles(t *testing.T) {
	e := startHost(t)
	c := e.connect("changes-error", true)
	_, chat, sub, mirror := c.newSession("changes-error", e.workdir)
	csSub, state := subscribeChangeset(t, c, "changes-error")
	startTurn(t, c, chat, "t1", "change-files", nil)
	waitAction(t, sub, turnEnded, mirror)
	waitChangeset(t, csSub, state, changesetReady)
	previous := canonical(t, state.Files)
	if err := os.RemoveAll(e.workdir); err != nil {
		t.Fatal(err)
	}
	startTurn(t, c, chat, "t2", "hi", nil)
	waitAction(t, sub, turnEnded, mirror)
	waitChangeset(t, csSub, state, func(e ahptypes.ActionEnvelope) bool {
		a, ok := e.Action.Value.(*ahptypes.ChangesetStatusChangedAction)
		return ok && a.Status == ahptypes.ChangesetStatusError
	})
	if state.Error == nil || canonical(t, state.Files) != previous {
		t.Fatal("scan failure discarded prior files")
	}
	if err := os.MkdirAll(e.workdir, 0o755); err != nil {
		t.Fatal(err)
	}
	startTurn(t, c, chat, "t3", "hi", nil)
	waitAction(t, sub, turnEnded, mirror)
	waitChangeset(t, csSub, state, changesetReady)
	if state.Error != nil || len(state.Files) != 1 || state.Files[0].Edit.After != nil {
		t.Fatalf("scan did not recover: %+v", state)
	}
}

func TestChangesetReconnect(t *testing.T) {
	e := startHost(t)
	a := e.connect("changes-away", true)
	_, chat, _, _ := a.newSession("replay-changes", e.workdir)
	snap, _, err := a.Subscribe(ctxT(), ahphost.ChangesetURI("replay-changes"))
	if err != nil {
		t.Fatal(err)
	}
	last := snap.Snapshot.FromSeq
	state := snap.Snapshot.State.Changeset
	_ = a.Shutdown(context.Background())
	b := e.connect("changes-driver", true)
	_, sub, err := b.Subscribe(ctxT(), chat)
	if err != nil {
		t.Fatal(err)
	}
	csSub, current := subscribeChangeset(t, b, "replay-changes")
	startTurn(t, b, chat, "t1", "change-files", nil)
	waitAction(t, sub, turnEnded, nil)
	waitChangeset(t, csSub, current, changesetReady)
	a2 := e.connect("changes-away", false)
	res, err := a2.Reconnect(ctxT(), "changes-away", last, []string{ahphost.ChangesetURI("replay-changes")})
	if err != nil {
		t.Fatal(err)
	}
	replay, ok := res.Value.(*ahptypes.ReconnectReplayResult)
	if !ok {
		t.Fatalf("expected replay: %T", res.Value)
	}
	for _, env := range replay.Actions {
		ahp.ApplyActionToChangeset(state, env.Action)
	}
	if canonical(t, state) != canonical(t, current) {
		t.Fatal("changeset replay diverged")
	}
	stranger := e.connect("", false)
	res, err = stranger.Reconnect(ctxT(), "changes-stranger", last, []string{ahphost.ChangesetURI("replay-changes")})
	if err != nil {
		t.Fatal(err)
	}
	fallback, ok := res.Value.(*ahptypes.ReconnectSnapshotResult)
	if !ok || len(fallback.Snapshots) != 1 || canonical(t, fallback.Snapshots[0].State.Changeset) != canonical(t, current) {
		t.Fatal("changeset snapshot fallback diverged")
	}
}
