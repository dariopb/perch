package ahphost

import (
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// validateReducerInput checks fields that the upstream reducers assume are
// valid. In particular, a bad startedAt is accepted at turn start but panics
// later at completion, after the reducer has already mutated the chat.
func validateReducerInput(action ahptypes.StateAction) string {
	var duration int64
	switch a := action.Value.(type) {
	case *ahptypes.ChatTurnStartedAction:
		if _, err := time.Parse(time.RFC3339Nano, a.StartedAt); err != nil {
			return "startedAt must be a valid RFC 3339 timestamp"
		}
		return ""
	case *ahptypes.ChatTurnCancelledAction:
		duration = a.Duration
	case *ahptypes.ChatTurnCompleteAction:
		duration = a.Duration
	case *ahptypes.ChatErrorAction:
		duration = a.Duration
	default:
		return ""
	}
	// Negative durations are clamped by the reducer. Positive durations must
	// fit time.Duration when converted from milliseconds, or it panics.
	if duration > int64((1<<63-1)/int64(time.Millisecond)) {
		return "duration is too large"
	}
	return ""
}
