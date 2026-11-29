package bridge

import (
	"testing"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestCancelTurnDeferredByChangesetScan(t *testing.T) {
	h := ahphost.New(ahphost.Options{}, nil)
	b := New(h, Options{})
	s := &session{uri: ahphost.SessionURI("deferred"), chat: ahphost.ChatURI("deferred"),
		refreshing: true, zot: &zotrpc.Client{}, cmds: make(chan func(), 10)}
	h.Do(func() {
		h.CreateSessionLocked(s.uri, &ahptypes.SessionState{Title: "already named"})
		h.CreateChatLocked(s.chat, &ahptypes.ChatState{})
		b.beginTurnLocked(s, "t1", ahptypes.Message{Text: "hi"})
		if len(s.deferred) != 1 || len(s.cmds) != 0 {
			t.Fatal("prompt was not deferred")
		}
		b.cancelTurnLocked(s)
		if s.draining || len(s.cmds) != 0 || len(s.deferred) != 0 || s.mapper != nil {
			t.Fatal("cancel tried to abort an unsent prompt")
		}
		s.refreshing = false
		b.afterTurnLocked(s)
		if len(s.cmds) != 0 {
			t.Fatal("cancelled deferred prompt was sent after scan")
		}
	})
}
