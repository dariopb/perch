package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const maxToolContentBytes = 4 << 20

// ToolContent loads only a resource referenced by this exact tool/turn/chat.
// This is not a generic URL or file proxy; the browser supplies no resource URI.
func (s *Service) ToolContent(ctx context.Context, host, session, chat, turnID, toolID string, index int) (model.ToolContent, error) {
	if index < 0 || index >= 256 {
		return model.ToolContent{}, model.Err("invalid_request", "Invalid result index")
	}
	// Keep endpoint/credential replacement serialized with this read so an old
	// result URI cannot accidentally be sent to a different configured host.
	s.configMu.Lock()
	defer s.configMu.Unlock()
	projection, err := s.Chat(ctx, host, session, chat)
	if err != nil {
		return model.ToolContent{}, err
	}
	if projection.Stale {
		return model.ToolContent{}, model.Err("host_unavailable", "Host state is stale")
	}
	var parts []ahptypes.ResponsePart
	if projection.ActiveTurn != nil && projection.ActiveTurn.Id == turnID {
		parts = projection.ActiveTurn.ResponseParts
	} else {
		for _, turn := range projection.Turns {
			if turn.Id == turnID {
				parts = turn.ResponseParts
				break
			}
		}
	}
	s.mu.Lock()
	h, err := s.availableLocked(host)
	if err != nil {
		s.unlockAndEmit()
		return model.ToolContent{}, err
	}
	generation, epoch := h.host.Generation, h.epoch
	s.unlockAndEmit()
	var reference *ahptypes.ToolResultResourceContent
	for _, part := range parts {
		tool, ok := part.Value.(*ahptypes.ToolCallResponsePart)
		if !ok || tool == nil {
			continue
		}
		// SDK variants share these public wire fields. Decode the already
		// sanitized projection, not opaque provider metadata or caller JSON.
		data, _ := json.Marshal(tool.ToolCall)
		var state struct {
			ID      string                       `json:"toolCallId"`
			Content []ahptypes.ToolResultContent `json:"content"`
		}
		if json.Unmarshal(data, &state) == nil && state.ID == toolID && index < len(state.Content) {
			reference, _ = state.Content[index].Value.(*ahptypes.ToolResultResourceContent)
			break
		}
	}
	if reference == nil || reference.Uri == "" {
		return model.ToolContent{}, model.Err("not_found", "Referenced result not found")
	}
	return s.readReferencedContent(ctx, host, h, generation, epoch, reference.Uri, reference.ContentType, reference.SizeHint)
}

func (s *Service) readReferencedContent(ctx context.Context, host string, h *hostState, generation, epoch uint64, uri string, mimeType *string, sizeHint *int64) (model.ToolContent, error) {
	if sizeHint != nil && *sizeHint > maxToolContentBytes {
		return model.ToolContent{}, model.Err("limit_exceeded", "Referenced result exceeds preview limit")
	}
	// Read at most limit+1 bytes, detecting rather than silently truncating large
	// results. Unsupported hosts fail visibly. Never fetch the URI via HTTP.
	encoding := ahptypes.ContentEncodingBase64
	length := int64(maxToolContentBytes + 1)
	request, cancel := s.requestContext(ctx)
	defer cancel()
	var result ahptypes.ResourceReadResult
	if err := s.opts.Backend.Request(request, host, "resourceRead", ahptypes.ResourceReadParams{Channel: ahptypes.RootResourceURI, Uri: uri, Encoding: &encoding, Length: &length}, &result); err != nil {
		return model.ToolContent{}, safe(err)
	}
	s.mu.Lock()
	current := s.hosts[host]
	valid := current == h && h.host.Generation == generation && h.epoch == epoch && h.host.Status == "connected"
	s.unlockAndEmit()
	if !valid {
		return model.ToolContent{}, model.Err("host_unavailable", "Host changed during result loading")
	}
	if result.Size != nil && *result.Size > maxToolContentBytes || len(result.Data) > base64.StdEncoding.EncodedLen(maxToolContentBytes) {
		return model.ToolContent{}, model.Err("limit_exceeded", "Referenced result exceeds preview limit")
	}
	var bytes []byte
	var err error
	switch result.Encoding {
	case ahptypes.ContentEncodingBase64:
		bytes, err = base64.StdEncoding.DecodeString(result.Data)
	case ahptypes.ContentEncodingUtf8:
		if !utf8.ValidString(result.Data) {
			err = model.Err("upstream_error", "Invalid UTF-8 result")
		}
		bytes = []byte(result.Data)
	default:
		err = model.Err("upstream_error", "Unsupported result encoding")
	}
	if err != nil || len(bytes) > maxToolContentBytes {
		return model.ToolContent{}, model.Err("upstream_error", "Invalid or oversized result")
	}
	contentType := "application/octet-stream"
	if mimeType != nil {
		contentType = *mimeType
	}
	if result.ContentType != nil {
		contentType = *result.ContentType
	}
	if len(contentType) > 256 || strings.ContainsAny(contentType, "\r\n\x00") {
		contentType = "application/octet-stream"
	}
	return model.ToolContent{Type: "embeddedResource", ContentType: contentType, Data: base64.StdEncoding.EncodeToString(bytes)}, nil
}
