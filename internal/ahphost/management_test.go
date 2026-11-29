package ahphost

import "testing"

func TestConnectionCountLocked(t *testing.T) {
	h := New(Options{}, nil)
	session, chat, changeset := SessionURI("one"), ChatURI("one"), ChangesetURI("one")
	live := &Conn{closed: make(chan struct{}), subs: map[URI]struct{}{session: {}, chat: {}, changeset: {}}}
	other := &Conn{closed: make(chan struct{}), subs: map[URI]struct{}{ChatURI("other"): {}}}
	closed := &Conn{closed: make(chan struct{}), subs: map[URI]struct{}{session: {}}}
	close(closed.closed)
	h.conns[live], h.conns[other], h.conns[closed] = struct{}{}, struct{}{}, struct{}{}
	h.Do(func() {
		if got := h.ConnectionCountLocked(); got != 2 {
			t.Fatalf("all: %d", got)
		}
		if got := h.ConnectionCountLocked(session, chat, changeset); got != 1 {
			t.Fatalf("session: %d", got)
		}
		delete(live.subs, session)
		delete(live.subs, chat)
		delete(live.subs, changeset)
		if got := h.ConnectionCountLocked(session, chat, changeset); got != 0 {
			t.Fatalf("unsubscribed: %d", got)
		}
	})
}
