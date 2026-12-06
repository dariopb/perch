package bridge_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestPreResetMessagesAreBrowsableArchiveWithoutRestoringModelContext(t *testing.T) {
	dir, work := restartSessionsDir(t), t.TempDir()
	_, original, store := seedPagedHistory(t, dir, work, 45, 42)
	calls := filepath.Join(t.TempDir(), "model-calls")
	e, commands := continuousEnv(t, bridge.Options{SessionsDir: dir, DefaultCWD: work, Zot: zotrpc.Options{Env: []string{"FAKECONT_SUBMIT_LOG=" + calls}}})
	if _, err := e.bridge.RestoreSessions(); err != nil {
		t.Fatal(err)
	}
	attachment(t, commands)
	c := e.connect("archive-history", true)
	chat := ahphost.ChatURI("history")
	snap, sub, err := c.Subscribe(ctxT(), chat)
	if err != nil {
		t.Fatal(err)
	}
	state := snap.Snapshot.State.Chat
	if len(state.Turns) != 3 || state.Turns[0].Message.Text != "message-42" || state.TurnsNextCursor == nil {
		t.Fatal("post-reset view did not advertise its retained archive")
	}
	before, err := os.ReadFile(filepath.Join(store, "fake-continuous.json"))
	if err != nil {
		t.Fatal(err)
	}
	current := state.Turns[0].Id
	if err := c.Request(ctxT(), "fetchTurns", ahptypes.FetchTurnsParams{Channel: chat, Cursor: state.TurnsNextCursor}, nil); err != nil {
		t.Fatal(err)
	}
	waitAction(t, sub, func(e ahptypes.ActionEnvelope) bool {
		if _, ok := e.Action.Value.(*ahptypes.ChatTurnStartedAction); ok {
			t.Fatal("archive started a model turn")
		}
		_, ok := e.Action.Value.(*ahptypes.ChatTurnsLoadedAction)
		return ok
	}, state)
	if len(state.Turns) != 45 || state.ActiveTurn != nil || state.TurnsNextCursor != nil || state.Turns[42].Id != current {
		t.Fatal("archive corrupted current history or duplicated turns")
	}
	for i, turn := range state.Turns {
		var marker struct {
			Archived      bool
			ReadOnly      bool
			ResetSequence uint64
		}
		_ = json.Unmarshal(turn.Message.Meta["zot.archivedHistory"], &marker)
		if i < 42 {
			if !marker.Archived || !marker.ReadOnly || marker.ResetSequence != 85 {
				t.Fatalf("archive marker missing at %d", i)
			}
		} else if marker.Archived {
			t.Fatal("post-reset current turn marked archived")
		}
	}
	// Structured attachment content survives archival marking unchanged.
	if canonical(t, state.Turns[0].Message.Attachments) != canonical(t, original.Attachments) {
		t.Fatal("archived attachments changed")
	}
	attachmentRead(t, c, original.Attachments[1].Value.(*ahptypes.MessageResourceAttachment).Uri, []byte("archived document bytes"), "text/plain")
	after, err := os.ReadFile(filepath.Join(store, "fake-continuous.json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("archive browsing wrote to zot's durable history/context")
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatal("archive browsing admitted a model request")
	}
	// An old archived turn is not a valid active-turn cancellation target.
	if _, err := c.Dispatch(ctxT(), chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnCancelledAction{Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: state.Turns[0].Id, Duration: 0}}); err != nil {
		t.Fatal(err)
	}
	waitAction(t, sub, func(e ahptypes.ActionEnvelope) bool { return e.RejectionReason != nil }, state)
}
