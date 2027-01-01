package acpagent

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dariopb/perch/internal/ahphost"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestClientUploadEmbeddedWithoutReadingOtherLinks(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "thr_test", "Attachments")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	upload := filepath.Join(dir, "Pasted text.txt")
	outside := filepath.Join(t.TempDir(), "shared.txt")
	other := filepath.Join(root, "thr_test", "not-an-upload.txt")
	contents := strings.Repeat("example detail\n", 1024)
	if err := os.WriteFile(upload, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	linked := func(file string) block {
		return block{Type: "resource_link", URI: ahphost.PathToFileURI(file)}
	}
	msg, err := message([]block{linked(upload), linked(outside), linked(other)}, root)
	if err != nil {
		t.Fatal(err)
	}
	attachment, ok := msg.Attachments[0].Value.(*ahptypes.MessageEmbeddedResourceAttachment)
	if !ok || attachment.Label != "Pasted text.txt" || attachment.ContentType != "text/plain" ||
		attachment.Data != base64.StdEncoding.EncodeToString([]byte(contents)) {
		t.Fatal("uploaded text did not become an embedded attachment")
	}
	for i, p := range []string{outside, other} {
		if link, ok := msg.Attachments[i+1].Value.(*ahptypes.MessageResourceAttachment); !ok || link.Uri != ahphost.PathToFileURI(p) {
			t.Fatal("non-upload link must be left for the host")
		}
	}
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	escape := filepath.Join(dir, "escape.txt")
	if err := os.Symlink(outside, escape); err != nil {
		t.Fatal(err)
	}
	if _, err := message([]block{linked(escape)}, root); err == nil {
		t.Fatal("upload symlink escaped the permitted root")
	}
	if _, err := clientAttachment(root, upload, "pasted", 100); err == nil {
		t.Fatal("oversized attachment exceeded its byte budget")
	}
}
