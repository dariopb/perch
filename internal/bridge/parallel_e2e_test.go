package bridge_test

import (
	"path/filepath"
	"testing"

	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

func TestManagedSchedulingDefaultsAndOptOut(t *testing.T) {
	for _, sequential := range []bool{false, true} {
		t.Run(map[bool]string{false: "parallel-default", true: "sequential-opt-out"}[sequential], func(t *testing.T) {
			e, commands := continuousEnv(t, bridge.Options{SequentialTools: sequential})
			c := e.connect("policy", true)
			c.newSession("policy", e.workdir)
			endpoint, conversation := attachment(t, commands)
			view, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Endpoint: endpoint, Conversation: conversation})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(view.Close)
			config := view.Initial().Conversation.Config.All
			parallel, _ := config["parallel_tools"].(bool)
			if parallel == sequential {
				t.Fatalf("wrong scheduling config: %+v", config)
			}
			if config["instructions"] != "keep me" || config["provider"] != "fakeprov" || config["model"] != "fake-large" {
				t.Fatalf("policy replaced unrelated config: %+v", config)
			}
		})
	}
}
func TestIdleStoredConversationUpgradesPolicyWithoutLosingHistory(t *testing.T) {
	store := filepath.Join(t.TempDir(), "store")
	sequential := false
	parallel := true
	opts := zotcontinuous.Options{Store: store, Workspace: "policy", ParallelTools: &sequential, Zot: zotrpc.Options{Binary: fakeZot, CWD: t.TempDir()}}
	before, err := zotcontinuous.Open(ctxT(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := before.Prompt(ctxT(), "saved conversation", nil); err != nil {
		before.Close()
		t.Fatal(err)
	}
	waitContinuousDone(t, before)
	conversation := before.ConversationID()
	before.Close()
	opts.Conversation = conversation
	opts.ParallelTools = &parallel
	after, err := zotcontinuous.Open(ctxT(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(after.Close)
	config := after.Initial().Conversation.Config.All
	if config["parallel_tools"] != true || config["instructions"] != "keep me" || len(after.Initial().Entries) == 0 {
		t.Fatalf("restoration %+v", after.Initial())
	}
	// Ordinary attachment does not override an explicitly configured policy.
	view, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Endpoint: after.Endpoint(), Conversation: conversation})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.Close)
	if view.Initial().Conversation.Config.All["parallel_tools"] != true {
		t.Fatal("external view reconfigured scheduling")
	}
}
func TestExternalBridgePreservesSequentialHostPolicy(t *testing.T) {
	work := t.TempDir()
	owner, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Zot: zotrpc.Options{Binary: fakeZot, CWD: work}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.Close)
	e, _ := continuousEnv(t, bridge.Options{Endpoint: owner.Endpoint(), Conversation: owner.ConversationID(), DefaultCWD: work})
	c := e.connect("external-policy", true)
	c.newSession("external-policy", work)
	view, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Endpoint: owner.Endpoint(), Conversation: owner.ConversationID()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.Close)
	if parallel, _ := view.Initial().Conversation.Config.All["parallel_tools"].(bool); parallel {
		t.Fatal("bridge changed external scheduling")
	}
}
