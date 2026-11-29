package bridge_test

import (
	"testing"

	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

func TestManagementStopExternalOnlyDetaches(t *testing.T) {
	cwd := t.TempDir()
	owner, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Zot: zotrpc.Options{Binary: fakeZot, CWD: cwd}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { owner.Close(); <-owner.Done() })
	e, commands := continuousEnv(t, bridge.Options{DefaultCWD: cwd, Endpoint: owner.Endpoint(), Conversation: owner.ConversationID()})
	c := e.connect("management-external", true)
	c.newSession("external", cwd)
	attachment(t, commands)
	m, found := e.bridge.ManagementSession("external")
	if !found || m.Managed || !m.Connected || m.Endpoint != owner.Endpoint() || m.ConversationID != owner.ConversationID() {
		t.Fatalf("external snapshot: %+v, found %v", m, found)
	}
	if !e.bridge.StopManagementSession("external") {
		t.Fatal("stop failed")
	}
	if e.bridge.StopManagementSession("external") {
		t.Fatal("duplicate stop succeeded")
	}
	if _, found := e.bridge.ManagementSession("external"); found {
		t.Fatal("stopped session still exists")
	}
	if len(e.bridge.ManagementSessions()) != 0 {
		t.Fatal("catalogue not empty")
	}
	if err := owner.Prompt(ctxT(), "still running", nil); err != nil {
		t.Fatalf("management stop killed external host: %v", err)
	}
	waitContinuousDone(t, owner)
}
