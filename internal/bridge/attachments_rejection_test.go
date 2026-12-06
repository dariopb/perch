package bridge_test

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestAttachmentValidationAndPersistenceFailureDoNotAdmitModelRequests(t *testing.T) {
	dir, work := restartSessionsDir(t), t.TempDir()
	calls := filepath.Join(t.TempDir(), "calls")
	logs := &attachmentLogs{}
	e, commands := attachmentEnv(t, dir, work, calls, logs)
	a := e.connect("rejected-attachments", true)
	_, chat, sub, state := a.newSession("reject", work)
	attachment(t, commands)
	for i, attachment := range []*ahptypes.MessageEmbeddedResourceAttachment{
		{Type: ahptypes.MessageAttachmentKindEmbeddedResource, Label: "invalid", ContentType: "image/png", Data: "invalid base64"},
		{Type: ahptypes.MessageAttachmentKindEmbeddedResource, Label: "large", ContentType: "image/png", Data: base64.StdEncoding.EncodeToString(make([]byte, (1<<20)+1))},
	} {
		action := &ahptypes.ChatTurnStartedAction{Type: ahptypes.ActionTypeChatTurnStarted, TurnId: []string{"invalid", "oversized"}[i], StartedAt: "2026-01-01T00:00:00Z", Message: ahptypes.Message{Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}, Attachments: []ahptypes.MessageAttachment{{Value: attachment}}}}
		if _, err := a.Dispatch(ctxT(), chat, ahptypes.StateAction{Value: action}); err != nil {
			t.Fatal(err)
		}
		waitAction(t, sub, func(e ahptypes.ActionEnvelope) bool { return e.RejectionReason != nil }, state)
	}
	records := restartRecords(t, dir)
	path := filepath.Join(dir, "stores", records[0].StorageID, "ahp-messages")
	if err := os.WriteFile(path, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	photo := &ahptypes.MessageEmbeddedResourceAttachment{Type: ahptypes.MessageAttachmentKindEmbeddedResource, Label: "must-not-admit", ContentType: "image/png", Data: "AQID"}
	if _, err := a.Dispatch(ctxT(), chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{Type: ahptypes.ActionTypeChatTurnStarted, TurnId: "storage-failure", StartedAt: "2026-01-01T00:00:00Z", Message: ahptypes.Message{Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}, Attachments: []ahptypes.MessageAttachment{{Value: photo}}}}}); err != nil {
		t.Fatal(err)
	}
	rejected := waitAction(t, sub, func(e ahptypes.ActionEnvelope) bool { return e.RejectionReason != nil }, state)
	if !strings.Contains(*rejected.RejectionReason, "durably") {
		t.Fatal("metadata persistence failure was not explicit")
	}
	snap, _, err := a.Subscribe(ctxT(), chat)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Snapshot.State.Chat.ActiveTurn != nil || len(snap.Snapshot.State.Chat.Turns) != 0 {
		t.Fatal("rejected attachment created an authoritative turn")
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatal("rejected attachment triggered a model request")
	}
	if strings.Contains(logs.text(), "invalid base64") {
		t.Fatal("invalid attachment data was logged")
	}
}
