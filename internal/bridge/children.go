package bridge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"time"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const maxSessionChildChats = 128

type childView struct {
	uri     ahphost.URI
	info    zotrpc.ChildChat
	mapper  *turnMapper
	turnSeq int
}

func childChatURI(session, cid string) ahphost.URI {
	sum := sha256.Sum256([]byte(session + "\x00" + cid))
	return ahphost.ChatURI("subagent-" + hex.EncodeToString(sum[:]))
}
func (b *Bridge) parentChat(s *session, cid string) (ahphost.URI, *turnMapper) {
	if cid == s.conversation {
		return s.chat, s.mapper
	}
	if child := s.children[cid]; child != nil {
		return child.uri, child.mapper
	}
	return "", nil
}

// Never attach a historical child to an ambiguous repeated provider call ID.
// Live run identity selects the active turn; otherwise require one exact card.
func spawningCard(chat *ahptypes.ChatState, mapper *turnMapper, run, call string) *ahptypes.ToolCallResponsePart {
	if chat == nil {
		return nil
	}
	var matches []*ahptypes.ToolCallResponsePart
	collect := func(parts []ahptypes.ResponsePart) {
		for _, p := range parts {
			if t, ok := p.Value.(*ahptypes.ToolCallResponsePart); ok {
				id, name, _ := cardFields(t)
				if id == call && name == "subagent" {
					matches = append(matches, t)
				}
			}
		}
	}
	if chat.ActiveTurn != nil {
		collect(chat.ActiveTurn.ResponseParts)
		if len(matches) == 1 && mapper != nil && mapper.runID == run {
			return matches[0]
		}
		if mapper != nil && mapper.runID != run {
			matches = nil
		}
	}
	for _, turn := range chat.Turns {
		collect(turn.ResponseParts)
	}
	if len(matches) == 1 {
		return matches[0]
	}
	return nil
}
func cardFields(card *ahptypes.ToolCallResponsePart) (string, string, map[string]json.RawMessage) {
	switch t := card.ToolCall.Value.(type) {
	case *ahptypes.ToolCallStreamingState:
		return t.ToolCallId, t.ToolName, t.Meta
	case *ahptypes.ToolCallRunningState:
		return t.ToolCallId, t.ToolName, t.Meta
	case *ahptypes.ToolCallCompletedState:
		return t.ToolCallId, t.ToolName, t.Meta
	case *ahptypes.ToolCallCancelledState:
		return t.ToolCallId, t.ToolName, t.Meta
	case *ahptypes.ToolCallPendingConfirmationState:
		return t.ToolCallId, t.ToolName, t.Meta
	default:
		return "", "", nil
	}
}
func cardChildURI(card *ahptypes.ToolCallResponsePart) string {
	_, _, meta := cardFields(card)
	var uri string
	_ = json.Unmarshal(meta["subagentChatUri"], &uri)
	return uri
}
func (b *Bridge) onChildChatLocked(s *session, info *zotrpc.ChildChat) {
	if s.disposed || info.ID == "" || info.ParentID == "" || info.ParentCallID == "" || info.ParentRunID == "" {
		return
	}
	parent, parentMapper := b.parentChat(s, info.ParentID)
	card := spawningCard(b.host.ChatLocked(parent), parentMapper, info.ParentRunID, info.ParentCallID)
	if parent == "" || card == nil {
		return
	}
	if linked := cardChildURI(card); linked != "" && linked != childChatURI(s.uri, info.ID) {
		return
	}
	if s.children == nil {
		s.children = map[string]*childView{}
	}
	node := s.children[info.ID]
	if node == nil {
		if !info.Snapshot || len(s.children) >= maxSessionChildChats {
			return
		}
		node = &childView{uri: childChatURI(s.uri, info.ID)}
		s.children[info.ID] = node
	} else if node.info.ParentID != info.ParentID || node.info.ParentRunID != info.ParentRunID || node.info.ParentCallID != info.ParentCallID {
		return
	}
	node.info = *info
	node.info.Events = nil
	if info.Snapshot {
		node.mapper = nil
		node.turnSeq = 0
		readOnly := ahptypes.ChatInteractivityReadOnly
		provider := Provider
		flags := ahptypes.SessionStatus(0)
		if old := b.host.ChatLocked(node.uri); old != nil {
			flags = old.Status &^ statusActivityMask
		}
		chat := &ahptypes.ChatState{Resource: node.uri, Title: info.Title, Status: ahptypes.SessionStatusIdle | flags, ModifiedAt: now(), Provider: &provider, Interactivity: &readOnly, WorkingDirectories: append([]ahphost.URI(nil), b.host.SessionLocked(s.uri).WorkingDirectories...), Origin: &ahptypes.ChatOrigin{Value: &ahptypes.ChatToolOrigin{Kind: ahptypes.ChatOriginKindTool, Chat: parent, ToolCallId: info.ParentCallID}}, Turns: []ahptypes.Turn{}}
		for _, ev := range info.Events {
			for _, a := range b.childActions(s, node, ev) {
				ahp.ApplyActionToChat(chat, a)
			}
		}
		// Replaying historical turn starts marks chats unread in the reducer;
		// a snapshot replacement is not new activity, so restore view flags.
		chat.Status = (chat.Status & statusActivityMask) | flags
		b.setHistoryWindowLocked(s, chat, info.ID, info.HistoryBefore, info.HistoryFloor, info.HistoryMore)
		b.host.PublishChatSnapshotLocked(node.uri, chat)
	} else {
		for _, ev := range info.Events {
			for _, a := range b.childActions(s, node, ev) {
				b.host.DispatchLocked(node.uri, a)
			}
		}
	}
	b.publishChildSummary(s, node)
	b.linkChildLocked(s, node)
	// Snapshot replacement rebuilt nested tool cards without links. Restore
	// their already-verified reverse/forward edges before publishing catalogs.
	if info.Snapshot {
		for _, nested := range s.children {
			if nested.info.ParentID == info.ID {
				b.linkChildLocked(s, nested)
			}
		}
	}
	b.publishLocked(s)
}
func (b *Bridge) childActions(s *session, node *childView, ev zotrpc.Event) []ahptypes.StateAction {
	var out []ahptypes.StateAction
	start := func(message ahptypes.Message, id string) {
		node.turnSeq++
		if id == "" {
			id = fmt.Sprintf("%s/%d", node.info.RunID, node.turnSeq)
		}
		sum := sha256.Sum256([]byte(node.info.ID + "\x00" + id))
		turn := "child-turn-" + hex.EncodeToString(sum[:])
		if ev.MessageTurnID != "" {
			turn = ev.MessageTurnID
		}
		if node.info.Model != "" && message.Model == nil && len(ev.UserMessage) == 0 {
			message.Model = &ahptypes.ModelSelection{Id: node.info.Model}
		}
		out = append(out, act(&ahptypes.ChatTurnStartedAction{TurnId: turn, StartedAt: now(), Message: message}))
		node.mapper = newTurnMapper(turn, time.Now(), s.cwd, node.info.Model)
		node.mapper.runID = node.info.RunID
	}
	if ev.Type == "user_message" {
		if node.mapper == nil {
			message, err := messageFromEvent(ev)
			if err != nil || b.registerMessageResourcesLocked(ev) != nil {
				b.logf("session %s: child attachment recovery failed", s.uri)
				return nil
			}
			start(message, ev.ID)
		}
		return out
	}
	if ev.Type == "state_changed" && ev.State != nil {
		node.info.Model = ev.State.Model
		if node.mapper != nil {
			node.mapper.model = ev.State.Model
		}
		return nil
	}
	if ev.Type == "accounting" || ev.Type == "warning" {
		return nil
	}
	if ev.Type == "history_reset" {
		delete(b.histories, node.uri)
		out = append(out, ahptypes.StateAction{Value: &ahptypes.ChatTruncatedAction{Type: ahptypes.ActionTypeChatTruncated}})
		if node.mapper != nil {
			out = append(out, node.mapper.finish()...)
			node.mapper = nil
		}
		return out
	}
	if ev.Type == "done" {
		if node.mapper != nil {
			out = append(out, node.mapper.finish()...)
			node.mapper = nil
		}
		return out
	}
	if node.mapper == nil {
		switch ev.Type {
		case "text_delta", "reasoning_delta", "tool_call", "tool_result":
			start(ahptypes.Message{Text: "Restored subagent activity", Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}}, node.info.RunID)
		default:
			return nil
		}
	}
	return append(out, node.mapper.handle(ev)...)
}
func (b *Bridge) publishChildSummary(s *session, node *childView) {
	chat := b.host.ChatLocked(node.uri)
	if chat == nil {
		return
	}
	summary := chatSummaryOf(chat)
	for _, old := range b.host.SessionLocked(s.uri).Chats {
		if old.Resource == node.uri && reflect.DeepEqual(old, summary) {
			return
		}
	}
	b.host.DispatchLocked(s.uri, act(&ahptypes.SessionChatAddedAction{Summary: summary}))
}
func childStatus(chat *ahptypes.ChatState) string {
	if chat.Activity != nil {
		return *chat.Activity
	}
	if chat.Status.Has(ahptypes.SessionStatusInProgress) {
		return "Working"
	}
	if chat.Status.Has(ahptypes.SessionStatusError) {
		return "Failed"
	}
	return "Completed"
}
func (b *Bridge) linkChildLocked(s *session, node *childView) {
	parent, mapper := b.parentChat(s, node.info.ParentID)
	chat := b.host.ChatLocked(parent)
	worker := b.host.ChatLocked(node.uri)
	card := spawningCard(chat, mapper, node.info.ParentRunID, node.info.ParentCallID)
	if card == nil || worker == nil {
		return
	}
	status := childStatus(worker)
	meta := childLinkMeta(node.uri, node.info.Title, status)
	// Running cards update through protocol actions, retaining content and
	// execution ownership. Finished cards are updated by a replacement snapshot.
	if mapper != nil && chat.ActiveTurn != nil && mapper.runID == node.info.ParentRunID {
		if t := mapper.tools[node.info.ParentCallID]; t != nil && !t.done {
			for _, a := range mapper.handle(zotrpc.Event{Type: "tool_link", ID: node.info.ParentCallID, Text: node.info.Title + ": " + status, ToolMeta: meta}) {
				b.host.DispatchLocked(parent, a)
			}
			return
		}
	}
	switch t := card.ToolCall.Value.(type) {
	case *ahptypes.ToolCallCompletedState:
		next, changed := mergeToolMeta(t.Meta, meta)
		if !changed {
			return
		}
		t.Meta = next
		linked := false
		for _, c := range t.Content {
			if ref, ok := c.Value.(*ahptypes.ToolResultSubagentContent); ok {
				if ref.Resource != node.uri {
					return
				}
				linked = true
			}
		}
		if !linked {
			t.Content = append(t.Content, ahptypes.ToolResultContent{Value: &ahptypes.ToolResultSubagentContent{Type: ahptypes.ToolResultContentTypeSubagent, Resource: node.uri, Title: node.info.Title, AgentName: linkString("zot")}})
		}
		b.host.PublishChatSnapshotLocked(parent, chat)
	}
}
