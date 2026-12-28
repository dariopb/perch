package service

import (
	"bytes"
	"encoding/base64"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// Validate inline data, never local paths or resource/URL fetches. Total binary
// payload stays below the existing 1 MiB JSON command/body limit after base64.
func messageAttachments(input []model.Attachment) ([]ahptypes.MessageAttachment, error) {
	if len(input) > model.MaxAttachments {
		return nil, commandInvalid("At most four attachments are allowed")
	}
	out := make([]ahptypes.MessageAttachment, 0, len(input))
	total := 0
	for _, file := range input {
		if file.Label == "" || len(file.Label) > 256 || !utf8.ValidString(file.Label) || strings.ContainsAny(file.Label, "/\\") || strings.ContainsFunc(file.Label, unicode.IsControl) {
			return nil, commandInvalid("Invalid attachment name")
		}
		if len(file.Data) > base64.StdEncoding.EncodedLen(model.MaxAttachmentBytes) || strings.ContainsAny(file.Data, "\r\n") {
			return nil, commandInvalid("Attachment exceeds 512 KiB limit or has invalid data")
		}
		data, err := base64.StdEncoding.Strict().DecodeString(file.Data)
		if err != nil || len(data) == 0 {
			return nil, commandInvalid("Invalid attachment data")
		}
		total += len(data)
		if total > model.MaxAttachmentBytes {
			return nil, commandInvalid("Attachments must total at most 512 KiB")
		}
		kind := "document"
		switch file.ContentType {
		case "image/jpeg", "image/png":
			cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
			if err != nil || "image/"+format != file.ContentType || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 1280 || cfg.Height > 1280 || len(data) > 256<<10 {
				return nil, commandInvalid("Photos must be JPEG/PNG, at most 1280 pixels and 256 KiB")
			}
			kind = "image"
		case "application/pdf":
			if !bytes.HasPrefix(data, []byte("%PDF-")) {
				return nil, commandInvalid("Invalid PDF attachment")
			}
		case "application/msword":
			if !bytes.HasPrefix(data, []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1}) {
				return nil, commandInvalid("Invalid Word attachment")
			}
		case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
			if !bytes.HasPrefix(data, []byte("PK\x03\x04")) {
				return nil, commandInvalid("Invalid Word attachment")
			}
		case "application/rtf":
			if !bytes.HasPrefix(data, []byte("{\\rtf")) {
				return nil, commandInvalid("Invalid RTF attachment")
			}
		case "text/plain", "text/markdown", "text/csv", "application/json", "application/yaml", "text/yaml", "application/xml", "text/xml":
			if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
				return nil, commandInvalid("Document must be UTF-8 text")
			}
		default:
			return nil, commandInvalid("Unsupported attachment format")
		}
		out = append(out, ahptypes.MessageAttachment{Value: &ahptypes.MessageEmbeddedResourceAttachment{Type: ahptypes.MessageAttachmentKindEmbeddedResource, Label: file.Label, ContentType: file.ContentType, Data: file.Data, DisplayKind: &kind}})
	}
	return out, nil
}
