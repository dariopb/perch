package bridge

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestChildSnapshotsPreserveStructuredUserAttachments(t *testing.T) {
	b, s := childFixture(t)
	uri := "zot-attachment:/00112233445566778899aabbccddeeff"
	document := []byte("child document bytes")
	ct := "text/plain"
	original := ahptypes.Message{Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}, Attachments: []ahptypes.MessageAttachment{
		{Value: &ahptypes.MessageEmbeddedResourceAttachment{Type: ahptypes.MessageAttachmentKindEmbeddedResource, Label: "child photo.png", ContentType: "image/png", Data: base64.StdEncoding.EncodeToString([]byte{1, 2, 3}), Meta: map[string]json.RawMessage{"display": json.RawMessage(`{"zoom":2}`)}}},
		{Value: &ahptypes.MessageResourceAttachment{Type: ahptypes.MessageAttachmentKindResource, Label: "child doc.txt", Uri: uri, ContentType: &ct}},
	}}
	raw, _ := json.Marshal(original)
	info := childInfo()
	info.Events = []zotrpc.Event{{Type: "user_message", ID: "native-child-entry", Message: "transformed model input", UserMessage: raw, MessageTurnID: "child-original-turn", MessageResources: map[string]zotrpc.MessageResource{uri: {Data: document, ContentType: ct}}}, {Type: "done"}}
	b.host.Do(func() {
		b.onEventLocked(s, zotrpc.Event{Type: "child_chat", Child: info})
		childURI := s.children["child"].uri
		child := b.host.ChatLocked(childURI)
		if len(child.Turns) != 1 || child.Turns[0].Id != "child-original-turn" || !reflect.DeepEqual(child.Turns[0].Message, original) {
			t.Fatal("child recovery reduced user message to model text")
		}
		// A snapshot replacement must neither duplicate the turn nor lose bytes.
		b.onEventLocked(s, zotrpc.Event{Type: "child_chat", Child: info})
		if len(b.host.ChatLocked(childURI).Turns) != 1 {
			t.Fatal("child snapshot duplicated user message")
		}
		result, err := b.host.ReadResourceLocked(ahptypes.ResourceReadParams{Uri: uri})
		decoded, _ := base64.StdEncoding.DecodeString(result.Data)
		if err != nil || !bytes.Equal(decoded, document) || result.ContentType == nil || *result.ContentType != ct {
			t.Fatal("child attachment bytes/MIME lost")
		}
	})
}
