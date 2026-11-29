package ahphost

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type storedContent struct {
	path string
	size int64
	hash [sha256.Size]byte
}

// StoreContentsLocked atomically publishes immutable diff content backed by
// private temporary files. Only changed-file versions supplied by snapshotDiff
// are stored; an empty changeset does not even create a directory.
// Old versions remain readable for cached clients and replay until disposal.
func (h *Host) StoreContentsLocked(owner URI, blobs map[URI][]byte) error {
	store := h.contents[owner]
	if store == nil {
		return fmt.Errorf("changeset was disposed")
	}
	var size int64
	for _, content := range store {
		size += content.size
	}
	for uri, data := range blobs {
		if _, exists := store[uri]; !exists {
			size += int64(len(data))
		}
	}
	if size > 128<<20 {
		return fmt.Errorf("changeset content exceeds the 128 MiB session limit")
	}
	pending := map[URI]storedContent{}
	defer func() {
		for _, content := range pending {
			_ = os.Remove(content.path)
		}
	}()
	for uri, data := range blobs {
		if _, exists := store[uri]; exists {
			continue
		}
		dir := h.contentDirs[owner]
		if dir == "" {
			var err error
			dir, err = os.MkdirTemp("", "zot-ahp-content-*")
			if err != nil {
				return err
			}
			h.contentDirs[owner] = dir
		}
		path := filepath.Join(dir, fmt.Sprintf("%x", sha256.Sum256([]byte(uri))))
		pending[uri] = storedContent{path: path, size: int64(len(data)), hash: sha256.Sum256(data)}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return err
		}
	}
	for uri, content := range pending {
		store[uri] = content
		delete(pending, uri)
	}
	return nil
}

func (h *Host) contentLocked(uri URI) ([]byte, error) {
	for _, store := range h.contents {
		if content, found := store[uri]; found {
			f, err := os.Open(content.path)
			if err != nil {
				return nil, err
			}
			defer f.Close()
			data, err := io.ReadAll(io.LimitReader(f, content.size+1))
			if err != nil {
				return nil, err
			}
			if int64(len(data)) != content.size || sha256.Sum256(data) != content.hash {
				return nil, fmt.Errorf("saved changeset content is corrupt: %s", uri)
			}
			return data, nil
		}
	}
	return nil, Errorf(ahptypes.ErrorCodeNotFound, "Content not found: "+uri)
}

// ContentLocked reads a saved version for host-side changeset operations.
func (h *Host) ContentLocked(uri URI) ([]byte, error) { return h.contentLocked(uri) }

func (h *Host) releaseContentsLocked(owner URI) {
	if dir := h.contentDirs[owner]; dir != "" {
		if err := os.RemoveAll(dir); err != nil {
			h.logf("remove changeset temporary content: %v", err)
		}
	}
	delete(h.contentDirs, owner)
	delete(h.contents, owner)
}

// CloseContentsLocked removes all session-only temporary backups on shutdown.
func (h *Host) CloseContentsLocked() {
	for owner := range h.contents {
		h.releaseContentsLocked(owner)
	}
}

func (h *Host) resolveContentLocked(uri URI) (any, error) {
	data, err := h.contentLocked(uri)
	if err != nil {
		return nil, err
	}
	size := int64(len(data))
	return ahptypes.ResourceResolveResult{Uri: uri, Type: ahptypes.ResourceTypeFile, Size: &size}, nil
}

func (h *Host) readContentLocked(p ahptypes.ResourceReadParams) (any, error) {
	if (p.Position != nil && *p.Position < 0) || (p.Length != nil && *p.Length < 0) {
		return nil, invalidParams("Read position and length must be non-negative")
	}
	data, err := h.contentLocked(p.Uri)
	if err != nil {
		return nil, err
	}
	size := int64(len(data))
	isText := utf8.Valid(data) && !bytes.ContainsRune(data, '\x00')
	start := int64(0)
	if p.Position != nil {
		start = *p.Position
	}
	if start > size {
		start = size
	}
	length := size - start
	if p.Length != nil && *p.Length < length {
		length = *p.Length
	}
	data = data[start : start+length]
	res := ahptypes.ResourceReadResult{Size: &size}
	ct := "application/octet-stream"
	if isText {
		ct = "text/plain"
	}
	if ((p.Encoding == nil && isText) || (p.Encoding != nil && *p.Encoding == ahptypes.ContentEncodingUtf8)) && utf8.Valid(data) {
		res.Data, res.Encoding = string(data), ahptypes.ContentEncodingUtf8
	} else {
		res.Data, res.Encoding = base64.StdEncoding.EncodeToString(data), ahptypes.ContentEncodingBase64
	}
	res.ContentType = &ct
	return res, nil
}
