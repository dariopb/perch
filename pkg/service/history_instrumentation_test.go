package service

import (
	"testing"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestLoadedHistoryIsNotReportedAsNewToolOrTurnActivity(t *testing.T) {
	tool := func(id string, done bool) ahptypes.ResponsePart {
		state := ahptypes.ToolCallState{Value: &ahptypes.ToolCallRunningState{ToolCallId: id, Status: ahptypes.ToolCallStatusRunning}}
		if done {
			state.Value = &ahptypes.ToolCallCompletedState{ToolCallId: id, Status: ahptypes.ToolCallStatusCompleted}
		}
		return ahptypes.ResponsePart{Value: &ahptypes.ToolCallResponsePart{Kind: ahptypes.ResponsePartKindToolCall, ToolCall: state}}
	}
	for _, withRecent := range []bool{true, false} {
		cursor := "page"
		old := model.Chat{Handle: "chat", TurnsNextCursor: &cursor, ActiveTurn: &ahptypes.ActiveTurn{Id: "active", ResponseParts: []ahptypes.ResponsePart{tool("active-tool", false)}}}
		next := model.Chat{Handle: "chat", Turns: []ahptypes.Turn{{Id: "older", State: ahptypes.TurnStateComplete, ResponseParts: []ahptypes.ResponsePart{tool("older-tool", true)}}}}
		if withRecent {
			old.Turns = []ahptypes.Turn{{Id: "recent", State: ahptypes.TurnStateComplete}}
			next.Turns = append(next.Turns, old.Turns...)
		}
		next.Turns = append(next.Turns, ahptypes.Turn{Id: "active", State: ahptypes.TurnStateComplete, ResponseParts: []ahptypes.ResponsePart{tool("active-tool", true)}})
		genuine := 0
		chatTransitions(old, next, func(name string, attrs ...any) {
			for i := 0; i+1 < len(attrs); i += 2 {
				if attrs[i+1] == observedID("older") || attrs[i+1] == observedID("older-tool") {
					t.Fatal("older page logged as fresh activity")
				}
			}
			if name == "chat.turn.completed" || name == "tool.status" {
				genuine++
			}
		})
		if genuine != 2 {
			t.Fatal("genuine concurrent active-turn completion was suppressed")
		}
	}
}
