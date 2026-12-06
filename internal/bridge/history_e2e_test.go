package bridge_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func historyHash(s string) string { v := sha256.Sum256([]byte(s)); return hex.EncodeToString(v[:]) }
func seedPagedHistory(t *testing.T, dir, work string, turns, resetAfter int) (string, ahptypes.Message, string) {
	t.Helper()
	cid := "conv-history"
	storage := "00112233445566778899aabbccddeeff"
	store := filepath.Join(dir, "stores", storage)
	if err := os.MkdirAll(store, 0700); err != nil {
		t.Fatal(err)
	}
	original := ahptypes.Message{Text: "Original archived upload", Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}, Attachments: []ahptypes.MessageAttachment{
		{Value: &ahptypes.MessageEmbeddedResourceAttachment{Type: ahptypes.MessageAttachmentKindEmbeddedResource, Label: "old photo.png", ContentType: "image/png", Data: "AQID"}},
		{Value: &ahptypes.MessageResourceAttachment{Type: ahptypes.MessageAttachmentKindResource, Label: "old document.txt", Uri: "zot-attachment:/00112233445566778899aabbccddeeff", ContentType: func() *string { v := "text/plain"; return &v }()}},
	}}
	var entries []any
	for i := 0; i < turns; i++ {
		if i == resetAfter {
			entries = append(entries, map[string]any{"id": "reset", "type": "reset", "content": "reset", "conversation_id": cid})
		}
		entries = append(entries, map[string]any{"id": fmt.Sprintf("user-%d", i), "conversation_id": cid, "submission_id": fmt.Sprintf("sid-%d", i), "type": "user", "content": fmt.Sprintf("message-%d", i)}, map[string]any{"id": fmt.Sprintf("assistant-%d", i), "conversation_id": cid, "type": "assistant", "message": map[string]any{"content": []any{map[string]any{"text": fmt.Sprintf("answer-%d", i)}}}})
	}
	write := func(path string, v any) {
		t.Helper()
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dir, "sessions.json"), map[string]any{"version": 1, "sessions": []any{map[string]any{"id": "history", "cwd": work, "title": "History", "createdAt": "2026-01-01T00:00:00Z", "storageId": storage, "conversationId": cid}}})
	write(filepath.Join(store, "fake-continuous.json"), map[string]any{"revision": len(entries), "conversations": map[string]any{cid: map[string]any{"id": cid, "revision": len(entries), "config": map[string]any{"provider": "fakeprov", "model": "fake-large", "reasoning": "medium"}, "entries": entries}}})
	metadataDir := filepath.Join(store, "ahp-messages", historyHash(cid))
	if err := os.MkdirAll(metadataDir, 0700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(original)
	write(filepath.Join(metadataDir, historyHash("request-old")+".json"), struct {
		Version int `json:"version"`
		zotrpc.PreparedMessage
	}{1, zotrpc.PreparedMessage{RequestID: "request-old", ConversationID: cid, SubmissionID: "sid-0", TurnID: "original-old-turn", Message: raw, Resources: map[string]zotrpc.MessageResource{"zot-attachment:/00112233445566778899aabbccddeeff": {Data: []byte("archived document bytes"), ContentType: "text/plain"}}}})
	return cid, original, store
}
func TestOlderHistoryFetchPublishesCompleteTurnsAndPreservesAttachments(t *testing.T) {
	dir, work := restartSessionsDir(t), t.TempDir()
	_, original, _ := seedPagedHistory(t, dir, work, 1500, -1)
	calls := filepath.Join(t.TempDir(), "model-calls")
	e, commands := continuousEnv(t, bridge.Options{SessionsDir: dir, DefaultCWD: work, Zot: zotrpc.Options{Env: []string{"FAKECONT_SUBMIT_LOG=" + calls}}})
	if n, err := e.bridge.RestoreSessions(); err != nil || n != 1 {
		t.Fatalf("restore %d %v", n, err)
	}
	attachment(t, commands)
	c := e.connect("history-client", true)
	chat := ahphost.ChatURI("history")
	snap, sub, err := c.Subscribe(ctxT(), chat)
	if err != nil {
		t.Fatal(err)
	}
	state := snap.Snapshot.State.Chat
	if len(state.Turns) != 500 || state.TurnsNextCursor == nil || state.Turns[0].Message.Text != "message-1000" {
		t.Fatalf("initial page turns=%d cursor=%v", len(state.Turns), state.TurnsNextCursor)
	}
	firstCursor := *state.TurnsNextCursor
	for expected := 1000; expected <= 1500; expected += 500 {
		cursor := state.TurnsNextCursor
		if err := c.Request(ctxT(), "fetchTurns", ahptypes.FetchTurnsParams{Channel: chat, Cursor: cursor}, nil); err != nil {
			t.Fatal(err)
		}
		waitAction(t, sub, func(e ahptypes.ActionEnvelope) bool {
			if _, ok := e.Action.Value.(*ahptypes.ChatTurnStartedAction); ok {
				t.Fatal("older history replayed as live model turn")
			}
			_, ok := e.Action.Value.(*ahptypes.ChatTurnsLoadedAction)
			return ok
		}, state)
		if len(state.Turns) != expected || state.ActiveTurn != nil {
			t.Fatalf("loaded turns=%d expected=%d", len(state.Turns), expected)
		}
	}
	if state.TurnsNextCursor != nil {
		t.Fatal("older cursor not exhausted")
	}
	if state.Turns[0].Id != "original-old-turn" || canonical(t, state.Turns[0].Message) != canonical(t, original) {
		t.Fatal("oldest structured attachment message lost")
	}
	attachmentRead(t, c, original.Attachments[1].Value.(*ahptypes.MessageResourceAttachment).Uri, []byte("archived document bytes"), "text/plain")
	for i, turn := range state.Turns {
		if i > 0 && turn.Message.Text != fmt.Sprintf("message-%d", i) {
			t.Fatalf("turn ordering %d", i)
		}
	}
	if err := c.Request(ctxT(), "fetchTurns", ahptypes.FetchTurnsParams{Channel: chat, Cursor: &firstCursor}, nil); err != nil {
		t.Fatal("recognized repeated cursor not idempotent", err)
	}
	current, _, err := c.Subscribe(ctxT(), chat)
	if err != nil || len(current.Snapshot.State.Chat.Turns) != 1500 {
		t.Fatal("repeated page duplicated history")
	}
	bad := "not-a-history-cursor"
	if err := c.Request(ctxT(), "fetchTurns", ahptypes.FetchTurnsParams{Channel: chat, Cursor: &bad}, nil); err == nil {
		t.Fatal("unrecognized cursor accepted")
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatal("pagination caused a model admission")
	}
	// A fresh client gets authoritative loaded turns and can read the same bytes.
	fresh := e.connect("history-fresh", true)
	freshSnap, _, err := fresh.Subscribe(ctxT(), chat)
	if err != nil {
		t.Fatal(err)
	}
	if len(freshSnap.Snapshot.State.Chat.Turns) != 1500 {
		t.Fatal("turnsLoaded not included in authoritative snapshot")
	}
	result, err := fresh.ResourceRead(ctxT(), ahptypes.ResourceReadParams{Uri: original.Attachments[1].Value.(*ahptypes.MessageResourceAttachment).Uri})
	data, _ := base64.StdEncoding.DecodeString(result.Data)
	if err != nil || !bytes.Equal(data, []byte("archived document bytes")) {
		t.Fatal("old attachment resource not authorized for subscribed client")
	}
}
func TestOlderHistoryCrossesResetOnlyAsReadOnlyArchive(t *testing.T) {
	dir, work := restartSessionsDir(t), t.TempDir()
	seedPagedHistory(t, dir, work, 1500, 750)
	e, commands := continuousEnv(t, bridge.Options{SessionsDir: dir, DefaultCWD: work})
	if _, err := e.bridge.RestoreSessions(); err != nil {
		t.Fatal(err)
	}
	attachment(t, commands)
	c := e.connect("reset-history", true)
	chat := ahphost.ChatURI("history")
	snap, sub, err := c.Subscribe(ctxT(), chat)
	if err != nil {
		t.Fatal(err)
	}
	state := snap.Snapshot.State.Chat
	if state.TurnsNextCursor == nil || len(state.Turns) != 500 {
		t.Fatal("expected truncated post-reset history")
	}
	for state.TurnsNextCursor != nil {
		if err := c.Request(ctxT(), "fetchTurns", ahptypes.FetchTurnsParams{Channel: chat, Cursor: state.TurnsNextCursor}, nil); err != nil {
			t.Fatal(err)
		}
		waitAction(t, sub, func(e ahptypes.ActionEnvelope) bool {
			_, ok := e.Action.Value.(*ahptypes.ChatTurnsLoadedAction)
			return ok
		}, state)
	}
	if len(state.Turns) != 1500 || state.ActiveTurn != nil {
		t.Fatal("archived history missing or incorrectly active")
	}
	for i, turn := range state.Turns {
		var archived struct{ Archived, ReadOnly bool }
		_ = json.Unmarshal(turn.Message.Meta["zot.archivedHistory"], &archived)
		if (i < 750) != (archived.Archived && archived.ReadOnly) {
			t.Fatalf("archive marker at turn %d", i)
		}
	}
}
