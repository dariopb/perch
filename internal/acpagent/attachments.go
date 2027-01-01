package acpagent

import (
	"bytes"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const maxClientAttachment = 8 << 20

func clientAttachment(root, filename, label string, budget int) (*ahptypes.MessageEmbeddedResourceAttachment, error) {
	if root == "" || !filepath.IsAbs(filename) {
		return nil, nil
	}
	rel, err := filepath.Rel(root, filename)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, nil
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 3 || !strings.HasPrefix(parts[0], "thr_") || parts[1] != "Attachments" {
		return nil, nil
	}
	if budget <= 0 {
		return nil, invalid("Attachments exceed the prompt size limit")
	}
	storage, err := os.OpenRoot(root)
	if err != nil {
		return nil, invalid("Client attachment directory is unavailable")
	}
	defer storage.Close()
	dir, err := storage.OpenRoot(filepath.Join(parts[0], parts[1]))
	if err != nil {
		return nil, invalid("Thread attachment directory is unavailable")
	}
	defer dir.Close()
	info, err := dir.Stat(parts[2])
	if err != nil || !info.Mode().IsRegular() {
		return nil, invalid("Client attachment is unavailable or not a regular file")
	}
	limit := min(maxClientAttachment, budget/4*3)
	if info.Size() > int64(limit) {
		return nil, invalid("Client attachment exceeds the prompt size limit")
	}
	file, err := dir.Open(parts[2])
	if err != nil {
		return nil, invalid("Client attachment could not be opened")
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, invalid("Client attachment is not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil {
		return nil, invalid("Client attachment could not be read")
	}
	if len(data) > limit {
		return nil, invalid("Client attachment exceeds the prompt size limit")
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, invalid("Client attachment must be UTF-8 text")
	}
	return &ahptypes.MessageEmbeddedResourceAttachment{
		Type: ahptypes.MessageAttachmentKindEmbeddedResource, Label: label,
		ContentType: "text/plain", Data: base64.StdEncoding.EncodeToString(data),
	}, nil
}
