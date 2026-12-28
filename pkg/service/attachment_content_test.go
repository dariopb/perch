package service

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestAttachmentContentIsRecoveredFromScopedMessageState(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one", "two")
	mime := "text/plain"
	b.mu.Lock()
	b.chats["one"][testChatURI].Turns = []ahptypes.Turn{{Id: "turn", State: ahptypes.TurnStateComplete, Message: ahptypes.Message{Attachments: []ahptypes.MessageAttachment{
		{Value: &ahptypes.MessageEmbeddedResourceAttachment{Type: ahptypes.MessageAttachmentKindEmbeddedResource, Label: "photo.png", ContentType: "image/png", Data: attachmentPNG(t, 2)}},
		{Value: &ahptypes.MessageResourceAttachment{Type: ahptypes.MessageAttachmentKindResource, Label: "notes #%.txt", Uri: "zot-attachment:/captured", ContentType: &mime}},
	}}}}
	b.mu.Unlock()
	reads := 0
	b.requestHook = func(_ context.Context, host, method string, params, out any) error {
		p, ok := params.(ahptypes.ResourceReadParams)
		if !ok || host != "one" || method != "resourceRead" || p.Uri != "zot-attachment:/captured" || p.Length == nil || *p.Length != maxToolContentBytes+1 {
			t.Fatal("unscoped resource read")
		}
		reads++
		*out.(*ahptypes.ResourceReadResult) = ahptypes.ResourceReadResult{Data: "héllo", Encoding: ahptypes.ContentEncodingUtf8, ContentType: &mime}
		return nil
	}
	ctx := context.Background()
	session, chat := model.Handle(testSessionURI), model.Handle(testChatURI)
	image, err := s.AttachmentContent(ctx, "one", session, chat, "turn", 0)
	if err != nil || image.Label != "photo.png" || image.ContentType != "image/png" || reads != 0 {
		t.Fatal("embedded attachment not recovered without RPC")
	}
	document, err := s.AttachmentContent(ctx, "one", session, chat, "turn", 1)
	data, _ := base64.StdEncoding.DecodeString(document.Data)
	if err != nil || string(data) != "héllo" || document.Label != "notes #%.txt" || reads != 1 {
		t.Fatal("resource attachment not recovered")
	}
	for _, tc := range []struct {
		host, turn string
		index      int
	}{{"two", "turn", 1}, {"one", "other-turn", 1}, {"one", "turn", 2}, {"one", "turn", -1}} {
		if _, err := s.AttachmentContent(ctx, tc.host, session, chat, tc.turn, tc.index); err == nil {
			t.Fatal("invalid attachment scope accepted")
		}
	}
	if reads != 1 {
		t.Fatal("invalid scope caused resource read")
	}
	b.mu.Lock()
	b.chats["one"][testChatURI].ActiveTurn = &ahptypes.ActiveTurn{Id: "active", Message: ahptypes.Message{Attachments: []ahptypes.MessageAttachment{{Value: &ahptypes.MessageEmbeddedResourceAttachment{Type: ahptypes.MessageAttachmentKindEmbeddedResource, Label: "active.txt", Data: "YWN0aXZl", ContentType: mime}}}}}
	b.mu.Unlock()
	active, err := s.AttachmentContent(ctx, "one", session, chat, "active", 0)
	if err != nil || active.Label != "active.txt" {
		t.Fatal("active-turn attachment not recovered")
	}
	if err := s.Disconnect(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AttachmentContent(ctx, "one", session, chat, "turn", 1); err == nil {
		t.Fatal("stale attachment fetched")
	}
}
