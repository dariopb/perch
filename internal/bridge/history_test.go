package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type pagingAgent struct {
	agentClient
	older func(context.Context, string, uint64, uint64) (zotcontinuous.Snapshot, error)
}

func (a *pagingAgent) OlderHistory(ctx context.Context, cid string, before, floor uint64) (zotcontinuous.Snapshot, error) {
	return a.older(ctx, cid, before, floor)
}
func (a *pagingAgent) RestoreHistoryChildren(zotcontinuous.Snapshot) {}
func (a *pagingAgent) Done() <-chan struct{}                         { return nil }
func pagingPage(cid string) zotcontinuous.Snapshot {
	return zotcontinuous.Snapshot{Conversation: zotcontinuous.Conversation{ID: cid}, HistoryBefore: 1, HistoryFloor: 1, Entries: []zotcontinuous.Entry{{ID: "older-user", ConversationID: cid, Type: "user", Content: "older message"}, {ID: "older-answer", ConversationID: cid, Type: "assistant", Message: json.RawMessage(`{"content":[{"text":"older answer"}]}`)}}}
}
func TestFetchOlderHistoryPreservesActiveTurnAndDoesNotHoldHostLock(t *testing.T) {
	b, s := childFixture(t)
	started, release := make(chan struct{}), make(chan struct{})
	agent := &pagingAgent{older: func(ctx context.Context, cid string, before, floor uint64) (zotcontinuous.Snapshot, error) {
		close(started)
		select {
		case <-release:
			return pagingPage(cid), nil
		case <-ctx.Done():
			return zotcontinuous.Snapshot{}, ctx.Err()
		}
	}}
	var cursor string
	var active *ahptypes.ActiveTurn
	b.host.Do(func() {
		s.zot = agent
		chat := b.host.ChatLocked(s.chat)
		active = chat.ActiveTurn
		b.setHistoryWindowLocked(s, chat, s.conversation, 3, 1, true)
		cursor = *chat.TurnsNextCursor
	})
	done := make(chan error, 1)
	go func() {
		done <- b.FetchTurns(context.Background(), ahptypes.FetchTurnsParams{Channel: s.chat, Cursor: &cursor})
	}()
	<-started
	responsive := make(chan struct{})
	go func() { b.ManagementSession("session"); close(responsive) }()
	select {
	case <-responsive:
	case <-time.After(time.Second):
		t.Fatal("older read held host lock")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	b.host.Do(func() {
		chat := b.host.ChatLocked(s.chat)
		if chat.ActiveTurn != active || len(chat.Turns) != 1 || chat.TurnsNextCursor != nil {
			t.Fatal("page fetch ended active work or failed to prepend")
		}
	})
	if err := b.FetchTurns(context.Background(), ahptypes.FetchTurnsParams{Channel: s.chat, Cursor: &cursor}); err != nil {
		t.Fatal("repeated recognized cursor not idempotent")
	}
	bad := "forged"
	err := b.FetchTurns(context.Background(), ahptypes.FetchTurnsParams{Channel: s.chat, Cursor: &bad})
	var protocol *ahphost.ProtocolError
	if !errors.As(err, &protocol) || protocol.Code != ahptypes.ErrorCodeInvalidParams {
		t.Fatalf("unrecognized cursor: %v", err)
	}
}
func TestHistoryCursorsAreChatScopedAndResetInvalidatesInFlightPublication(t *testing.T) {
	b, s := childFixture(t)
	started, release := make(chan struct{}), make(chan struct{})
	agent := &pagingAgent{older: func(context.Context, string, uint64, uint64) (zotcontinuous.Snapshot, error) {
		close(started)
		<-release
		return pagingPage(s.conversation), nil
	}}
	var cursor string
	b.host.Do(func() {
		s.zot = agent
		b.setHistoryWindowLocked(s, b.host.ChatLocked(s.chat), s.conversation, 3, 1, true)
		cursor = *b.host.ChatLocked(s.chat).TurnsNextCursor
		b.host.CreateChatLocked(ahphost.ChatURI("other"), &ahptypes.ChatState{})
	})
	if err := b.FetchTurns(context.Background(), ahptypes.FetchTurnsParams{Channel: ahphost.ChatURI("other"), Cursor: &cursor}); err == nil {
		t.Fatal("cursor accepted on another chat")
	}
	done := make(chan error, 1)
	go func() {
		done <- b.FetchTurns(context.Background(), ahptypes.FetchTurnsParams{Channel: s.chat, Cursor: &cursor})
	}()
	<-started
	b.host.Do(func() { b.clearHistoryLocked(s.chat) })
	close(release)
	if err := <-done; err == nil {
		t.Fatal("reset allowed old page publication")
	}
	b.host.Do(func() {
		if len(b.host.ChatLocked(s.chat).Turns) != 0 {
			t.Fatal("reset history resurrected")
		}
	})
}
func TestChildOlderHistoryKeepsReadOnlyStateAndVerifiesOwnership(t *testing.T) {
	b, s := childFixture(t)
	b.host.Do(func() { b.onChildChatLocked(s, childInfo()) })
	child := s.children["child"]
	page := pagingPage("child")
	if err := json.Unmarshal([]byte(`{"id":"child","owner":{"conversation_id":"root","id":"call/run/parent-call"}}`), &page.Conversation); err != nil {
		t.Fatal(err)
	}
	agent := &pagingAgent{older: func(context.Context, string, uint64, uint64) (zotcontinuous.Snapshot, error) { return page, nil }}
	var cursor string
	b.host.Do(func() {
		s.zot = agent
		b.setHistoryWindowLocked(s, b.host.ChatLocked(child.uri), "child", 3, 1, true)
		cursor = *b.host.ChatLocked(child.uri).TurnsNextCursor
	})
	if err := b.FetchTurns(context.Background(), ahptypes.FetchTurnsParams{Channel: child.uri, Cursor: &cursor}); err != nil {
		t.Fatal(err)
	}
	b.host.Do(func() {
		chat := b.host.ChatLocked(child.uri)
		if chat.Interactivity == nil || *chat.Interactivity != ahptypes.ChatInteractivityReadOnly || len(chat.Turns) != 1 {
			t.Fatal("child page corrupted read-only chat")
		}
	})
	// Same conversation ID does not authorize a changed parent call owner.
	page.Conversation.Owner.ID = "call/foreign/other"
	b.host.Do(func() {
		b.setHistoryWindowLocked(s, b.host.ChatLocked(child.uri), "child", 3, 1, true)
		cursor = *b.host.ChatLocked(child.uri).TurnsNextCursor
	})
	if err := b.FetchTurns(context.Background(), ahptypes.FetchTurnsParams{Channel: child.uri, Cursor: &cursor}); err == nil {
		t.Fatal("changed child owner exposed older data")
	}
}
