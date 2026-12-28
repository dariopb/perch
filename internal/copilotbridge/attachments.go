package copilotbridge

import (
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const maxAttachment = 8 << 20

type historyContent struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
	URI      string `json:"uri"`
	Name     string `json:"name"`
	Resource *struct {
		URI      string  `json:"uri"`
		MimeType string  `json:"mimeType"`
		Text     *string `json:"text"`
		Blob     string  `json:"blob"`
	} `json:"resource"`
}

func (b *Bridge) appendHistoryContent(s *session, content historyContent) {
	msg := &s.history.ActiveTurn.Message
	if content.Type == "text" {
		msg.Text += content.Text
		return
	}
	label, kind := content.Name, "document"
	if label == "" {
		label = "Attachment"
	}
	data, contentType := content.Data, content.MimeType
	switch content.Type {
	case "image":
		kind = "image"
		if label == "Attachment" {
			label = "Image"
		}
	case "resource":
		if content.Resource == nil {
			b.unavailableHistoryAttachment(msg, label)
			return
		}
		contentType, data = content.Resource.MimeType, content.Resource.Blob
		if content.Resource.Text != nil {
			data = base64.StdEncoding.EncodeToString([]byte(*content.Resource.Text))
			if contentType == "" {
				contentType = "text/plain"
			}
		}
	case "resource_link":
		uri, err := url.Parse(content.URI)
		if err != nil || uri.Scheme != "file" {
			b.unavailableHistoryAttachment(msg, label)
			return
		}
		if strings.HasPrefix(contentType, "image/") {
			kind = "image"
		}
		msg.Attachments = append(msg.Attachments, ahptypes.MessageAttachment{Value: &ahptypes.MessageResourceAttachment{
			Type: ahptypes.MessageAttachmentKindResource, Uri: content.URI, Label: label,
			ContentType: &contentType, DisplayKind: &kind,
		}})
		return
	default:
		b.unavailableHistoryAttachment(msg, label)
		return
	}
	_, _, mimeErr := mime.ParseMediaType(contentType)
	if len(data) > base64.StdEncoding.EncodedLen(maxAttachment) || mimeErr != nil {
		b.unavailableHistoryAttachment(msg, label)
		return
	}
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil || len(decoded) > maxAttachment {
		b.unavailableHistoryAttachment(msg, label)
		return
	}
	if strings.HasPrefix(contentType, "image/") {
		kind = "image"
	}
	msg.Attachments = append(msg.Attachments, ahptypes.MessageAttachment{Value: &ahptypes.MessageEmbeddedResourceAttachment{
		Type: ahptypes.MessageAttachmentKindEmbeddedResource, Label: label, ContentType: contentType, Data: data, DisplayKind: &kind,
	}})
}

func (b *Bridge) unavailableHistoryAttachment(msg *ahptypes.Message, label string) {
	b.opts.Logf("copilot history attachment unavailable or unsupported")
	msg.Attachments = append(msg.Attachments, ahptypes.MessageAttachment{Value: &ahptypes.SimpleMessageAttachment{
		Type: ahptypes.MessageAttachmentKindSimple, Label: label + " (unavailable)",
	}})
}

func validateAttachments(msg ahptypes.Message) string {
	if msg.Model != nil && len(msg.Model.Config) > 0 {
		return "Copilot reasoning/config options currently use --copilot-arg, not message.model.config"
	}
	if len(msg.Attachments) > 16 {
		return "Too many attachments"
	}
	for _, a := range msg.Attachments {
		switch v := a.Value.(type) {
		case *ahptypes.SimpleMessageAttachment:
			if v.ModelRepresentation == nil {
				return "Copilot simple attachments require modelRepresentation"
			}
		case *ahptypes.MessageEmbeddedResourceAttachment:
			if len(v.Data) > 12<<20 {
				return "Attachment is too large"
			}
			if v.Selection != nil {
				return "Copilot attachment selections are not supported"
			}
		case *ahptypes.MessageResourceAttachment:
			if !strings.HasPrefix(v.Uri, "file:") {
				return "Copilot supports local file or embedded attachments"
			}
			if v.Selection != nil {
				return "Copilot attachment selections are not supported"
			}
		default:
			return "Unsupported Copilot attachment"
		}
	}
	return ""
}
func promptBlocks(msg ahptypes.Message, cwd string, image bool) ([]any, error) {
	blocks := []any{map[string]any{"type": "text", "text": msg.Text}}
	total := len(msg.Text)
	if total > 16<<20 {
		return nil, fmt.Errorf("message too large")
	}
	for _, a := range msg.Attachments {
		var data []byte
		var mime, label string
		switch v := a.Value.(type) {
		case *ahptypes.SimpleMessageAttachment:
			if v.ModelRepresentation == nil {
				return nil, fmt.Errorf("attachment representation missing")
			}
			total += len(*v.ModelRepresentation)
			if total > 16<<20 {
				return nil, fmt.Errorf("message too large")
			}
			blocks = append(blocks, map[string]any{"type": "text", "text": *v.ModelRepresentation})
			continue
		case *ahptypes.MessageEmbeddedResourceAttachment:
			var err error
			data, err = base64.StdEncoding.DecodeString(v.Data)
			if err != nil {
				return nil, err
			}
			mime, label = v.ContentType, v.Label
		case *ahptypes.MessageResourceAttachment:
			path, err := ahphost.FileURIToPath(v.Uri)
			if err != nil {
				return nil, err
			}
			path, err = filepath.EvalSymlinks(path)
			if err != nil {
				return nil, err
			}
			rel, err := filepath.Rel(cwd, path)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return nil, fmt.Errorf("attachment is outside the session workspace")
			}
			f, err := os.Open(path)
			if err != nil {
				return nil, err
			}
			info, err := f.Stat()
			if err != nil || !info.Mode().IsRegular() {
				f.Close()
				return nil, fmt.Errorf("attachment is not a regular file")
			}
			data, err = io.ReadAll(io.LimitReader(f, maxAttachment+1))
			f.Close()
			if err != nil {
				return nil, err
			}
			label = v.Label
			if v.ContentType != nil {
				mime = *v.ContentType
			}
		default:
			return nil, fmt.Errorf("unsupported attachment")
		}
		total += len(data)
		if len(data) > maxAttachment || total > 16<<20 {
			return nil, fmt.Errorf("attachment too large")
		}
		if strings.HasPrefix(mime, "image/") {
			if !image {
				return nil, fmt.Errorf("Copilot does not advertise image input")
			}
			blocks = append(blocks, map[string]any{"type": "image", "data": base64.StdEncoding.EncodeToString(data), "mimeType": mime})
		} else {
			if !utf8.Valid(data) || strings.ContainsRune(string(data), 0) {
				return nil, fmt.Errorf("unsupported binary attachment")
			}
			blocks = append(blocks, map[string]any{"type": "text", "text": label + "\n" + string(data)})
		}
	}
	return blocks, nil
}
