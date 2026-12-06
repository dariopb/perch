package bridge_test

import (
	"testing"

	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

func TestSchedulingPolicyDefersUntilActiveTurnSettles(t *testing.T) {
	owner, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Zot: zotrpc.Options{Binary: fakeZot, CWD: t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.Close)
	if err := owner.Prompt(ctxT(), "slow turn", nil); err != nil {
		t.Fatal(err)
	}
	yes := true
	observer, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Endpoint: owner.Endpoint(), Conversation: owner.ConversationID(), ParallelTools: &yes})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(observer.Close)
	initial := observer.Initial()
	if initial.Chain == nil {
		t.Fatal("fixture turn settled before attachment")
	}
	if initial.Conversation.Config.All["parallel_tools"] == true {
		t.Fatal("changed policy during active work")
	}
	waitContinuousDone(t, observer)
	view, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Endpoint: owner.Endpoint(), Conversation: owner.ConversationID()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.Close)
	if view.Initial().Conversation.Config.All["parallel_tools"] != true {
		t.Fatal("deferred parallel policy not applied at settlement")
	}
}
func TestProbeDoesNotApplySchedulingPolicy(t *testing.T) {
	owner, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Zot: zotrpc.Options{Binary: fakeZot, CWD: t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.Close)
	yes := true
	if _, _, err := zotcontinuous.Probe(ctxT(), zotcontinuous.Options{Endpoint: owner.Endpoint(), Conversation: owner.ConversationID(), ParallelTools: &yes}); err != nil {
		t.Fatal(err)
	}
	view, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Endpoint: owner.Endpoint(), Conversation: owner.ConversationID()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.Close)
	if view.Initial().Conversation.Config.All["parallel_tools"] == true {
		t.Fatal("probe mutated external host")
	}
}
