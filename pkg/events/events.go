// Package events provides bounded revision streams independent of HTTP.
package events

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/dariopb/perch/pkg/model"
)

type Event struct {
	ID        string          `json:"id"`
	Kind      string          `json:"kind"`
	HostID    string          `json:"hostId,omitempty"`
	Resource  string          `json:"resource,omitempty"`
	Principal string          `json:"-"`
	Data      json.RawMessage `json:"data"`
}

type Filter func(Event) bool

type Hub struct {
	mu       sync.Mutex
	epoch    string
	seq      uint64
	ring     []Event
	capacity int
	subs     map[*Subscription]Filter
	closed   bool
}

type Subscription struct {
	Initial []Event
	C       <-chan Event
	ch      chan Event
	hub     *Hub
	once    sync.Once
}

func New(capacity int) *Hub {
	if capacity < 1 {
		capacity = 256
	}
	return &Hub{epoch: model.NewID(), capacity: capacity, subs: make(map[*Subscription]Filter)}
}

func copyEvent(e Event) Event {
	e.Data = append(json.RawMessage(nil), e.Data...)
	return e
}

// Publish disconnects slow consumers rather than silently losing continuity.
// Filters run under the delivery lock and must be prompt and non-reentrant.
func (h *Hub) Publish(e Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.seq++
	e.ID = fmt.Sprintf("%s:%d", h.epoch, h.seq)
	e = copyEvent(e)
	h.ring = append(h.ring, e)
	if len(h.ring) > h.capacity {
		h.ring = h.ring[len(h.ring)-h.capacity:]
	}
	for s, f := range h.subs {
		if f != nil && !f(copyEvent(e)) {
			continue
		}
		select {
		case s.ch <- copyEvent(e):
		default:
			close(s.ch)
			delete(h.subs, s)
		}
	}
}

// Subscribe installs delivery atomically with cursor selection. The caller may
// serialize a reset snapshot under its own commit lock before invoking this.
func (h *Hub) Subscribe(cursor string, f Filter, reset json.RawMessage) *Subscription {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch := make(chan Event, 64)
	s := &Subscription{C: ch, ch: ch, hub: h}
	if h.closed {
		close(ch)
		return s
	}
	found := false
	start := 0
	current := fmt.Sprintf("%s:%d", h.epoch, h.seq)
	epoch, sequence, ok := strings.Cut(cursor, ":")
	if n, err := strconv.ParseUint(sequence, 10, 64); ok && err == nil && epoch == h.epoch && cursor == fmt.Sprintf("%s:%d", epoch, n) && n <= h.seq && n >= h.seq-uint64(len(h.ring)) {
		// The cursor immediately before the oldest retained event is valid,
		// including the initial epoch:0 boundary. It need not itself be retained.
		found = true
		start = len(h.ring) - int(h.seq-n)
	}
	if !found {
		s.Initial = []Event{{ID: current, Kind: "reset", Data: append(json.RawMessage(nil), reset...)}}
	} else {
		for _, e := range h.ring[start:] {
			if f == nil || f(copyEvent(e)) {
				s.Initial = append(s.Initial, copyEvent(e))
			}
		}
	}
	h.subs[s] = f
	return s
}

func (s *Subscription) Close() {
	s.once.Do(func() {
		s.hub.mu.Lock()
		defer s.hub.mu.Unlock()
		if _, ok := s.hub.subs[s]; ok {
			delete(s.hub.subs, s)
			close(s.ch)
		}
	})
}

func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for s := range h.subs {
		close(s.ch)
		delete(h.subs, s)
	}
}
