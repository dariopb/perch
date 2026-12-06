package bridge_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type attachmentLogs struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (l *attachmentLogs) printf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(&l.data, format, args...)
	l.data.WriteByte('\n')
}
func (l *attachmentLogs) text() string { l.mu.Lock(); defer l.mu.Unlock(); return l.data.String() }
func attachmentEnv(t *testing.T, dir, work, submitLog string, logs *attachmentLogs) (*env, <-chan string) {
	t.Helper()
	commands := make(chan string, 16)
	h := ahphost.New(ahphost.Options{ServerName: "fixture", Debug: true, Resources: &ahphost.LocalFiles{}, Logf: logs.printf}, []ahptypes.AgentInfo{bridge.AgentInfo(zotrpc.State{Provider: "fakeprov", Model: "fake-large"}, nil)})
	b := bridge.New(h, bridge.Options{SessionsDir: dir, DefaultCWD: work, Zot: zotrpc.Options{Binary: fakeZot, Env: []string{"FAKECONT_SUBMIT_LOG=" + submitLog}}, Logf: func(format string, args ...any) {
		logs.printf(format, args...)
		if strings.Contains(format, "attach a TUI:") {
			commands <- fmt.Sprintf(format, args...)
		}
	}})
	server := &ahphost.WebSocketServer{Host: h, Token: token}
	ln, err := server.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Shutdown(); ln.Close() })
	return &env{t: t, url: "ws://" + ln.Addr().String() + "/ahp-bridge?tkn=" + token, workdir: work, bridge: b}, commands
}
func attachmentRead(t *testing.T, c *client, uri string, want []byte, mime string) {
	t.Helper()
	encoding := ahptypes.ContentEncodingBase64
	result, err := c.ResourceRead(ctxT(), ahptypes.ResourceReadParams{Uri: uri, Encoding: &encoding})
	if err != nil {
		t.Fatal(err)
	}
	data, err := base64.StdEncoding.DecodeString(result.Data)
	if err != nil || !bytes.Equal(data, want) || result.ContentType == nil || *result.ContentType != mime {
		t.Fatalf("attachment read mismatch: encoding=%s type=%v size=%v err=%v", result.Encoding, result.ContentType, result.Size, err)
	}
}
func TestAttachmentsLiveSnapshotReconnectAndDurableRestart(t *testing.T) {
	dir, work := restartSessionsDir(t), t.TempDir()
	submitLog := filepath.Join(t.TempDir(), "submissions")
	logs := &attachmentLogs{}
	e, commands := attachmentEnv(t, dir, work, submitLog, logs)
	a := e.connect("attachment-a", true)
	sess, chat, _, _ := a.newSession("attachments", work)
	attachment(t, commands)
	b := e.connect("attachment-b", true)
	snap, bsub, err := b.Subscribe(ctxT(), chat)
	if err != nil {
		t.Fatal(err)
	}
	mirror := snap.Snapshot.State.Chat
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAusB9Wl6kjwAAAAASUVORK5CYII="
	document := []byte("DOCUMENT-PAYLOAD-SECRET\nsecond line")
	path := filepath.Join(work, "source document #%.txt")
	if err := os.WriteFile(path, document, 0600); err != nil {
		t.Fatal(err)
	}
	imageKind, documentKind := "image", "document"
	mime := "text/plain"
	nonce := "source-nonce"
	selection := &ahptypes.TextSelection{Range: ahptypes.TextRange{Start: ahptypes.TextPosition{Line: 0, Character: 0}, End: ahptypes.TextPosition{Line: 1, Character: 0}}}
	rng := &ahptypes.TextRange{Start: ahptypes.TextPosition{Line: 0, Character: 6}, End: ahptypes.TextPosition{Line: 0, Character: 14}}
	photo := ahptypes.MessageAttachment{Value: &ahptypes.MessageEmbeddedResourceAttachment{Type: ahptypes.MessageAttachmentKindEmbeddedResource, Label: "portrait #%.png", DisplayKind: &imageKind, ContentType: "image/png", Data: png, Meta: map[string]json.RawMessage{"credential": json.RawMessage(`"CREDENTIAL-SENTINEL"`)}, Extra: map[string]json.RawMessage{"futureDisplay": json.RawMessage(`{"zoom":2}`)}}}
	doc := ahptypes.MessageAttachment{Value: &ahptypes.MessageResourceAttachment{Type: ahptypes.MessageAttachmentKindResource, Label: "notes #%.txt", Uri: ahphost.PathToFileURI(path), ContentType: &mime, DisplayKind: &documentKind, Range: rng, Selection: selection, Nonce: &nonce, Meta: map[string]json.RawMessage{"completion": json.RawMessage(`{"id":"preserve-me"}`)}}}
	send := func(turn string, msg ahptypes.Message) {
		t.Helper()
		if _, err := a.Dispatch(ctxT(), chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{Type: ahptypes.ActionTypeChatTurnStarted, TurnId: turn, StartedAt: "2026-01-01T00:00:00Z", Message: msg}}); err != nil {
			t.Fatal(err)
		}
		end := waitAction(t, bsub, func(envelope ahptypes.ActionEnvelope) bool {
			if envelope.RejectionReason != nil {
				t.Fatalf("attachment rejected: %s", *envelope.RejectionReason)
			}
			return turnEnded(envelope)
		}, mirror)
		if !isType[*ahptypes.ChatTurnCompleteAction](end) {
			t.Fatal("fixture model turn failed")
		}
	}
	send("upload-photo-doc", ahptypes.Message{Text: "Photo and document", Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}, Attachments: []ahptypes.MessageAttachment{photo, doc}})
	if len(mirror.Turns) != 1 || len(mirror.Turns[0].Message.Attachments) != 2 {
		t.Fatal("client B lost structured attachments")
	}
	first := mirror.Turns[0].Message
	reference := first.Attachments[1].Value.(*ahptypes.MessageResourceAttachment)
	if !ahphost.IsMessageResource(reference.Uri) || strings.Contains(reference.Uri, path) || reference.Label != "notes #%.txt" || canonical(t, reference.Selection) != canonical(t, selection) || canonical(t, reference.Range) != canonical(t, rng) || reference.Nonce == nil || *reference.Nonce != nonce {
		t.Fatal("resource display/selection metadata lost")
	}
	if canonical(t, first.Attachments[0]) != canonical(t, photo) {
		t.Fatal("embedded metadata changed")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	attachmentRead(t, b, reference.Uri, document, mime)
	stranger := e.connect("attachment-no-access", true)
	if _, err := stranger.ResourceRead(ctxT(), ahptypes.ResourceReadParams{Uri: reference.Uri}); err == nil {
		t.Fatal("resource readable without owning subscription")
	}
	fresh := e.connect("attachment-fresh", true)
	freshSnap, _, err := fresh.Subscribe(ctxT(), chat)
	if err != nil {
		t.Fatal(err)
	}
	retained := freshSnap.Snapshot.State.Chat
	seen := freshSnap.Snapshot.FromSeq
	if canonical(t, retained.Turns[0].Message) != canonical(t, first) {
		t.Fatal("fresh client did not obtain same attachments")
	}
	attachmentRead(t, fresh, reference.Uri, document, mime)
	fresh.Shutdown(context.Background())
	// Exercise truly empty prompt text with only an image, then only a document.
	send("image-only", ahptypes.Message{Text: "", Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}, Attachments: []ahptypes.MessageAttachment{photo}})
	pdf := ahptypes.MessageAttachment{Value: &ahptypes.MessageEmbeddedResourceAttachment{Type: ahptypes.MessageAttachmentKindEmbeddedResource, Label: "attachment-only.pdf", ContentType: "application/pdf", Data: base64.StdEncoding.EncodeToString([]byte("%PDF-1.7\x00DOCUMENT-INLINE-SECRET")), DisplayKind: &documentKind}}
	send("document-only", ahptypes.Message{Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}, Attachments: []ahptypes.MessageAttachment{pdf}})
	if len(mirror.Turns) != 3 || mirror.Turns[1].Message.Text != "" || mirror.Turns[2].Message.Text != "" {
		t.Fatal("attachment-only messages lost or changed")
	}
	reconnect := e.connect("attachment-fresh", false)
	result, err := reconnect.Reconnect(ctxT(), "attachment-fresh", seen, []string{chat})
	if err != nil {
		t.Fatal(err)
	}
	switch r := result.Value.(type) {
	case *ahptypes.ReconnectReplayResult:
		for _, envelope := range r.Actions {
			if envelope.Channel == chat && envelope.RejectionReason == nil {
				ahp.ApplyActionToChat(retained, envelope.Action)
			}
		}
	case *ahptypes.ReconnectSnapshotResult:
		for _, ss := range r.Snapshots {
			if ss.Resource == chat {
				retained = ss.State.Chat
			}
		}
	default:
		t.Fatalf("reconnect %T", r)
	}
	if len(retained.Turns) != 3 || canonical(t, retained.Turns[0].Message) != canonical(t, first) || canonical(t, retained.Turns[2].Message.Attachments[0]) != canonical(t, pdf) {
		t.Fatal("reconnect lost attachment content or duplicated turns")
	}
	e.bridge.Shutdown()
	e2, commands2 := attachmentEnv(t, dir, work, submitLog, logs)
	if n, err := e2.bridge.RestoreSessions(); err != nil || n != 1 {
		t.Fatalf("restart restore %d %v", n, err)
	}
	attachment(t, commands2)
	after := e2.connect("attachment-after-restart", true)
	ss, _, err := after.Subscribe(ctxT(), sess)
	if err != nil || ss.Snapshot.State.Session.Lifecycle != ahptypes.SessionLifecycleReady {
		t.Fatal("restored session not ready")
	}
	recovered, _, err := after.Subscribe(ctxT(), chat)
	if err != nil {
		t.Fatal(err)
	}
	state := recovered.Snapshot.State.Chat
	if state.ActiveTurn != nil || len(state.Turns) != 3 {
		t.Fatal("history reconstruction started or duplicated turns")
	}
	for i, turn := range state.Turns {
		if turn.Id != mirror.Turns[i].Id || canonical(t, turn.Message) != canonical(t, mirror.Turns[i].Message) {
			t.Fatalf("restart message %d lost structured content", i)
		}
	}
	attachmentRead(t, after, reference.Uri, document, mime)
	submitted, err := os.ReadFile(submitLog)
	if err != nil || len(strings.Fields(string(submitted))) != 6 {
		t.Fatalf("unexpected model admissions after recovery: %q %v", submitted, err)
	}
	for _, secret := range []string{png, "DOCUMENT-PAYLOAD-SECRET", "DOCUMENT-INLINE-SECRET", "CREDENTIAL-SENTINEL"} {
		if strings.Contains(logs.text(), secret) {
			t.Fatal("attachment content/credential appeared in logs")
		}
	}
}
