package zotrpc

// ChildChat is emitted only after the continuous adapter verifies the child's
// exact conversation and call owner. Snapshot replaces the bounded timeline;
// other frames append events to that same stable conversation.
type ChildChat struct {
	ID            string  `json:"id"`
	ParentID      string  `json:"parent_id"`
	ParentRunID   string  `json:"parent_run_id"`
	ParentCallID  string  `json:"parent_call_id"`
	RunID         string  `json:"run_id,omitempty"`
	Title         string  `json:"title"`
	Model         string  `json:"model"`
	Snapshot      bool    `json:"snapshot,omitempty"`
	Events        []Event `json:"events,omitempty"`
	HistoryBefore uint64  `json:"history_before,omitempty"`
	HistoryFloor  uint64  `json:"history_floor,omitempty"`
	HistoryMore   bool    `json:"history_more,omitempty"`
}
