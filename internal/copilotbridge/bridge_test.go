package copilotbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/perch/internal/ahphost"
	"github.com/dariopb/perch/internal/copilotacp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/microsoft/agent-host-protocol/clients/go/ahpws"
)

func fake(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "copilot")
	if out, err := exec.Command("go", "build", "-o", bin, "../testdata/fakecopilot").CombinedOutput(); err != nil {
		t.Fatalf("build fake: %v %s", err, out)
	}
	return bin
}
func wait(t *testing.T, h *ahphost.Host, fn func() bool) {
	t.Helper()
	until := time.Now().Add(8 * time.Second)
	for time.Now().Before(until) {
		ok := false
		h.Do(func() { ok = fn() })
		if ok {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out")
}
func setup(t *testing.T, opts Options) (*Bridge, *ahphost.Host, *ahp.Client) {
	t.Helper()
	return setupWithHostOptions(t, opts, ahphost.Options{})
}
func setupWithHostOptions(t *testing.T, opts Options, hostOptions ahphost.Options) (*Bridge, *ahphost.Host, *ahp.Client) {
	t.Helper()
	h := ahphost.New(hostOptions, []ahptypes.AgentInfo{AgentInfo()})
	b := New(h, opts)
	h.SetBackend(b)
	server := httptest.NewServer(&ahphost.WebSocketServer{Host: h})
	t.Cleanup(server.Close)
	t.Cleanup(b.Shutdown)
	tr, err := ahpws.Connect(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http")+"/ahp-bridge")
	if err != nil {
		t.Fatal(err)
	}
	c, err := ahp.Connect(context.Background(), tr, ahp.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
	if _, err = c.Initialize(context.Background(), "test-client", ahptypes.SupportedProtocolVersions(), nil); err != nil {
		t.Fatal(err)
	}
	return b, h, c
}
func create(t *testing.T, b *Bridge, h *ahphost.Host, c *ahp.Client, id, cwd string) {
	t.Helper()
	p := Provider
	var out any
	if err := c.Request(context.Background(), "createSession", ahptypes.CreateSessionParams{Channel: ahphost.SessionURI(id), Provider: &p, WorkingDirectories: []string{ahphost.PathToFileURI(cwd)}}, &out); err != nil {
		t.Fatal(err)
	}
	wait(t, h, func() bool { return b.sessions[ahphost.SessionURI(id)].ready })
	if _, _, err := c.Subscribe(context.Background(), ahphost.SessionURI(id)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Subscribe(context.Background(), ahphost.ChatURI(id)); err != nil {
		t.Fatal(err)
	}
}
func dispatch(t *testing.T, c *ahp.Client, id string, a ahptypes.StateAction) {
	t.Helper()
	if _, err := c.Dispatch(context.Background(), ahphost.ChatURI(id), a); err != nil {
		t.Fatal(err)
	}
}
func start(t *testing.T, c *ahp.Client, id, turn, text string, model *ahptypes.ModelSelection) {
	t.Helper()
	dispatch(t, c, id, action("chat/turnStarted", map[string]any{"turnId": turn, "startedAt": now(), "message": ahptypes.Message{Text: text, Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}, Model: model}}))
}
func settled(t *testing.T, b *Bridge, h *ahphost.Host, id string) {
	t.Helper()
	wait(t, h, func() bool {
		return !b.sessions[ahphost.SessionURI(id)].busy && h.ChatLocked(ahphost.ChatURI(id)).ActiveTurn == nil
	})
}
func chatJSON(h *ahphost.Host, id string) string {
	var data []byte
	h.Do(func() { data, _ = json.Marshal(h.ChatLocked(ahphost.ChatURI(id))) })
	return string(data)
}

func TestACPWorkingDirectoriesStreamingModelsAndPersistence(t *testing.T) {
	binary := fake(t)
	root := t.TempDir()
	a := filepath.Join(root, "a")
	bdir := filepath.Join(root, "b")
	_ = os.Mkdir(a, 0700)
	_ = os.Mkdir(bdir, 0700)
	gate := filepath.Join(root, "load-ready")
	opts := Options{ACP: copilotacp.Options{Binary: binary, Env: []string{"FAKE_ACP_STORE=" + filepath.Join(root, "history.json"), "FAKE_ACP_LOAD_GATE=" + gate}}, DefaultCWD: a, SessionsDir: filepath.Join(root, "registry")}
	b, h, c := setup(t, opts)
	create(t, b, h, c, "one", a)
	create(t, b, h, c, "two", bdir)
	management, _ := b.ManagementSession("one")
	if data := mustJSON(management); !strings.Contains(data, `"reasoning":"medium"`) || strings.Contains(data, `"attachCommand"`) {
		t.Fatal("Copilot running state was not advertised accurately")
	}
	h.Do(func() {
		if b.sessions[ahphost.SessionURI("one")].record.SessionID == b.sessions[ahphost.SessionURI("two")].record.SessionID {
			t.Error("sessions did not use distinct cwd")
		}
		if *h.RootLocked().ActiveSessions != 2 {
			t.Error("active count")
		}
	})
	const photo = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a0o0AAAAASUVORK5CYII="
	dispatch(t, c, "one", action("chat/turnStarted", map[string]any{
		"turnId": "turn-1", "startedAt": now(), "message": map[string]any{
			"text": "hello", "origin": map[string]any{"kind": "user"}, "model": map[string]any{"id": "other-model"},
			"attachments": []any{map[string]any{"type": "embeddedResource", "label": "Photo", "data": photo, "contentType": "image/png"}},
		},
	}))
	wait(t, h, func() bool {
		return strings.Contains(mustJSON(h.ChatLocked(ahphost.ChatURI("one"))), "reply:hello model:other-model")
	})
	settled(t, b, h, "one")
	if !strings.Contains(chatJSON(h, "one"), "thinking") {
		t.Fatal("reasoning missing")
	}
	b.Shutdown()
	restored, h2, c2 := setup(t, opts)
	n, err := restored.RestoreSessions()
	if err != nil || n != 2 {
		t.Fatalf("restore %d %v", n, err)
	}
	snapshot, subscription, err := c2.Subscribe(context.Background(), ahphost.ChatURI("one"))
	if err != nil {
		t.Fatal(err)
	}
	mirror := snapshot.Snapshot.State.Chat
	if len(mirror.Turns) != 0 {
		t.Fatal("fixture loaded history before the subscriber attached")
	}
	if err := os.WriteFile(gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	for len(mirror.Turns) == 0 {
		select {
		case event := <-subscription.Events():
			if event, ok := event.(ahp.SubscriptionEventAction); ok {
				switch kind := ahphost.ActionType(event.Envelope.Action); kind {
				case "chat/turnStarted", "chat/responsePart", "chat/delta", "chat/turnComplete":
					t.Fatalf("history replayed as a live action: %s", kind)
				}
				ahp.ApplyActionToChat(mirror, event.Envelope.Action)
			}
		case <-ctx.Done():
			t.Fatal("subscriber attached during ACP load never received historical turns")
		}
	}
	if len(mirror.Turns) != 1 || !strings.Contains(mustJSON(mirror), "reply:hello") {
		t.Fatal("restored history was not delivered to the existing subscription")
	}
	attachments := mirror.Turns[0].Message.Attachments
	if len(attachments) != 1 {
		t.Fatalf("restored photo lost: %+v", attachments)
	}
	if image, ok := attachments[0].Value.(*ahptypes.MessageEmbeddedResourceAttachment); !ok || image.Data != photo || image.ContentType != "image/png" {
		t.Fatalf("restored photo changed: %+v", attachments[0])
	}
	wait(t, h2, func() bool { return restored.sessions[ahphost.SessionURI("one")].ready })
	if !strings.Contains(chatJSON(h2, "one"), "reply:hello") {
		t.Fatal("ACP load did not recover history")
	}
	if _, _, err = c2.Subscribe(context.Background(), ahphost.ChatURI("one")); err != nil {
		t.Fatal(err)
	}
	start(t, c2, "one", "turn-restored", "again", nil)
	wait(t, h2, func() bool { return strings.Contains(mustJSON(h2.ChatLocked(ahphost.ChatURI("one"))), "reply:again") })
	var out any
	if err = c2.Request(context.Background(), "disposeSession", map[string]any{"channel": ahphost.SessionURI("one")}, &out); err != nil {
		t.Fatal(err)
	}
	if _, ok := restored.ManagementSession("one"); ok {
		t.Fatal("disposed session visible")
	}
}
func TestRestoreSkipsUnavailableWorkspaceAndKeepsRecord(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	opts := Options{
		ACP:         copilotacp.Options{Binary: fake(t), Env: []string{"FAKE_ACP_STORE=" + filepath.Join(root, "history.json")}},
		DefaultCWD:  root,
		SessionsDir: filepath.Join(root, "registry"),
	}
	b, h, c := setup(t, opts)
	const missingID = "copilot-initial"
	create(t, b, h, c, missingID, workspace)
	create(t, b, h, c, "healthy", root)
	b.Shutdown()
	if err := os.Remove(workspace); err != nil {
		t.Fatal(err)
	}

	b, h, c = setup(t, opts)
	if n, err := b.RestoreSessions(); err != nil || n != 1 {
		t.Fatalf("restored %d sessions, want 1: %v", n, err)
	}
	wait(t, h, func() bool { return b.sessions[ahphost.SessionURI("healthy")].ready })
	h.Do(func() {
		if h.SessionLocked(ahphost.SessionURI(missingID)) != nil {
			t.Error("session with unavailable workspace was published")
		}
		if err := b.CreateSession(ahptypes.CreateSessionParams{Channel: ahphost.SessionURI(missingID)}); err == nil {
			t.Error("new session could overwrite retained record")
		}
	})
	create(t, b, h, c, "new", root)
	b.Shutdown()
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}

	b, h, _ = setup(t, opts)
	if n, err := b.RestoreSessions(); err != nil || n != 3 {
		t.Fatalf("restored %d sessions, want 3: %v", n, err)
	}
	wait(t, h, func() bool {
		s := b.sessions[ahphost.SessionURI(missingID)]
		return s != nil && s.ready && s.record.CWD == workspace
	})
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }
func TestStreamingPublishesMetadataOnlyWhenChanged(t *testing.T) {
	updates := 0
	h := ahphost.New(ahphost.Options{Debug: true, Logf: func(format string, args ...any) {
		if strings.Contains(fmt.Sprintf(format, args...), "session/chatUpdated") {
			updates++
		}
	}}, []ahptypes.AgentInfo{AgentInfo()})
	b := New(h, Options{})
	defer b.Shutdown()
	s := &session{uri: ahphost.SessionURI("stream"), chat: ahphost.ChatURI("stream"), turn: "turn", started: time.Now(), tools: map[string]*tool{}, permissions: map[string]*permission{}}
	h.Do(func() {
		h.CreateSessionLocked(s.uri, &ahptypes.SessionState{Title: "Streaming", Status: ahptypes.SessionStatusIdle})
		h.CreateChatLocked(s.chat, newChat(s.chat, "Streaming", now()))
		b.emit(s, "chat/turnStarted", map[string]any{"turnId": s.turn, "startedAt": now(), "message": map[string]any{"text": "stream", "origin": map[string]any{"kind": "user"}}})
		b.publish(s)
		initial := updates
		u := update{SessionUpdate: "agent_message_chunk"}
		u.Content.Type, u.Content.Text = "text", "x"
		for i := 0; i < 1000; i++ {
			b.update(s, u, nil)
		}
		if updates != initial {
			t.Fatalf("text-only streaming emitted %d redundant metadata updates", updates-initial)
		}
		chat := h.ChatLocked(s.chat)
		part := chat.ActiveTurn.ResponseParts[0].Value.(*ahptypes.MarkdownResponsePart)
		if part.Content != strings.Repeat("x", 1000) {
			t.Fatal("streaming text lost")
		}
		b.emit(s, "chat/toolCallStart", map[string]any{"turnId": s.turn, "toolCallId": "approval", "toolName": "test", "displayName": "Test"})
		b.emit(s, "chat/toolCallReady", map[string]any{"turnId": s.turn, "toolCallId": "approval", "invocationMessage": "Approve"})
		b.publish(s)
		if updates != initial+1 {
			t.Fatal("confirmation status change not published")
		}
		b.update(s, update{SessionUpdate: "session_info_update", Title: "Renamed"}, nil)
		if updates != initial+2 {
			t.Fatal("title change not published")
		}
		b.finish(s, "", false)
		b.publish(s)
		if updates != initial+3 {
			t.Fatal("completion not published")
		}
	})
}

func TestACPApprovalCancellationQueueAndDeath(t *testing.T) {
	binary := fake(t)
	cwd := t.TempDir()
	b, h, c := setup(t, Options{ACP: copilotacp.Options{Binary: binary}, DefaultCWD: cwd})
	create(t, b, h, c, "s", cwd)
	for _, decision := range []struct {
		selected string
		approve  bool
	}{{"allow", true}, {"session-allow", true}, {"deny", false}} {
		tid, selected, approve := decision.selected, decision.selected, decision.approve
		start(t, c, "s", tid, "permission", nil)
		wait(t, h, func() bool { return len(b.sessions[ahphost.SessionURI("s")].permissions) == 1 })
		if !strings.Contains(chatJSON(h, "s"), `"status":"pending-confirmation"`) {
			t.Fatal("approval was not surfaced as pending")
		}
		dispatch(t, c, "s", action("chat/toolCallConfirmed", map[string]any{"turnId": tid, "toolCallId": "tool-1", "approved": approve, "selectedOptionId": selected}))
		wait(t, h, func() bool { return !b.sessions[ahphost.SessionURI("s")].busy })
		if !strings.Contains(chatJSON(h, "s"), "selected:"+selected) {
			t.Fatalf("permission decision not returned: %s", chatJSON(h, "s"))
		}
		h.Do(func() {
			if reason := b.ValidateClientAction(ahphost.ChatURI("s"), action("chat/toolCallConfirmed", map[string]any{"turnId": tid, "toolCallId": "tool-1", "approved": true}), "late-client"); reason == "" {
				t.Error("duplicate approval accepted")
			}
		})
	}
	start(t, c, "s", "cancel", "wait", nil)
	wait(t, h, func() bool { return strings.Contains(mustJSON(h.ChatLocked(ahphost.ChatURI("s"))), "waiting") })
	dispatch(t, c, "s", action("chat/pendingMessageSet", map[string]any{"id": "followup", "kind": "queued", "message": map[string]any{"text": "queued hello", "origin": map[string]any{"kind": "user"}}}))
	dispatch(t, c, "s", action("chat/turnCancelled", map[string]any{"turnId": "cancel", "duration": 0}))
	wait(t, h, func() bool {
		return strings.Contains(mustJSON(h.ChatLocked(ahphost.ChatURI("s"))), "reply:queued hello")
	})
	settled(t, b, h, "s")
	start(t, c, "s", "death", "crash", nil)
	wait(t, h, func() bool {
		return h.SessionLocked(ahphost.SessionURI("s")).Lifecycle == ahptypes.SessionLifecycleFailed
	})
	if !strings.Contains(chatJSON(h, "s"), "Copilot") {
		t.Fatal("upstream death not reported")
	}
}
func TestDisposeUnblocksPermissionAndShutdown(t *testing.T) {
	cwd := t.TempDir()
	b, h, c := setup(t, Options{ACP: copilotacp.Options{Binary: fake(t)}, DefaultCWD: cwd})
	create(t, b, h, c, "s", cwd)
	start(t, c, "s", "permission", "permission", nil)
	wait(t, h, func() bool { return len(b.sessions[ahphost.SessionURI("s")].permissions) == 1 })
	var out any
	if err := c.Request(context.Background(), "disposeSession", map[string]any{"channel": ahphost.SessionURI("s")}, &out); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { b.Shutdown(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("permission blocked shutdown")
	}
}
func TestCancelBeforePromptDoesNotCancelNextQueuedTurn(t *testing.T) {
	cwd := t.TempDir()
	b, h, c := setup(t, Options{ACP: copilotacp.Options{Binary: fake(t)}, DefaultCWD: cwd})
	create(t, b, h, c, "s", cwd)
	start(t, c, "s", "early", "must not execute", &ahptypes.ModelSelection{Id: "delayed-model"})
	wait(t, h, func() bool { return b.sessions[ahphost.SessionURI("s")].model == "delayed-model" })
	dispatch(t, c, "s", action("chat/pendingMessageSet", map[string]any{"id": "next", "kind": "queued", "message": map[string]any{"text": "after early cancel", "origin": map[string]any{"kind": "user"}}}))
	dispatch(t, c, "s", action("chat/turnCancelled", map[string]any{"turnId": "early", "duration": 0}))
	wait(t, h, func() bool {
		return strings.Contains(mustJSON(h.ChatLocked(ahphost.ChatURI("s"))), "reply:after early cancel")
	})
	settled(t, b, h, "s")
	h.Do(func() {
		ch := h.ChatLocked(ahphost.ChatURI("s"))
		if len(ch.Turns) != 2 || len(ch.Turns[0].ResponseParts) != 0 {
			t.Error("cancelled prompt executed or cancelled its replacement")
		}
	})
}

func TestUnavailableCLIIsReportedWithoutLosingRegistry(t *testing.T) {
	cwd := t.TempDir()
	registry := filepath.Join(t.TempDir(), "registry")
	b, h, _ := setup(t, Options{ACP: copilotacp.Options{Binary: filepath.Join(cwd, "missing")}, DefaultCWD: cwd, SessionsDir: registry})
	h.Do(func() {
		if err := b.CreateSession(ahptypes.CreateSessionParams{Channel: ahphost.SessionURI("failed")}); err != nil {
			t.Error(err)
		}
	})
	wait(t, h, func() bool {
		return h.SessionLocked(ahphost.SessionURI("failed")).Lifecycle == ahptypes.SessionLifecycleFailed
	})
	if m, ok := b.ManagementSession("failed"); !ok || m.Connected || m.Starting {
		t.Error("bad failure management state")
	}
	data, err := os.ReadFile(filepath.Join(registry, "sessions.json"))
	if err != nil || !strings.Contains(string(data), "failed") {
		t.Error("failed session registry was lost")
	}
}

func TestAttachmentBoundsAndIsolation(t *testing.T) {
	cwd := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	_ = os.WriteFile(outside, []byte("private"), 0600)
	if err := os.Symlink(outside, filepath.Join(cwd, "escape")); err != nil {
		t.Skip(err)
	}
	msg := ahptypes.Message{Text: "read", Attachments: []ahptypes.MessageAttachment{{Value: &ahptypes.MessageResourceAttachment{Type: ahptypes.MessageAttachmentKindResource, Uri: ahphost.PathToFileURI(filepath.Join(cwd, "escape"))}}}}
	if _, err := promptBlocks(msg, cwd, false); err == nil {
		t.Fatal("read outside workspace")
	}
}
