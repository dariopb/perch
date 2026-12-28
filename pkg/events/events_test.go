package events

import (
	"encoding/json"
	"sync"
	"testing"
)

func TestResetReplayAndIsolation(t *testing.T) {
	h := New(2)
	defer h.Close()
	s := h.Subscribe("", nil, json.RawMessage(`{"snapshot":true}`))
	if len(s.Initial) != 1 || s.Initial[0].Kind != "reset" {
		t.Fatal("missing initial reset")
	}
	cursor := s.Initial[0].ID
	raw := json.RawMessage(`{"value":1}`)
	h.Publish(Event{Kind: "chat.updated", HostID: "a", Data: raw})
	raw[0] = '!'
	first := <-s.C
	if first.Data[0] != '{' {
		t.Fatal("publisher mutated delivery")
	}
	first.Data[0] = '!'
	replay := h.Subscribe(cursor, nil, nil)
	defer replay.Close()
	if len(replay.Initial) != 1 || replay.Initial[0].Data[0] != '{' {
		t.Fatal("delivery mutated replay")
	}
	h.Publish(Event{HostID: "b", Data: json.RawMessage(`{}`)})
	h.Publish(Event{HostID: "a", Data: json.RawMessage(`{}`)})
	expired := h.Subscribe(cursor, nil, json.RawMessage(`[]`))
	defer expired.Close()
	if len(expired.Initial) != 1 || expired.Initial[0].Kind != "reset" {
		t.Fatal("expired cursor did not reset")
	}
	s.Close()
	s.Close()
}

func TestFilteringCannotMutateOrLeak(t *testing.T) {
	h := New(8)
	defer h.Close()
	initial := h.Subscribe("", nil, nil)
	cursor := initial.Initial[0].ID
	initial.Close()
	filter := func(e Event) bool {
		if len(e.Data) > 0 {
			e.Data[0] = '!'
		}
		return e.HostID == "a" && e.Principal == "alice"
	}
	s := h.Subscribe(cursor, filter, nil)
	defer s.Close()
	h.Publish(Event{HostID: "a", Principal: "bob", Data: json.RawMessage(`{}`)})
	h.Publish(Event{HostID: "a", Principal: "alice", Data: json.RawMessage(`{}`)})
	got := <-s.C
	if got.Principal != "alice" || got.Data[0] != '{' {
		t.Fatal("filter leaked or mutated payload")
	}
	replay := h.Subscribe(cursor, filter, nil)
	defer replay.Close()
	if len(replay.Initial) != 1 || replay.Initial[0].Principal != "alice" || replay.Initial[0].Data[0] != '{' {
		t.Fatal("replay is not scoped and immutable")
	}
}

func TestSlowConsumerDisconnectAndShutdown(t *testing.T) {
	h := New(256)
	s := h.Subscribe("", nil, nil)
	for i := 0; i < 65; i++ {
		h.Publish(Event{Data: json.RawMessage(`{}`)})
	}
	count := 0
	for range s.C {
		count++
	}
	if count != 64 {
		t.Fatalf("expected overflow disconnect after 64 buffered events, got %d", count)
	}
	s.Close()
	h.Close()
	h.Close()
	closed := h.Subscribe("", nil, nil)
	if _, ok := <-closed.C; ok {
		t.Fatal("closed hub accepted subscriber")
	}
	closed.Close()
}

func TestConcurrentPublishSubscribeClose(t *testing.T) {
	h := New(4)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := h.Subscribe("", nil, nil)
			h.Publish(Event{Data: json.RawMessage(`{}`)})
			s.Close()
		}()
	}
	wg.Wait()
	h.Close()
}
