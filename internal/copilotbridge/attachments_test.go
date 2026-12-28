package copilotbridge

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestHistoryAttachmentChunksPreserveTextAndDoNotCreateExtraTurns(t *testing.T) {
	h := ahphost.New(ahphost.Options{}, nil)
	b := New(h, Options{})
	t.Cleanup(b.Shutdown)
	s := &session{loading: true, history: newChat("ahp-chat:/history", "History", now()), tools: map[string]*tool{}}
	for _, block := range []string{
		`{"type":"image","data":"aW1hZ2U=","mimeType":"image/png"}`,
		`{"type":"text","text":"photo "}`,
		`{"type":"resource","resource":{"uri":"file:///note","mimeType":"text/plain","text":"note"}}`,
		`{"type":"text","text":"caption"}`,
		`{"type":"image","data":"invalid base64","mimeType":"image/png"}`,
		`{"type":"resource_link","name":"Remote","uri":"https://example.invalid/photo"}`,
	} {
		raw := json.RawMessage(`{"sessionId":"test","update":{"sessionUpdate":"user_message_chunk","content":` + block + `}}`)
		if _, err := b.handle(s, context.Background(), "session/update", raw); err != nil {
			t.Fatal(err)
		}
	}
	h.Do(func() {
		chat := s.history
		if len(chat.Turns) != 0 || chat.ActiveTurn == nil || chat.ActiveTurn.Message.Text != "photo caption" {
			t.Fatalf("attachment chunks split or damaged the message: %+v", chat)
		}
		attachments := chat.ActiveTurn.Message.Attachments
		if len(attachments) != 4 {
			t.Fatalf("attachments lost: %+v", attachments)
		}
		image := attachments[0].Value.(*ahptypes.MessageEmbeddedResourceAttachment)
		if image.Data != "aW1hZ2U=" || image.ContentType != "image/png" || *image.DisplayKind != "image" {
			t.Fatal("image fields lost")
		}
		document := attachments[1].Value.(*ahptypes.MessageEmbeddedResourceAttachment)
		if document.Data != "bm90ZQ==" || document.ContentType != "text/plain" {
			t.Fatal("embedded document fields lost")
		}
		for _, attachment := range attachments[2:] {
			if unavailable, ok := attachment.Value.(*ahptypes.SimpleMessageAttachment); !ok || !strings.Contains(unavailable.Label, "unavailable") {
				t.Fatal("unsupported attachment silently dropped or remotely fetched")
			}
		}
	})
}
