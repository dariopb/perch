package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"strings"
	"testing"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func attachmentPNG(t *testing.T, width int) string {
	t.Helper()
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, width, 1))); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(data.Bytes())
}
func TestAttachmentsReachTypedAHPMessageModes(t *testing.T) {
	photo := model.Attachment{Label: "photo.png", ContentType: "image/png", Data: attachmentPNG(t, 2)}
	document := model.Attachment{Label: "private-file-SENTINEL.txt", ContentType: "text/plain", Data: base64.StdEncoding.EncodeToString([]byte("private-content-SENTINEL"))}
	for _, mode := range []string{"send", "queue", "steer"} {
		t.Run(mode, func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			if mode == "steer" {
				b.mu.Lock()
				b.chats["one"][testChatURI].ActiveTurn = &ahptypes.ActiveTurn{Id: "active"}
				b.chats["one"][testChatURI].Status = ahptypes.SessionStatusInProgress
				b.mu.Unlock()
			}
			raw, _ := json.Marshal(model.Message{Mode: mode, Attachments: []model.Attachment{photo, document}})
			p, err := s.prepare(context.Background(), testCommand("chat.message", string(raw)))
			if err != nil {
				t.Fatal(err)
			}
			var message ahptypes.Message
			switch action := p.actions[0].Value.(type) {
			case *ahptypes.ChatTurnStartedAction:
				message = action.Message
			case *ahptypes.ChatPendingMessageSetAction:
				message = action.Message
			default:
				t.Fatal("wrong AHP action")
			}
			if message.Text != "" || len(message.Attachments) != 2 {
				t.Fatal("attachment-only message was lost or synthesized")
			}
			imageAttachment, ok := message.Attachments[0].Value.(*ahptypes.MessageEmbeddedResourceAttachment)
			if !ok || imageAttachment.Data != photo.Data || imageAttachment.ContentType != "image/png" || *imageAttachment.DisplayKind != "image" {
				t.Fatal("image did not use canonical embeddedResource attachment")
			}
			text, ok := message.Attachments[1].Value.(*ahptypes.MessageEmbeddedResourceAttachment)
			if !ok || text.Data != document.Data || *text.DisplayKind != "document" {
				t.Fatal("document content was lost")
			}
			if len(b.matching("Dispatch")) != 0 {
				t.Fatal("preparation sent attachments before explicit execution")
			}
		})
	}
}

func TestUnsafeAttachmentsRejectedBeforeUpstreamReads(t *testing.T) {
	good := model.Attachment{Label: "file.txt", ContentType: "text/plain", Data: "YWJj"}
	for _, bad := range []model.Attachment{
		{Label: "../private.txt", ContentType: "text/plain", Data: "YWJj"},
		{Label: "bad.txt", ContentType: "text/plain", Data: "data:text/plain;base64,YWJj"},
		{Label: "bad.txt", ContentType: "text/plain", Data: "%%%%"},
		{Label: "bad.txt", ContentType: "text/plain", Data: "AA=="},
		{Label: "bad.png", ContentType: "image/png", Data: "YWJj"},
		{Label: "huge.png", ContentType: "image/png", Data: attachmentPNG(t, 1281)},
		{Label: "bad.svg", ContentType: "image/svg+xml", Data: "YWJj"},
		{Label: "bad.exe", ContentType: "application/x-executable", Data: "YWJj"},
		{Label: "bad.pdf", ContentType: "application/pdf", Data: "YWJj"},
	} {
		t.Run(bad.Label+bad.ContentType, func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			before := len(b.calls)
			raw, _ := json.Marshal(model.Message{Mode: "send", Attachments: []model.Attachment{bad}})
			_, err := s.prepare(context.Background(), testCommand("chat.message", string(raw)))
			if model.ErrorCode(err) != "invalid_request" || len(b.calls) != before {
				t.Fatal("invalid attachment accepted or caused upstream reads")
			}
		})
	}
	if _, err := messageAttachments([]model.Attachment{good, good, good, good, good}); err == nil {
		t.Fatal("attachment count limit missing")
	}
	large := good
	large.Data = base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", model.MaxAttachmentBytes+1)))
	if _, err := messageAttachments([]model.Attachment{large}); err == nil {
		t.Fatal("size limit missing")
	}
	b := newFakeBackend()
	s := testService(t, b, "one")
	_, err := s.prepare(context.Background(), testCommand("chat.message", `{"mode":"send","attachments":[{"Label":"name","contentType":"text/plain","data":"YWJj"}]}`))
	if model.ErrorCode(err) != "invalid_request" {
		t.Fatal("attachment fields must match exact schema")
	}
}
