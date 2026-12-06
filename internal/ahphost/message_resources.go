package ahphost

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type messageResource struct {
	data        []byte
	contentType string
}

func IsMessageResource(uri string) bool {
	const prefix = "zot-attachment:/"
	if !strings.HasPrefix(uri, prefix) || len(uri) != len(prefix)+32 {
		return false
	}
	data, err := hex.DecodeString(strings.TrimPrefix(uri, prefix))
	return err == nil && len(data) == 16
}
func (h *Host) RegisterMessageResourceLocked(uri string, data []byte, contentType string) error {
	if !IsMessageResource(uri) || len(data) > 1<<20 {
		return invalidParams("Invalid captured attachment")
	}
	if existing, ok := h.messageResources[uri]; ok {
		if existing.contentType != contentType || !bytes.Equal(existing.data, data) {
			return invalidParams("Attachment resource conflict")
		}
		return nil
	}
	h.messageResources[uri] = messageResource{data: append([]byte(nil), data...), contentType: contentType}
	return nil
}

// ReadResourceLocked resolves only host-owned resources. It never calls back
// into an uploading client or fetches arbitrary HTTP/blob URLs.
func (h *Host) ReadResourceLocked(p ahptypes.ResourceReadParams) (ahptypes.ResourceReadResult, error) {
	if r, ok := h.messageResources[p.Uri]; ok {
		return readMessageResource(r, p)
	}
	if strings.HasPrefix(p.Uri, "zot-content:/") {
		v, err := h.readContentLocked(p)
		if err != nil {
			return ahptypes.ResourceReadResult{}, err
		}
		return v.(ahptypes.ResourceReadResult), nil
	}
	if h.opts.Resources == nil {
		return ahptypes.ResourceReadResult{}, Errorf(ahptypes.ErrorCodeNotFound, "Resource unavailable")
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return ahptypes.ResourceReadResult{}, invalidParams("Invalid resource request")
	}
	value, err := h.opts.Resources.Handle("resourceRead", raw)
	if err != nil {
		return ahptypes.ResourceReadResult{}, err
	}
	r, ok := value.(ahptypes.ResourceReadResult)
	if !ok {
		return ahptypes.ResourceReadResult{}, Errorf(ahptypes.ErrorCodeInternalError, "Invalid resource response")
	}
	return r, nil
}
func readMessageResource(r messageResource, p ahptypes.ResourceReadParams) (ahptypes.ResourceReadResult, error) {
	if p.Position != nil && *p.Position < 0 || p.Length != nil && *p.Length < 0 {
		return ahptypes.ResourceReadResult{}, invalidParams("Invalid attachment read range")
	}
	start, end := int64(0), int64(len(r.data))
	if p.Position != nil {
		start = *p.Position
	}
	if start > end {
		start = end
	}
	if p.Length != nil && *p.Length < end-start {
		end = start + *p.Length
	}
	data := r.data[start:end]
	size := int64(len(r.data))
	out := ahptypes.ResourceReadResult{Size: &size, ContentType: &r.contentType, Encoding: ahptypes.ContentEncodingBase64, Data: base64.StdEncoding.EncodeToString(data)}
	if p.Encoding != nil && *p.Encoding == ahptypes.ContentEncodingUtf8 && utf8.Valid(data) {
		out.Encoding = ahptypes.ContentEncodingUtf8
		out.Data = string(data)
	}
	return out, nil
}
func messageHasResource(m ahptypes.Message, uri string) bool {
	for _, a := range m.Attachments {
		if r, ok := a.Value.(*ahptypes.MessageResourceAttachment); ok && r.Uri == uri {
			return true
		}
	}
	return false
}
func chatHasResource(chat *ahptypes.ChatState, uri string) bool {
	if chat.ActiveTurn != nil && messageHasResource(chat.ActiveTurn.Message, uri) {
		return true
	}
	for _, turn := range chat.Turns {
		if messageHasResource(turn.Message, uri) {
			return true
		}
	}
	for _, queued := range chat.QueuedMessages {
		if messageHasResource(queued.Message, uri) {
			return true
		}
	}
	return false
}
func (h *Host) messageResourceAuthorizedLocked(c *Conn, uri string) bool {
	for chatURI, chat := range h.chats {
		allowed := false
		if _, ok := c.subs[chatURI]; ok {
			allowed = true
		}
		if !allowed {
			for sessionURI, session := range h.sessions {
				if _, ok := c.subs[sessionURI]; ok {
					for _, summary := range session.Chats {
						if summary.Resource == chatURI {
							allowed = true
							break
						}
					}
				}
			}
		}
		if allowed && chatHasResource(chat, uri) {
			return true
		}
	}
	return false
}
func (h *Host) pruneMessageResourcesLocked() {
	used := map[string]bool{}
	mark := func(m ahptypes.Message) {
		for _, a := range m.Attachments {
			if r, ok := a.Value.(*ahptypes.MessageResourceAttachment); ok {
				used[r.Uri] = true
			}
		}
	}
	for _, chat := range h.chats {
		if chat.ActiveTurn != nil {
			mark(chat.ActiveTurn.Message)
		}
		for _, turn := range chat.Turns {
			mark(turn.Message)
		}
		for _, pending := range chat.QueuedMessages {
			mark(pending.Message)
		}
	}
	for uri := range h.messageResources {
		if !used[uri] {
			delete(h.messageResources, uri)
		}
	}
}
func (h *Host) handleMessageResourceLocked(c *Conn, method string, p ahptypes.ResourceReadParams) (any, error) {
	r, ok := h.messageResources[p.Uri]
	if !ok {
		return nil, Errorf(ahptypes.ErrorCodeNotFound, "Attachment unavailable")
	}
	if !h.messageResourceAuthorizedLocked(c, p.Uri) {
		return nil, Errorf(ahptypes.ErrorCodePermissionDenied, "Subscribe to the owning chat or session before reading its attachment")
	}
	if method == "resourceRead" {
		return readMessageResource(r, p)
	}
	if method == "resourceResolve" {
		size := int64(len(r.data))
		return ahptypes.ResourceResolveResult{Uri: p.Uri, Type: ahptypes.ResourceTypeFile, Size: &size}, nil
	}
	return nil, Errorf(ahptypes.ErrorCodePermissionDenied, "Captured attachments are read-only")
}
