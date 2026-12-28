package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestFetchTurnsUsesAuthoritativeReducerAndPreservesActiveState(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one")
	cursor := "PRIVATE_CURSOR_SENTINEL"
	b.mu.Lock()
	b.chats["one"][testChatURI].Turns = []ahptypes.Turn{{Id: "recent", State: ahptypes.TurnStateComplete}}
	b.chats["one"][testChatURI].TurnsNextCursor = &cursor
	b.chats["one"][testChatURI].ActiveTurn = &ahptypes.ActiveTurn{Id: "active"}
	b.mu.Unlock()
	reads := 0
	b.requestHook = func(_ context.Context, host, method string, params, out any) error {
		p, ok := params.(*ahptypes.FetchTurnsParams)
		if !ok || host != "one" || method != "fetchTurns" || p.Channel != testChatURI || p.Cursor == nil || *p.Cursor != cursor {
			t.Fatal("wrong history request")
		}
		reads++
		b.mu.Lock()
		state := b.chats["one"][testChatURI]
		ahp.ApplyActionToChat(state, ahptypes.StateAction{Value: &ahptypes.ChatTurnsLoadedAction{Type: ahptypes.ActionTypeChatTurnsLoaded, Turns: []ahptypes.Turn{{Id: "older", State: ahptypes.TurnStateComplete, Message: ahptypes.Message{Attachments: []ahptypes.MessageAttachment{{Value: &ahptypes.MessageEmbeddedResourceAttachment{Type: ahptypes.MessageAttachmentKindEmbeddedResource, Label: "old.txt", ContentType: "text/plain", Data: "b2xk"}}}}}, {Id: "recent", State: ahptypes.TurnStateComplete}}}})
		raw, _ := json.Marshal(state)
		b.mu.Unlock()
		b.emit("one", Update{Kind: "chat", URI: testChatURI, Generation: 1, Revision: uint64(reads + 1), State: raw})
		return nil
	}
	for i := 0; i < 2; i++ {
		page, err := s.FetchTurns(context.Background(), "one", model.Handle(testSessionURI), model.Handle(testChatURI), cursor)
		if err != nil || len(page.Turns) != 2 || page.Turns[0].Id != "older" || page.Turns[1].Id != "recent" || page.TurnsNextCursor != nil || page.ActiveTurn == nil || page.ActiveTurn.Id != "active" || len(page.Turns[0].Message.Attachments) != 1 {
			t.Fatal("page ordering/deduplication/active state/attachments lost")
		}
	}
	if reads != 2 || len(b.matching("Dispatch")) != 0 {
		t.Fatal("history fetch replayed model actions")
	}
}

func TestFetchTurnsAllowsReadOnlyChildAndRejectsWrongScopes(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one")
	cursor := "child-page"
	child := "ahp-chat:/history-child"
	readOnly := ahptypes.ChatInteractivityReadOnly
	var root ahptypes.ChatState
	if err := json.Unmarshal([]byte(`{"resource":"`+testChatURI+`","turns":[{"id":"parent","responseParts":[{"kind":"toolCall","toolCall":{"status":"completed","toolCallId":"spawn","content":[{"type":"subagent","resource":"`+child+`"}]}}]}]}`), &root); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	b.chats["one"][testChatURI] = &root
	b.chats["one"][child] = &ahptypes.ChatState{Resource: child, Interactivity: &readOnly, TurnsNextCursor: &cursor}
	b.mu.Unlock()
	if _, err := s.Chat(context.Background(), "one", model.Handle(testSessionURI), model.Handle(testChatURI)); err != nil {
		t.Fatal(err)
	}
	reads := 0
	b.requestHook = func(_ context.Context, _, method string, params, out any) error {
		p := params.(*ahptypes.FetchTurnsParams)
		if method != "fetchTurns" || p.Channel != child {
			t.Fatal("child history sent to wrong channel")
		}
		reads++
		b.mu.Lock()
		state := b.chats["one"][child]
		state.Turns = []ahptypes.Turn{{Id: "old-child", State: ahptypes.TurnStateComplete}}
		state.TurnsNextCursor = nil
		b.mu.Unlock()
		return nil
	}
	page, err := s.FetchTurns(context.Background(), "one", model.Handle(testSessionURI), model.Handle(child), cursor)
	if err != nil || len(page.Turns) != 1 || page.Turns[0].Id != "old-child" {
		t.Fatal("read-only child history unavailable")
	}
	for _, bad := range []string{"", string(make([]byte, 4097))} {
		if _, err := s.FetchTurns(context.Background(), "one", model.Handle(testSessionURI), model.Handle(child), bad); err == nil {
			t.Fatal("invalid cursor accepted")
		}
	}
	if _, err := s.FetchTurns(context.Background(), "one", model.Handle(testSessionURI), model.Handle("ahp-chat:/foreign"), cursor); err == nil {
		t.Fatal("foreign child accepted")
	}
	if reads != 1 {
		t.Fatal("invalid input caused history RPC")
	}
}

func TestFetchTurnsWaitsForReducerAndTimesOutWithoutInventingPages(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one")
	cursor := "unchanged"
	b.mu.Lock()
	b.chats["one"][testChatURI].TurnsNextCursor = &cursor
	b.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := s.FetchTurns(ctx, "one", model.Handle(testSessionURI), model.Handle(testChatURI), cursor)
	if model.ErrorCode(err) != "timeout" {
		t.Fatal("empty RPC reply was treated as an authoritative history page")
	}
}
