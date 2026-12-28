package service

import (
	"context"
	"encoding/base64"
	"strings"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// AttachmentContent accepts only a turn and attachment index. Resource URIs
// come from authorized authoritative chat state, never from browser input.
func (s *Service) AttachmentContent(ctx context.Context, host, session, chat, turnID string, index int) (model.ToolContent, error) {
	if index < 0 || index >= 256 {
		return model.ToolContent{}, model.Err("invalid_request", "Invalid attachment index")
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	projection, err := s.Chat(ctx, host, session, chat)
	if err != nil {
		return model.ToolContent{}, err
	}
	if projection.Stale {
		return model.ToolContent{}, model.Err("host_unavailable", "Chat state is stale")
	}
	var message *ahptypes.Message
	if projection.ActiveTurn != nil && projection.ActiveTurn.Id == turnID {
		message = &projection.ActiveTurn.Message
	} else {
		for i := range projection.Turns {
			if projection.Turns[i].Id == turnID {
				message = &projection.Turns[i].Message
				break
			}
		}
	}
	if message == nil || index >= len(message.Attachments) {
		return model.ToolContent{}, model.Err("not_found", "Attachment not found")
	}
	s.mu.Lock()
	h, err := s.availableLocked(host)
	if err != nil {
		s.unlockAndEmit()
		return model.ToolContent{}, err
	}
	generation, epoch := h.host.Generation, h.epoch
	s.unlockAndEmit()
	var value model.ToolContent
	switch attachment := message.Attachments[index].Value.(type) {
	case *ahptypes.MessageEmbeddedResourceAttachment:
		if len(attachment.Data) > base64.StdEncoding.EncodedLen(maxToolContentBytes) || strings.ContainsAny(attachment.Data, "\r\n") {
			return value, model.Err("limit_exceeded", "Attachment exceeds preview limit")
		}
		data, err := base64.StdEncoding.Strict().DecodeString(attachment.Data)
		if err != nil || len(data) > maxToolContentBytes {
			return value, model.Err("upstream_error", "Invalid attachment data")
		}
		value = model.ToolContent{Type: "embeddedResource", ContentType: attachment.ContentType, Data: base64.StdEncoding.EncodeToString(data), Label: attachment.Label}
	case *ahptypes.MessageResourceAttachment:
		if attachment.Uri == "" {
			return value, model.Err("not_found", "Attachment resource is unavailable")
		}
		value, err = s.readReferencedContent(ctx, host, h, generation, epoch, attachment.Uri, attachment.ContentType, attachment.SizeHint)
		value.Label = attachment.Label
		if err != nil {
			return model.ToolContent{}, err
		}
	default:
		return value, model.Err("unsupported", "Attachment has no retrievable file content")
	}
	return value, nil
}
