package bridge_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/dariopb/zot-ahp/internal/management"
	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestConfigurationPUTChangesRunningSessionWithoutPromptAndPublishesAHP(t *testing.T) {
	e, commands := continuousEnv(t, bridge.Options{})
	c := e.connect("configure", true)
	sess, chat, _, _ := c.newSession("configure", e.workdir)
	endpoint, conversation := attachment(t, commands)
	snap, sub, err := c.Subscribe(ctxT(), sess)
	if err != nil {
		t.Fatal(err)
	}
	state := snap.Snapshot.State.Session
	api := httptest.NewServer(management.New(e.bridge, http.NotFoundHandler(), token))
	t.Cleanup(api.Close)
	update := func(method, id, body string, want int) bridge.ManagedSession {
		t.Helper()
		req, _ := http.NewRequest(method, api.URL+"/api/sessions/"+id+"/config", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := api.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("config status %d, want %d: %s", resp.StatusCode, want, raw)
		}
		var m bridge.ManagedSession
		if want == 200 {
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
		}
		return m
	}
	// An unsent draft must remain an unsent draft, not become the applied config.
	draft := &ahptypes.Message{Text: "unsent private draft", Model: &ahptypes.ModelSelection{Id: "draft-only"}}
	if _, err := c.Dispatch(ctxT(), chat, ahptypes.StateAction{Value: &ahptypes.ChatDraftChangedAction{Type: ahptypes.ActionTypeChatDraftChanged, Draft: draft}}); err != nil {
		t.Fatal(err)
	}
	m := update(http.MethodPut, "configure", `{"model":"fake-small","reasoning":"high"}`, 200)
	if m.Model == nil || m.Model.Id != "fake-small" || m.Reasoning != "high" {
		t.Fatalf("not authoritative %+v", m)
	}
	deadline := time.After(5 * time.Second)
	for {
		var meta zotModelState
		_ = json.Unmarshal(state.Meta["zot"], &meta)
		if meta.Model != nil && meta.Model.Id == "fake-small" && meta.Reasoning == "high" {
			break
		}
		select {
		case ev := <-sub.Events():
			if a, ok := ev.(ahp.SubscriptionEventAction); ok {
				ahp.ApplyActionToSession(state, a.Envelope.Action)
			}
		case <-deadline:
			t.Fatal("config update not published to AHP")
		}
	}
	update(http.MethodPatch, "configure", `{"reasoning":"off"}`, 200)
	view, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Endpoint: endpoint, Conversation: conversation})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.Close)
	config := view.Initial().Conversation.Config.All
	if config["model"] != "fake-small" || config["provider"] != "fakeprov" || config["reasoning"] != "" || config["instructions"] != "keep me" || config["parallel_tools"] != true {
		t.Fatalf("config merge %+v", config)
	}
	if len(view.Initial().Entries) != 0 {
		t.Fatal("configuration submitted a prompt")
	}
	ch, _, err := c.Subscribe(ctxT(), chat)
	if err != nil {
		t.Fatal(err)
	}
	if ch.Snapshot.State.Chat.ActiveTurn != nil || len(ch.Snapshot.State.Chat.Turns) != 0 || ch.Snapshot.State.Chat.Draft == nil || ch.Snapshot.State.Chat.Draft.Text != draft.Text {
		t.Fatal("configuration changed transcript or draft")
	}
	// Provider and model travel in one atomic configure request.
	m = update(http.MethodPut, "configure", `{"provider":"other-provider","model":"other-model","reasoning":"low"}`, 200)
	if m.Model == nil || m.Model.Id != "other-model" || m.Model.Vendor == nil || *m.Model.Vendor != "other-provider" {
		t.Fatalf("cross-provider config %+v", m)
	}
	update(http.MethodPut, "missing", `{"reasoning":"high"}`, 404)
	// The upstream snapshot also detects work admitted directly by another client.
	if err := view.Prompt(ctxT(), "slow", nil); err != nil {
		t.Fatal(err)
	}
	update(http.MethodPut, "configure", `{"reasoning":"high"}`, 409)
	waitContinuousDone(t, view)
}
func TestExternalManagementConfigurationChangesOnlySelectedConversation(t *testing.T) {
	work := t.TempDir()
	owner, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Zot: zotrpc.Options{Binary: fakeZot, CWD: work}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.Close)
	e, _ := continuousEnv(t, bridge.Options{Endpoint: owner.Endpoint(), Conversation: owner.ConversationID(), DefaultCWD: work})
	c := e.connect("external-config", true)
	c.newSession("external-config", e.workdir)
	level := "high"
	m, err := e.bridge.ConfigureManagementSession(ctxT(), "external-config", bridge.SessionConfig{Reasoning: &level})
	if err != nil || m.Reasoning != "high" || m.Managed {
		t.Fatalf("external configure %+v %v", m, err)
	}
	st, err := owner.GetState(ctxT())
	if err != nil || st.Reasoning != "high" {
		t.Fatalf("external host state %+v %v", st, err)
	}
}
