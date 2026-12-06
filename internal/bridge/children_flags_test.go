package bridge

import (
	"testing"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestChildReadFlagsStayInCatalogAndSurviveResnapshot(t *testing.T) {
	b, s := childFixture(t)
	b.host.Do(func() {
		b.onEventLocked(s, zotrpc.Event{Type: "child_chat", Child: childInfo()})
		child := s.children["child"]
		action := ahptypes.StateAction{Value: &ahptypes.ChatIsReadChangedAction{Type: ahptypes.ActionTypeChatIsReadChanged, IsRead: true}}
		if reason := b.ValidateClientAction(child.uri, action, "observer"); reason != "" {
			t.Fatal(reason)
		}
		b.host.DispatchLocked(child.uri, action)
		b.AfterClientAction(child.uri, action, "observer")
		matched := false
		for _, summary := range b.host.SessionLocked(s.uri).Chats {
			if summary.Resource == child.uri {
				matched = summary.Status.Has(ahptypes.SessionStatusIsRead)
			}
		}
		if !matched {
			t.Fatal("child read state omitted from session catalog")
		}
		b.onEventLocked(s, zotrpc.Event{Type: "child_chat", Child: childInfo()})
		if !b.host.ChatLocked(child.uri).Status.Has(ahptypes.SessionStatusIsRead) {
			t.Fatal("resnapshot lost child read flag")
		}
	})
}
