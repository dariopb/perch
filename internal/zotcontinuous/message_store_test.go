package zotcontinuous

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

func TestStoredZotUserImagesAndStructuredMetadataProjection(t *testing.T) {
	// Matches Runtime.admissionOps: images are separate from content; user
	// entries have no provider message containing AHP attachment metadata.
	var entry Entry
	if err := json.Unmarshal([]byte(`{"id":"entry","conversation_id":"c","submission_id":"sid","type":"user","content":"","images":[{"mime_type":"image/png","data":"AQID"}]}`), &entry); err != nil {
		t.Fatal(err)
	}
	event := newProjector().entry(entry)[0]
	var msg struct {
		Text        string
		Attachments []struct{ Label, ContentType, Data string }
	}
	if err := json.Unmarshal(event.UserMessage, &msg); err != nil || len(msg.Attachments) != 1 || msg.Text != "" || msg.Attachments[0].ContentType != "image/png" || msg.Attachments[0].Data != "AQID" {
		t.Fatal("native stored image was not recovered")
	}
	raw := json.RawMessage(`{"text":"original","origin":{"kind":"user"},"attachments":[{"type":"embeddedResource","label":"original-label.png","contentType":"image/png","data":"AQID","displayKind":"image","_meta":{"nonce":"preserve"}}]}`)
	entry.RecoveredMessage = raw
	entry.Content = "transformed model input must not be parsed"
	event = newProjector().entry(entry)[0]
	if string(event.UserMessage) != string(raw) {
		t.Fatal("original structured message reduced to transformed text")
	}
}
func TestDurableMessageAssociationRecoversCrashBeforeAdmissionBinding(t *testing.T) {
	dir := t.TempDir()
	store := newMessageStore(dir)
	original := json.RawMessage(`{"text":"","origin":{"kind":"user"},"attachments":[{"type":"embeddedResource","label":"document.txt","contentType":"text/plain","data":"ZG9jdW1lbnQ="}]}`)
	p := zotrpc.PreparedMessage{RequestID: "stable-request", ConversationID: "conversation", TurnID: "original-turn", Message: original}
	if err := store.save(p); err != nil {
		t.Fatal(err)
	}
	// Simulate restart: no in-memory turn map and no sidecar submission binding.
	local, remote := net.Pipe()
	c := &Client{conn: local, conversation: "conversation", messages: newMessageStore(dir), pending: map[string]chan response{}, frames: make(chan json.RawMessage, 8), done: make(chan struct{})}
	go c.readLoop()
	t.Cleanup(func() { c.Close(); remote.Close(); <-c.done })
	called := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(remote)
		if scanner.Scan() {
			var req struct {
				ID, Method string
				Params     struct{ ID string }
			}
			_ = json.Unmarshal(scanner.Bytes(), &req)
			called <- req.Method
			response := rawValue(map[string]any{"type": "response", "id": req.ID, "success": true, "data": map[string]any{"id": "submission", "conversation_id": "conversation", "request_id": "stable-request"}})
			_, _ = remote.Write(append(response, '\n'))
		}
	}()
	entry := Entry{ID: "entry-id", Type: "user", ConversationID: "conversation", SubmissionID: "submission", Content: "transformed"}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := c.hydrateEntry(ctx, "conversation", &entry); err != nil {
		t.Fatal(err)
	}
	if method := <-called; method != "submission.get" {
		t.Fatalf("recovery caused an effect: %s", method)
	}
	event := newProjector().entry(entry)[0]
	if string(event.UserMessage) != string(original) || event.MessageTurnID != "original-turn" {
		t.Fatal("request identity did not restore original attachment message")
	}
	recovered, found, _, err := newMessageStore(dir).bySubmission("conversation", "submission")
	if err != nil || !found || string(recovered.Message) != string(original) {
		t.Fatal("stable submission association was not durably recovered")
	}
	stat, err := os.Stat(filepath.Join(dir, messageHash("conversation"), messageHash("stable-request")+".json"))
	if err != nil || stat.Mode().Perm() != 0600 {
		t.Fatal("attachment metadata is not private")
	}
}
func TestMessageStoreRejectsUnsafeOrCorruptMetadataAndNoSubmissionOnPrepareFailure(t *testing.T) {
	root := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(root, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	c := &Client{conversation: "c", messages: newMessageStore(root)}
	if _, err := c.PrepareUserMessage("turn", json.RawMessage(`{"text":"x"}`), nil); err == nil {
		t.Fatal("failed metadata persistence accepted attachment")
	}
	// A nil transport proves prepare did not send a prompt/model request.
	dir := t.TempDir()
	store := newMessageStore(dir)
	p := zotrpc.PreparedMessage{RequestID: "request", ConversationID: "c", Message: json.RawMessage(`{"text":"x"}`)}
	if err := store.save(p); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, messageHash("c"), messageHash("request")+".json")
	if err := os.WriteFile(file, []byte(`{"version":1,"conversationId":"foreign","requestId":"request","message":{"text":"SECRET"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	_, _, err := newMessageStore(dir).byRequest("c", "request")
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatal("corrupt/foreign metadata accepted or leaked")
	}
	// Inline resource bytes stay exact through durable JSON storage.
	p.Resources = map[string]zotrpc.MessageResource{"zot-attachment:/00112233445566778899aabbccddeeff": {ContentType: "image/png", Data: []byte{1, 2, 3}}}
	resources := newMessageStore(t.TempDir())
	if err := resources.save(p); err != nil {
		t.Fatal(err)
	}
	read, ok, err := resources.byRequest("c", "request")
	if err != nil || !ok || !bytes.Equal(read.Resources["zot-attachment:/00112233445566778899aabbccddeeff"].Data, []byte{1, 2, 3}) {
		t.Fatal("durable resource bytes changed")
	}

}
