package bridge_test

import (
	"bufio"
	"encoding/json"
	"net"
	"testing"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestLiveResetRefreshesArchiveCursorWithoutReconnection(t *testing.T) {
	dir, work := restartSessionsDir(t), t.TempDir()
	seedPagedHistory(t, dir, work, 45, 42)
	e, commands := continuousEnv(t, bridge.Options{SessionsDir: dir, DefaultCWD: work})
	if _, err := e.bridge.RestoreSessions(); err != nil {
		t.Fatal(err)
	}
	endpoint, cid := attachment(t, commands)
	client := e.connect("live-archive-reset", true)
	chat := ahphost.ChatURI("history")
	snap, sub, err := client.Subscribe(ctxT(), chat)
	if err != nil {
		t.Fatal(err)
	}
	state := snap.Snapshot.State.Chat
	old := *state.TurnsNextCursor
	conn, err := net.Dial("unix", endpoint)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{"id": "reset-fixture", "method": "conversation.reset", "params": map[string]any{"id": cid}})
	if _, err := conn.Write(append(data, '\n')); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	raw, err := reader.ReadBytes('\n')
	conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	var reply struct{ Success bool }
	if json.Unmarshal(raw, &reply) != nil || !reply.Success {
		t.Fatal("fixture reset failed")
	}
	waitAction(t, sub, func(e ahptypes.ActionEnvelope) bool {
		a, ok := e.Action.Value.(*ahptypes.ChatTurnsLoadedAction)
		return ok && a.TurnsNextCursor != nil
	}, state)
	if len(state.Turns) != 0 || state.ActiveTurn != nil || state.TurnsNextCursor == nil || *state.TurnsNextCursor == old {
		t.Fatal("live reset did not expose a fresh archive cursor")
	}
	if err := client.Request(ctxT(), "fetchTurns", ahptypes.FetchTurnsParams{Channel: chat, Cursor: &old}, nil); err == nil {
		t.Fatal("old reset epoch cursor remained valid")
	}
	if err := client.Request(ctxT(), "fetchTurns", ahptypes.FetchTurnsParams{Channel: chat, Cursor: state.TurnsNextCursor}, nil); err != nil {
		t.Fatal(err)
	}
	waitAction(t, sub, func(e ahptypes.ActionEnvelope) bool {
		_, ok := e.Action.Value.(*ahptypes.ChatTurnsLoadedAction)
		return ok
	}, state)
	if len(state.Turns) != 45 || state.ActiveTurn != nil {
		t.Fatal("retained pre-reset archive not recoverable without reconnect")
	}
}
