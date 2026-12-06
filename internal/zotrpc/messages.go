package zotrpc

import "encoding/json"

// MessageResource is immutable captured attachment content. It is not a path
// or a URL for fetching content from a client machine.
type MessageResource struct {
	Data        []byte `json:"data"`
	ContentType string `json:"contentType"`
}

// PreparedMessage is persisted before admission to zot. RequestID and the
// eventual SubmissionID bind it to the actual durable conversation entry.
type PreparedMessage struct {
	RequestID      string                     `json:"requestId"`
	ConversationID string                     `json:"conversationId"`
	SubmissionID   string                     `json:"submissionId,omitempty"`
	TurnID         string                     `json:"turnId,omitempty"`
	Message        json.RawMessage            `json:"message"`
	Resources      map[string]MessageResource `json:"resources,omitempty"`
}
