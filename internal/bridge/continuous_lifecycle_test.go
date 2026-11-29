package bridge_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestContinuousCancelAndManagedRecovery(t *testing.T) {
	e, commands := continuousEnv(t, bridge.Options{})
	c := e.connect("continuous-cancel", true)
	_, chat, sub, mirror := c.newSession("cancel", e.workdir)
	endpoint, _ := attachment(t, commands)
	csSub, state := subscribeChangeset(t, c, "cancel")
	startTurn(t, c, chat, "slow", "be slow", nil)
	waitAction(t, sub, isType[*ahptypes.ChatDeltaAction], mirror)
	cancel := &ahptypes.ChatTurnCancelledAction{Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: "slow"}
	if _, err := c.Dispatch(ctxT(), chat, ahptypes.StateAction{Value: cancel}); err != nil {
		t.Fatal(err)
	}
	waitAction(t, sub, turnEnded, mirror)
	// This waits for remote abort settlement and scanning before admission.
	startTurn(t, c, chat, "after-cancel", "hello", nil)
	end := waitAction(t, sub, func(e ahptypes.ActionEnvelope) bool { return turnEnded(e) && endedTurnID(e) == "after-cancel" }, mirror)
	if !isType[*ahptypes.ChatTurnCompleteAction](end) {
		t.Fatalf("cancel continuation: %+v", end)
	}
	waitChangeset(t, csSub, state, changesetReady)
	startTurn(t, c, chat, "crash", "crash", nil)
	end = waitAction(t, sub, turnEnded, mirror)
	if !isType[*ahptypes.ChatErrorAction](end) {
		t.Fatalf("crash not surfaced: %+v", end)
	}
	waitChangeset(t, csSub, state, changesetReady)
	startTurn(t, c, chat, "after-crash", "hello", nil)
	end = waitAction(t, sub, turnEnded, mirror)
	if !isType[*ahptypes.ChatTurnCompleteAction](end) {
		t.Fatalf("managed recovery: %+v", end)
	}
	replacement, _ := attachment(t, commands)
	if replacement == endpoint {
		t.Fatal("managed crash reused a dead host")
	}
	if _, err := os.Stat(filepath.Dir(endpoint)); !os.IsNotExist(err) {
		t.Fatal("crashed managed store not removed")
	}
	assertConverged(t, c, chat, mirror)
}

func TestExternalAuthenticationFailureNeverStopsHost(t *testing.T) {
	const secret = "synthetic-external-secret"
	owner, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Token: secret, Zot: zotrpc.Options{Binary: fakeZot, CWD: t.TempDir(), Env: []string{"FAKECONT_TOKEN=" + secret}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { owner.Close(); <-owner.Done() })
	if _, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Endpoint: owner.Endpoint(), Conversation: owner.ConversationID(), Token: "incorrect"}); err == nil {
		t.Fatal("wrong token accepted")
	}
	if _, err := owner.GetState(ctxT()); err != nil {
		t.Fatal("failed attachment stopped host")
	}
	client, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Endpoint: owner.Endpoint(), Conversation: owner.ConversationID(), Token: secret})
	if err != nil {
		t.Fatal(err)
	}
	client.Close()
	<-client.Done()
	if err := owner.Prompt(ctxT(), "still running", nil); err != nil {
		t.Fatal(err)
	}
	waitContinuousDone(t, owner)
}
