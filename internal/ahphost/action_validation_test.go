package ahphost

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type validationBackend struct {
	Backend
	validated, applied int
}

func (b *validationBackend) ValidateClientAction(URI, ahptypes.StateAction, string) string {
	b.validated++
	return ""
}
func (b *validationBackend) AfterClientAction(URI, ahptypes.StateAction, string) {
	b.applied++
}

func TestClientTurnTimestampValidation(t *testing.T) {
	for _, timestamp := range []string{"", "not-a-timestamp", "2026-12-26T16:12:42", "2026-02-30T00:00:00Z"} {
		t.Run(timestamp, func(t *testing.T) {
			h := New(Options{Logf: t.Logf}, nil)
			b := &validationBackend{}
			h.SetBackend(b)
			uri := ChatURI("test")
			chat := &ahptypes.ChatState{ModifiedAt: "unchanged", Status: ahptypes.SessionStatusIdle}
			h.CreateChatLocked(uri, chat)
			c := &Conn{clientID: "test-client"}
			a := &ahptypes.ChatTurnStartedAction{Type: ahptypes.ActionTypeChatTurnStarted, TurnId: "bad", StartedAt: timestamp}
			h.dispatchClientActionLocked(c, ahptypes.DispatchActionParams{Channel: uri, Action: ahptypes.StateAction{Value: a}, ClientSeq: 1})
			if chat.ActiveTurn != nil || chat.ModifiedAt != "unchanged" || chat.Status != ahptypes.SessionStatusIdle || b.validated != 0 || b.applied != 0 {
				t.Fatal("invalid action mutated state or reached backend")
			}
			var env ahptypes.ActionEnvelope
			if err := json.Unmarshal(h.replay[0].raw, &env); err != nil {
				t.Fatal(err)
			}
			if env.RejectionReason == nil || env.Origin == nil || env.Origin.ClientSeq != 1 {
				t.Fatalf("missing rejection or origin: %+v", env)
			}
			// A rejection must not poison the channel: a subsequent valid turn
			// still starts and completes normally.
			a.TurnId, a.StartedAt = "good", "2026-12-26T16:12:42.123456789+01:00"
			h.dispatchClientActionLocked(c, ahptypes.DispatchActionParams{Channel: uri, Action: ahptypes.StateAction{Value: a}, ClientSeq: 2})
			h.DispatchLocked(uri, ahptypes.StateAction{Value: &ahptypes.ChatTurnCompleteAction{Type: ahptypes.ActionTypeChatTurnComplete, TurnId: "good", Duration: 4918}})
			if chat.ActiveTurn != nil || len(chat.Turns) != 1 || b.applied != 1 {
				t.Fatal("valid turn did not complete after rejection")
			}
		})
	}
}

func TestReducerDurationValidation(t *testing.T) {
	max := int64(math.MaxInt64 / int64(time.Millisecond))
	for _, duration := range []int64{-1, 0, max, max + 1, math.MaxInt64} {
		for _, action := range []ahptypes.StateAction{
			{Value: &ahptypes.ChatTurnCancelledAction{Duration: duration}},
			{Value: &ahptypes.ChatTurnCompleteAction{Duration: duration}},
			{Value: &ahptypes.ChatErrorAction{Duration: duration}},
		} {
			if rejected := validateReducerInput(action) != ""; rejected != (duration > max) {
				t.Errorf("%T duration %d: rejected=%v", action.Value, duration, rejected)
			}
		}
	}
}

func TestServerTurnTimestampValidation(t *testing.T) {
	h := New(Options{Logf: t.Logf}, nil)
	uri := ChatURI("test")
	chat := &ahptypes.ChatState{}
	h.CreateChatLocked(uri, chat)
	h.DispatchLocked(uri, ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{Type: ahptypes.ActionTypeChatTurnStarted, TurnId: "bad"}})
	if chat.ActiveTurn != nil || h.seq != 0 {
		t.Fatal("invalid server action was reduced or broadcast")
	}
}
