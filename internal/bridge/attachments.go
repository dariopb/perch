package bridge

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"mime"
	"strings"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const maxAttachmentBytes = 1 << 20

var errAttachment = errors.New("Attachment could not be captured; use base64 embedded content or a readable host resource")

// Normalize resource references into captured, immutable attachment URIs before
// reducing/broadcasting an accepted message. Keep the attachment's display and
// selection fields; never keep a client-local or temporary source URI.
func (b *Bridge) captureAttachmentsLocked(msg ahptypes.Message) (ahptypes.Message, map[string]zotrpc.MessageResource, error) {
	raw, err := json.Marshal(msg)
	if err != nil || len(raw) > 2<<20 {
		return msg, nil, errAttachment
	}
	var normalized ahptypes.Message
	if json.Unmarshal(raw, &normalized) != nil || len(msg.Attachments) > 16 {
		return msg, nil, errAttachment
	}
	total := 0
	resources := map[string]zotrpc.MessageResource{}
	for _, attachment := range normalized.Attachments {
		switch a := attachment.Value.(type) {
		case *ahptypes.MessageEmbeddedResourceAttachment:
			if _, _, err := mime.ParseMediaType(a.ContentType); err != nil {
				return msg, nil, errAttachment
			}
			data, err := base64.StdEncoding.DecodeString(a.Data)
			if err != nil {
				return msg, nil, errAttachment
			}
			total += len(data)
		case *ahptypes.MessageResourceAttachment:
			length := int64(maxAttachmentBytes + 1)
			read, err := b.host.ReadResourceLocked(ahptypes.ResourceReadParams{Uri: a.Uri, Length: &length, Encoding: linkEncoding(ahptypes.ContentEncodingBase64)})
			if err != nil {
				return msg, nil, errAttachment
			}
			var data []byte
			if read.Encoding == ahptypes.ContentEncodingBase64 {
				data, err = base64.StdEncoding.DecodeString(read.Data)
			} else if read.Encoding == ahptypes.ContentEncodingUtf8 {
				data = []byte(read.Data)
			} else {
				return msg, nil, errAttachment
			}
			if err != nil || read.Size != nil && *read.Size > maxAttachmentBytes {
				return msg, nil, errAttachment
			}
			total += len(data)
			ct := "application/octet-stream"
			if read.ContentType != nil {
				ct = *read.ContentType
			}
			if a.ContentType != nil {
				ct = *a.ContentType
			}
			if _, _, err := mime.ParseMediaType(ct); err != nil {
				return msg, nil, errAttachment
			}
			if !ahphost.IsMessageResource(a.Uri) {
				var nonce [16]byte
				if _, err := rand.Read(nonce[:]); err != nil {
					return msg, nil, errAttachment
				}
				a.Uri = "zot-attachment:/" + hex.EncodeToString(nonce[:])
			}
			a.ContentType = &ct
			resources[a.Uri] = zotrpc.MessageResource{Data: data, ContentType: ct}
		default:
			return msg, nil, errAttachment
		}
		if total > maxAttachmentBytes {
			return msg, nil, errAttachment
		}
	}
	return normalized, resources, nil
}
func linkEncoding(e ahptypes.ContentEncoding) *ahptypes.ContentEncoding { return &e }
func (b *Bridge) prepareAttachmentMessageLocked(s *session, turn string, msg *ahptypes.Message) string {
	if len(msg.Attachments) == 0 {
		return ""
	}
	c, ok := s.zot.(*zotcontinuous.Client)
	if !ok {
		return "Attachments require a ready continuous host"
	}
	normalized, resources, err := b.captureAttachmentsLocked(*msg)
	if err != nil {
		return errAttachment.Error()
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		return errAttachment.Error()
	}
	request, err := c.PrepareUserMessage(turn, raw, resources)
	if err != nil {
		return "Could not durably preserve attachment metadata; message was not admitted"
	}
	for uri, resource := range resources {
		if err := b.host.RegisterMessageResourceLocked(uri, resource.Data, resource.ContentType); err != nil {
			return errAttachment.Error()
		}
	}
	if s.attachmentRequests == nil {
		s.attachmentRequests = map[string]string{}
	}
	s.attachmentRequests[turn] = request
	*msg = normalized
	return ""
}
func (b *Bridge) registerMessageResourcesLocked(ev zotrpc.Event) error {
	for uri, r := range ev.MessageResources {
		if err := b.host.RegisterMessageResourceLocked(uri, r.Data, r.ContentType); err != nil {
			return err
		}
	}
	return nil
}
func messageFromEvent(ev zotrpc.Event) (ahptypes.Message, error) {
	if len(ev.UserMessage) == 0 {
		return ahptypes.Message{Text: ev.Message, Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}}, nil
	}
	var msg ahptypes.Message
	if json.Unmarshal(ev.UserMessage, &msg) != nil {
		return msg, errAttachment
	}
	return msg, nil
}

// The model receives captured resource bytes, not the attachment URI. The
// authoritative AHP message continues to expose its durable resource reference.
func (b *Bridge) modelMessageLocked(msg ahptypes.Message) (ahptypes.Message, error) {
	raw, err := json.Marshal(msg)
	if err != nil {
		return msg, err
	}
	var result ahptypes.Message
	if json.Unmarshal(raw, &result) != nil {
		return msg, errAttachment
	}
	for i, attachment := range result.Attachments {
		if a, ok := attachment.Value.(*ahptypes.MessageResourceAttachment); ok && strings.HasPrefix(a.Uri, "zot-attachment:") {
			r, err := b.host.ReadResourceLocked(ahptypes.ResourceReadParams{Uri: a.Uri, Encoding: linkEncoding(ahptypes.ContentEncodingBase64)})
			if err != nil {
				return msg, errAttachment
			}
			ct := "application/octet-stream"
			if r.ContentType != nil {
				ct = *r.ContentType
			}
			result.Attachments[i] = ahptypes.MessageAttachment{Value: &ahptypes.MessageEmbeddedResourceAttachment{Type: ahptypes.MessageAttachmentKindEmbeddedResource, Label: a.Label, Range: a.Range, DisplayKind: a.DisplayKind, Meta: a.Meta, Selection: a.Selection, ContentType: ct, Data: r.Data}}
		}
	}
	return result, nil
}
