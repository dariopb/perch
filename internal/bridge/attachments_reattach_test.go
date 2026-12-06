package bridge_test

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestAttachmentsSurviveExternalReattachmentWithoutResubmission(t *testing.T) {
	work, metadata := t.TempDir(), t.TempDir()
	calls := filepath.Join(t.TempDir(), "calls")
	hostOptions := zotcontinuous.Options{Store: t.TempDir(), Zot: zotrpc.Options{Binary: fakeZot, CWD: work, Env: []string{"FAKECONT_SUBMIT_LOG=" + calls}}}
	owner, err := zotcontinuous.Open(ctxT(), hostOptions)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.Close)
	opts := bridge.Options{Endpoint: owner.Endpoint(), Conversation: owner.ConversationID(), DefaultCWD: work, AttachmentDir: metadata}
	e, commands := continuousEnv(t, opts)
	a := e.connect("external-upload", true)
	_, chat, sub, state := a.newSession("external-attachment", work)
	attachment(t, commands)
	document := []byte("external resource original")
	path := filepath.Join(work, "external.txt")
	if err := os.WriteFile(path, document, 0600); err != nil {
		t.Fatal(err)
	}
	photo := &ahptypes.MessageEmbeddedResourceAttachment{Type: ahptypes.MessageAttachmentKindEmbeddedResource, Label: "original-photo", ContentType: "image/png", Data: base64.StdEncoding.EncodeToString([]byte{1, 2, 3})}
	mime := "text/plain"
	message := ahptypes.Message{Text: "attachments", Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}, Attachments: []ahptypes.MessageAttachment{{Value: photo}, {Value: &ahptypes.MessageResourceAttachment{Type: ahptypes.MessageAttachmentKindResource, Label: "external-document", Uri: ahphost.PathToFileURI(path), ContentType: &mime}}}}
	if _, err := a.Dispatch(ctxT(), chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{Type: ahptypes.ActionTypeChatTurnStarted, TurnId: "external-original", StartedAt: "2026-01-01T00:00:00Z", Message: message}}); err != nil {
		t.Fatal(err)
	}
	end := waitAction(t, sub, turnEnded, state)
	if !isType[*ahptypes.ChatTurnCompleteAction](end) {
		t.Fatal("external fixture message failed")
	}
	original := state.Turns[0].Message
	uri := original.Attachments[1].Value.(*ahptypes.MessageResourceAttachment).Uri
	e.bridge.Shutdown()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// Rotate even the external host's socket, while retaining its actual store.
	oldEndpoint := owner.Endpoint()
	hostOptions.Conversation = owner.ConversationID()
	owner.Close()
	owner2, err := zotcontinuous.Open(ctxT(), hostOptions)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner2.Close)
	if owner2.Endpoint() == oldEndpoint {
		t.Fatal("fixture did not rotate external socket")
	}
	opts.Endpoint = owner2.Endpoint()
	// New AHP session and client, same actual zot conversation and stable metadata.
	e2, commands2 := continuousEnv(t, opts)
	b := e2.connect("reattached-upload", true)
	_, chat2, _, restored := b.newSession("reattached-attachment", work)
	attachment(t, commands2)
	snap, _, err := b.Subscribe(ctxT(), chat2)
	if err != nil {
		t.Fatal(err)
	}
	restored = snap.Snapshot.State.Chat
	if len(restored.Turns) != 1 || restored.ActiveTurn != nil || canonical(t, restored.Turns[0].Message) != canonical(t, original) || restored.Turns[0].Id != "external-original" {
		t.Fatal("reattachment lost attachments or created new turns")
	}
	attachmentRead(t, b, uri, document, mime)
	data, err := os.ReadFile(calls)
	if err != nil || len(strings.Fields(string(data))) != 2 {
		t.Fatal("reattachment submitted another model request")
	}
}
