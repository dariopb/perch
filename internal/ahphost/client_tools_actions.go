package ahphost

import (
	"encoding/json"
	"regexp"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

var clientToolName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// Returns handled for tool responses, which belong to the shared broker rather
// than an agent's built-in tool confirmation/execution path.
func (h *Host) validateToolActionLocked(channel URI, a ahptypes.StateAction, client string) (handled bool, reason string) {
	switch v := a.Value.(type) {
	case *ahptypes.SessionActiveClientSetAction:
		if v.ActiveClient.ClientId != client {
			return false, "activeClient.clientId must match the connection"
		}
		seen := map[string]bool{}
		for _, t := range v.ActiveClient.Tools {
			if !clientToolName.MatchString(t.Name) || seen[t.Name] {
				return false, "tool names must be unique ASCII identifiers (1–64 characters)"
			}
			seen[t.Name] = true
			for _, schema := range []*json.RawMessage{t.InputSchema, t.OutputSchema} {
				if schema != nil {
					var obj map[string]json.RawMessage
					if json.Unmarshal(*schema, &obj) != nil || obj == nil {
						return false, "tool schema must be an object"
					}
				}
			}
		}
	case *ahptypes.SessionActiveClientRemovedAction:
		if v.ClientId != client {
			return false, "clientId must match the connection"
		}
	case *ahptypes.ChatToolCallCompleteAction:
		if v.RequiresResultConfirmation != nil && *v.RequiresResultConfirmation {
			return true, "client tool results cannot request confirmation"
		}
		return h.validateToolResponseLocked(channel, v.TurnId, v.ToolCallId, client)
	case *ahptypes.ChatToolCallContentChangedAction:
		return h.validateToolResponseLocked(channel, v.TurnId, v.ToolCallId, client)
	}
	return false, ""
}
func (h *Host) validateToolResponseLocked(chat, turn, id, client string) (bool, string) {
	p := h.toolCalls[id]
	if p == nil || p.chat != chat || p.turn != turn {
		return true, "No matching client tool execution"
	}
	if p.client != client {
		return true, "Only the owning client may complete this tool"
	}
	if c := h.chats[chat]; c == nil || c.ActiveTurn == nil || c.ActiveTurn.Id != turn {
		return true, "No matching active turn"
	}
	return true, ""
}
func (h *Host) cancelTurnClientToolsLocked(chat, turn string) {
	if c := h.chats[chat]; c != nil && c.ActiveTurn != nil && c.ActiveTurn.Id == turn {
		h.cancelClientToolsLocked("", chat, "")
	}
}
func (h *Host) beforeToolActionLocked(channel URI, a ahptypes.StateAction) {
	switch v := a.Value.(type) {
	case *ahptypes.ChatTurnCancelledAction:
		h.cancelTurnClientToolsLocked(channel, v.TurnId)
	case *ahptypes.ChatTurnCompleteAction:
		h.cancelTurnClientToolsLocked(channel, v.TurnId)
	case *ahptypes.ChatErrorAction:
		h.cancelTurnClientToolsLocked(channel, v.TurnId)
	case *ahptypes.SessionActiveClientRemovedAction:
		h.cancelClientToolsLocked(channel, "", v.ClientId)
	case *ahptypes.SessionActiveClientSetAction:
		// Re-registration invalidates the previous executor contract.
		for id, p := range h.toolCalls {
			if p.session == channel && p.client == v.ActiveClient.ClientId {
				h.failClientToolLocked(id, "Client tool registration changed")
			}
		}
	}
}
