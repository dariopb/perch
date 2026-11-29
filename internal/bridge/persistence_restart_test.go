package bridge_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func restartSessionsDir(t *testing.T) string {
	t.Helper()
	// Isolate the persistent registry from other bridge tests.
	dir, err := os.MkdirTemp("", "br-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

type restartRecord struct {
	ID, CWD, Title, CreatedAt, StorageID, ConversationID string
}

func restartRecords(t *testing.T, dir string) []restartRecord {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var registry struct {
		Sessions []restartRecord
	}
	if err := json.Unmarshal(data, &registry); err != nil {
		t.Fatal(err)
	}
	return registry.Sessions
}

func restartSnapshot(t *testing.T, endpoint, conversation string) zotcontinuous.Snapshot {
	t.Helper()
	view, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Endpoint: endpoint, Conversation: conversation})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { view.Close(); <-view.Done() }()
	return view.Initial()
}

func restartSummary(t *testing.T, c *client) ahptypes.SessionSummary {
	t.Helper()
	var result ahptypes.ListSessionsResult
	if err := c.Request(ctxT(), "listSessions", map[string]any{"channel": ahphost.RootURI}, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Items) != 1 {
		t.Fatalf("sessions: %+v", result.Items)
	}
	return result.Items[0]
}

func TestDurableRestartRestoresHistoryAndIdentity(t *testing.T) {
	dir := restartSessionsDir(t)
	e, commands := continuousEnv(t, bridge.Options{SessionsDir: dir})
	c := e.connect("before-restart", true)
	sess, chat, sub, mirror := c.newSession("restart", e.workdir)
	endpoint, conversation := attachment(t, commands)
	for i, text := range []string{"first durable prompt", "second durable prompt"} {
		startTurn(t, c, chat, []string{"first", "second"}[i], text, &ahptypes.ModelSelection{Id: "fake-small"})
		end := waitAction(t, sub, turnEnded, mirror)
		if !isType[*ahptypes.ChatTurnCompleteAction](end) {
			t.Fatalf("seed turn failed: %s", canonical(t, end.Action))
		}
	}
	// A user rename, rather than just the auto-title, must survive restoration.
	if _, err := c.Dispatch(ctxT(), sess, ahptypes.StateAction{Value: &ahptypes.SessionTitleChangedAction{
		Type: ahptypes.ActionTypeSessionTitleChanged, Title: "Persistent title",
	}}); err != nil {
		t.Fatal(err)
	}
	before := restartSummary(t, c)
	records := restartRecords(t, dir)
	if len(records) != 1 {
		t.Fatalf("records: %+v", records)
	}
	record := records[0]
	if record.Title != "Persistent title" || record.CreatedAt != before.CreatedAt || record.CreatedAt == "" || record.ConversationID != conversation {
		t.Fatalf("saved identity: %+v, summary: %+v", record, before)
	}
	store := filepath.Join(dir, "stores", record.StorageID)
	initial := restartSnapshot(t, endpoint, conversation)
	if len(initial.Entries) != 6 || initial.Conversation.Config.Model != "fake-small" || initial.Conversation.Revision == 0 {
		t.Fatalf("seed history/config: %s", canonical(t, initial))
	}
	e.bridge.Shutdown()
	if _, err := os.Stat(filepath.Join(store, "fake-continuous.json")); err != nil {
		t.Fatalf("shutdown did not preserve history store: %v", err)
	}
	if got := restartRecords(t, dir); len(got) != 1 || got[0] != record {
		t.Fatalf("shutdown changed registry: %+v", got)
	}

	e2, commands2 := continuousEnv(t, bridge.Options{SessionsDir: dir, DefaultCWD: e.workdir})
	if count, err := e2.bridge.RestoreSessions(); err != nil || count != 1 {
		t.Fatalf("restore: count=%d err=%v", count, err)
	}
	endpoint2, conversation2 := attachment(t, commands2)
	if endpoint2 == endpoint || conversation2 != conversation {
		t.Fatalf("restored attachment: %s / %s; want %s / %s", endpoint2, conversation2, endpoint, conversation)
	}
	c2 := e2.connect("after-restart", true)
	ssnap, ssub, err := c2.Subscribe(ctxT(), sess)
	if err != nil {
		t.Fatal(err)
	}
	if ssnap.Snapshot.State.Session.Lifecycle != ahptypes.SessionLifecycleReady {
		waitAction(t, ssub, isType[*ahptypes.SessionReadyAction], nil)
	}
	after := restartSummary(t, c2)
	if after.Resource != before.Resource || after.Title != before.Title || after.CreatedAt != before.CreatedAt || canonical(t, after.WorkingDirectories) != canonical(t, before.WorkingDirectories) {
		t.Fatalf("identity changed:\nbefore: %+v\nafter: %+v", before, after)
	}
	if after.DefaultChat == nil || *after.DefaultChat != chat || len(after.Chats) != 1 || after.Chats[0].Title != before.Title {
		t.Fatalf("restored chat catalogue: %+v", after)
	}
	csnap, csub, err := c2.Subscribe(ctxT(), chat)
	if err != nil {
		t.Fatal(err)
	}
	restored := *csnap.Snapshot.State.Chat
	if len(restored.Turns) != 2 || restored.ActiveTurn != nil {
		t.Fatalf("restored chat: %s", canonical(t, restored))
	}
	for i, turn := range restored.Turns {
		if turn.Message.Text != mirror.Turns[i].Message.Text || turn.State != ahptypes.TurnStateComplete {
			t.Fatalf("restored turn %d: %s", i, canonical(t, turn))
		}
		// Replay generates new AHP IDs/times; compare committed response content.
		if len(turn.ResponseParts) != len(mirror.Turns[i].ResponseParts) {
			t.Fatalf("restored response parts: %s", canonical(t, turn.ResponseParts))
		}
		for _, part := range turn.ResponseParts {
			switch p := part.Value.(type) {
			case *ahptypes.MarkdownResponsePart:
				if p.Content != "Hello from continuous." {
					t.Fatalf("restored assistant text: %q", p.Content)
				}
			case *ahptypes.ToolCallResponsePart:
				call, ok := p.ToolCall.Value.(*ahptypes.ToolCallCompletedState)
				if !ok || !call.Success || call.ToolName != "bash" {
					t.Fatalf("restored tool result: %s", canonical(t, p))
				}
			}
		}
	}
	if got := restartRecords(t, dir); len(got) != 1 || got[0] != record {
		t.Fatalf("restoration changed durable metadata: %+v", got)
	}
	loaded := restartSnapshot(t, endpoint2, conversation2)
	if canonical(t, loaded) != canonical(t, initial) {
		t.Fatalf("host store changed across restart:\nbefore: %s\nafter: %s", canonical(t, initial), canonical(t, loaded))
	}
	if count, err := e2.bridge.RestoreSessions(); err != nil || count != 0 {
		t.Fatalf("repeat restore: count=%d err=%v", count, err)
	}
	startTurn(t, c2, chat, "third", "after restart", nil)
	waitAction(t, csub, isType[*ahptypes.ChatTurnCompleteAction], &restored)
	if len(restored.Turns) != 3 {
		t.Fatalf("continuation lost/duplicated history: %d turns", len(restored.Turns))
	}
	assertConverged(t, c2, chat, &restored)

	if !e2.bridge.StopManagementSession("restart") {
		t.Fatal("explicit deletion failed")
	}
	deadline := time.Now().Add(6 * time.Second)
	for {
		_, err := os.Stat(store)
		if os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("explicit deletion retained store: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if records := restartRecords(t, dir); len(records) != 0 {
		t.Fatalf("explicit deletion retained registry: %+v", records)
	}
	if count, err := e2.bridge.RestoreSessions(); err != nil || count != 0 {
		t.Fatalf("deleted session restored: count=%d err=%v", count, err)
	}
}

func TestDurableManagedCrashRestartsSameConversation(t *testing.T) {
	dir := restartSessionsDir(t)
	e, commands := continuousEnv(t, bridge.Options{SessionsDir: dir})
	c := e.connect("durable-crash", true)
	_, chat, sub, mirror := c.newSession("durable-crash", e.workdir)
	endpoint, conversation := attachment(t, commands)
	startTurn(t, c, chat, "seed", "before host exit", &ahptypes.ModelSelection{Id: "fake-small"})
	waitAction(t, sub, isType[*ahptypes.ChatTurnCompleteAction], mirror)
	before := restartSnapshot(t, endpoint, conversation)
	startTurn(t, c, chat, "crash", "crash now", nil)
	waitAction(t, sub, isType[*ahptypes.ChatErrorAction], mirror)
	startTurn(t, c, chat, "recovery", "after host exit", nil)
	endpoint2, conversation2 := attachment(t, commands)
	waitAction(t, sub, isType[*ahptypes.ChatTurnCompleteAction], mirror)
	if endpoint2 == endpoint || conversation2 != conversation {
		t.Fatalf("crash recovery did not replace runtime socket or changed conversation: %s / %s", endpoint2, conversation2)
	}
	after := restartSnapshot(t, endpoint2, conversation2)
	if after.Chain != nil || after.Conversation.Config.Model != "fake-small" || after.Revision <= before.Revision {
		t.Fatalf("recovered state: %s", canonical(t, after))
	}
	// The crashing run never answered, but admission must be durable before
	// its asynchronous worker exits. Old entries must not be overwritten.
	if len(after.Entries) != 7 || canonical(t, after.Entries[:3]) != canonical(t, before.Entries) {
		t.Fatalf("crash lost history: %s", canonical(t, after.Entries))
	}
	if after.Entries[3].Content != "crash now" || after.Entries[4].Content != "after host exit" {
		t.Fatalf("admitted prompts lost: %s", canonical(t, after.Entries))
	}
	if len(mirror.Turns) != 3 || mirror.ActiveTurn != nil {
		t.Fatalf("crash recovery chat: %s", canonical(t, mirror))
	}
	assertConverged(t, c, chat, mirror)
}
