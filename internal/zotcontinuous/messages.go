package zotcontinuous

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

func (c *Client) PrepareUserMessage(turn string, message json.RawMessage, resources map[string]zotrpc.MessageResource) (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", errMessageMetadata
	}
	id := "zot-ahp-" + hex.EncodeToString(random[:])
	p := zotrpc.PreparedMessage{RequestID: id, ConversationID: c.conversation, TurnID: turn, Message: message, Resources: resources}
	if err := c.messages.save(p); err != nil {
		_ = c.messages.discardUnadmitted(c.conversation, id)
		return "", err
	}
	return id, nil
}
func (c *Client) UpdatePreparedTurn(request, turn string) error {
	p, ok, err := c.messages.byRequest(c.conversation, request)
	if err != nil || !ok {
		return errMessageMetadata
	}
	p.TurnID = turn
	return c.messages.save(p)
}
func (c *Client) hydrateEntry(ctx context.Context, cid string, e *Entry) error {
	if e.ConversationID == "" {
		e.ConversationID = cid
	}
	if e.ConversationID != cid {
		return errMessageMetadata
	}
	if e.Type != "user" && e.Type != "steer" && e.Type != "continue" {
		return nil
	}
	p, found, pending, err := c.messages.bySubmission(cid, e.SubmissionID)
	if err != nil {
		return err
	}
	// A crash can occur between zot admission and sidecar binding. The immutable
	// request record was already synced; ask zot for its actual request identity.
	if !found && pending && e.SubmissionID != "" {
		raw, err := c.call(ctx, "submission.get", map[string]any{"id": e.SubmissionID})
		if err != nil {
			return errMessageMetadata
		}
		var sub submission
		if json.Unmarshal(raw, &sub) != nil || sub.ID != e.SubmissionID || sub.ConversationID != cid {
			return errMessageMetadata
		}
		p, found, err = c.messages.byRequest(cid, sub.RequestID)
		if err != nil {
			return err
		}
		if found {
			if p.SubmissionID != "" && p.SubmissionID != e.SubmissionID {
				return errMessageMetadata
			}
			_ = c.messages.bind(cid, sub.RequestID, e.SubmissionID)
		}
	}
	if found {
		e.RecoveredMessage = p.Message
		e.RecoveredResources = p.Resources
		e.RecoveredTurnID = p.TurnID
	}
	return nil
}
func (c *Client) hydrateMessages(ctx context.Context, s *Snapshot) error {
	for i := range s.Entries {
		if err := c.hydrateEntry(ctx, s.Conversation.ID, &s.Entries[i]); err != nil {
			return err
		}
	}
	return nil
}
func userEntryEvent(e Entry) zotrpc.Event {
	ev := zotrpc.Event{Type: "user_message", ID: e.ID, Message: e.Content, UserMessage: e.RecoveredMessage, MessageResources: e.RecoveredResources, MessageTurnID: e.RecoveredTurnID, MessageConversationID: e.ConversationID, HistoryArchived: e.Archived, ArchiveReset: e.ArchiveReset}
	if len(ev.UserMessage) == 0 && len(e.Images) > 0 {
		// Native zot entries retain image bytes/MIME, but have no original filename
		// or AHP display metadata. Do not infer labels/documents from prompt text.
		var attachments []any
		for i, image := range e.Images {
			attachments = append(attachments, map[string]any{"type": "embeddedResource", "label": fmt.Sprintf("Image %d", i+1), "displayKind": "image", "contentType": image.MimeType, "data": base64.StdEncoding.EncodeToString(image.Data)})
		}
		ev.UserMessage, _ = json.Marshal(map[string]any{"text": e.Content, "origin": map[string]string{"kind": "user"}, "attachments": attachments})
	}
	return ev
}
