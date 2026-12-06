package bridge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type historySource interface {
	agentClient
	OlderHistory(context.Context, string, uint64, uint64) (zotcontinuous.Snapshot, error)
	RestoreHistoryChildren(zotcontinuous.Snapshot)
}
type historyState struct {
	session       *session
	client        historySource
	cid           string
	before, floor uint64
	generation    int
	cursor        string
	used          map[string]bool
	busy          bool
}

func historyToken() string {
	var data [16]byte
	rand.Read(data[:])
	return "history-" + hex.EncodeToString(data[:])
}
func (b *Bridge) setHistoryWindowLocked(s *session, chat *ahptypes.ChatState, cid string, before, floor uint64, more bool) {
	delete(b.histories, chat.Resource)
	chat.TurnsNextCursor = nil
	if !more || before <= 1 || floor == 0 {
		return
	}
	c, ok := s.zot.(historySource)
	if !ok {
		return
	}
	state := &historyState{session: s, client: c, cid: cid, before: before, floor: floor, generation: s.gen, cursor: historyToken(), used: map[string]bool{}}
	b.histories[chat.Resource] = state
	token := state.cursor
	chat.TurnsNextCursor = &token
}
func (b *Bridge) clearHistoryLocked(uri ahphost.URI) {
	delete(b.histories, uri)
	b.host.DispatchLocked(uri, ahptypes.StateAction{Value: &ahptypes.ChatTruncatedAction{Type: ahptypes.ActionTypeChatTruncated}})
	b.host.DispatchLocked(uri, ahptypes.StateAction{Value: &ahptypes.ChatActivityChangedAction{Type: ahptypes.ActionTypeChatActivityChanged}})
}

// Recover completed turns into a temporary reducer state, never by dispatching
// historical turnStarted actions into the live chat or admitting model work.
func (b *Bridge) historicalTurnsLocked(s *session, cid string, child bool, page zotcontinuous.Snapshot) ([]ahptypes.Turn, error) {
	chat := &ahptypes.ChatState{Turns: []ahptypes.Turn{}}
	var mapper *turnMapper
	for _, ev := range zotcontinuous.ProjectHistory(page) {
		switch ev.Type {
		case "user_message":
			if mapper != nil {
				continue
			}
			message, err := messageFromEvent(ev)
			if err != nil || b.registerMessageResourcesLocked(ev) != nil {
				return nil, errAttachment
			}
			if ev.HistoryArchived {
				meta := make(map[string]json.RawMessage, len(message.Meta)+1)
				for k, v := range message.Meta {
					meta[k] = v
				}
				meta["zot.archivedHistory"], _ = json.Marshal(map[string]any{"archived": true, "readOnly": true, "resetSequence": ev.ArchiveReset})
				message.Meta = meta
			}
			id := ev.MessageTurnID
			if id == "" {
				sum := sha256.Sum256([]byte(cid + "\x00" + ev.ID))
				prefix := "remote-"
				if child {
					prefix = "child-turn-"
				}
				id = prefix + hex.EncodeToString(sum[:])
			}
			mapper = newTurnMapper(id, time.Now(), s.cwd, s.model)
			ahp.ApplyActionToChat(chat, act(&ahptypes.ChatTurnStartedAction{TurnId: id, StartedAt: now(), Message: message}))
		case "done":
			if mapper != nil {
				for _, a := range mapper.finish() {
					ahp.ApplyActionToChat(chat, a)
				}
				mapper = nil
			}
		default:
			if mapper != nil {
				for _, a := range mapper.handle(ev) {
					ahp.ApplyActionToChat(chat, a)
				}
			}
		}
	}
	if chat.ActiveTurn != nil {
		return nil, errors.New("older history page contains an incomplete turn")
	}
	return chat.Turns, nil
}
func (b *Bridge) FetchTurns(ctx context.Context, p ahptypes.FetchTurnsParams) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stop := context.AfterFunc(b.ctx, cancel)
	defer stop()
	var state *historyState
	var admission error
	already := false
	b.host.Do(func() {
		if b.host.ChatLocked(p.Channel) == nil {
			admission = ahphost.Errorf(ahptypes.ErrorCodeNotFound, "Chat not found")
			return
		}
		state = b.histories[p.Channel]
		if state == nil {
			if p.Cursor != nil {
				admission = ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "Unrecognized history cursor")
			}
			already = true
			return
		}
		if p.Cursor != nil && *p.Cursor != state.cursor {
			if state.used[*p.Cursor] {
				already = true
				return
			}
			admission = ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "Unrecognized history cursor for this chat")
			return
		}
		if state.cursor == "" {
			already = true
			return
		}
		if state.busy {
			admission = ahphost.Errorf(ahptypes.ErrorCodeInvalidRequest, "History page fetch is already in progress")
			return
		}
		if b.closing || state.session.disposed || state.session.gen != state.generation || state.session.zot != state.client {
			admission = ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "History source changed; resubscribe to the chat")
			return
		}
		state.busy = true
	})
	if admission != nil {
		return admission
	}
	if already {
		return nil
	}
	defer b.host.Do(func() { state.busy = false })
	page, err := state.client.OlderHistory(ctx, state.cid, state.before, state.floor)
	if err != nil {
		if errors.Is(err, zotcontinuous.ErrHistoryChanged) {
			return ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "History reset boundary changed; resubscribe to the chat")
		}
		return ahphost.Errorf(ahptypes.ErrorCodeInternalError, "Could not recover older history")
	}
	var publication error
	b.host.Do(func() {
		if b.histories[p.Channel] != state || b.closing || state.session.disposed || state.session.gen != state.generation || state.session.zot != state.client {
			publication = ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "History source changed during fetch")
			return
		}
		child := p.Channel != state.session.chat
		if child {
			node := state.session.children[state.cid]
			owner := page.Conversation.Owner
			if node == nil || owner == nil || owner.ConversationID != node.info.ParentID || owner.ID != "call/"+node.info.ParentRunID+"/"+node.info.ParentCallID {
				publication = ahphost.Errorf(ahptypes.ErrorCodePermissionDenied, "Child history ownership changed")
				return
			}
		}
		turns, err := b.historicalTurnsLocked(state.session, state.cid, child, page)
		if err != nil {
			publication = ahphost.Errorf(ahptypes.ErrorCodeInternalError, "Could not project older history")
			return
		}
		old := state.cursor
		state.used[old] = true
		state.before = page.HistoryBefore
		var next *string
		if page.More {
			state.cursor = historyToken()
			value := state.cursor
			next = &value
		} else {
			state.cursor = ""
		}
		b.host.DispatchLocked(p.Channel, ahptypes.StateAction{Value: &ahptypes.ChatTurnsLoadedAction{Type: ahptypes.ActionTypeChatTurnsLoaded, Turns: turns, TurnsNextCursor: next}})
		// Finished cursors stay recognized for idempotent repeated requests.
		if len(state.used) > 256 {
			state.used = map[string]bool{old: true}
		}
	})
	if publication == nil {
		state.client.RestoreHistoryChildren(page)
	}
	return publication
}
