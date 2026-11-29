package bridge_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/dariopb/zot-ahp/internal/management"
	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type zotModelState struct {
	Model        *ahptypes.SessionModelInfo `json:"model"`
	Capabilities *bridge.ModelCapabilities  `json:"capabilities"`
	Reasoning    string                     `json:"reasoning"`
}

// Real HTTP requests, official AHP reducers and a second continuous client:
// no live zot, provider credentials or bridge restart required.
func TestContinuousModelManagementAPIAndAHP(t *testing.T) {
	e, commands := continuousEnv(t, bridge.Options{DefaultReasoning: "low"})
	c := e.connect("models", true)
	sess, chat, chatSub, chatState := c.newSession("models", e.workdir)
	endpoint, conversation := attachment(t, commands)
	tui, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Endpoint: endpoint, Conversation: conversation})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tui.Close)
	snap, sub, err := c.Subscribe(ctxT(), sess)
	if err != nil {
		t.Fatal(err)
	}
	state := snap.Snapshot.State.Session
	api := httptest.NewServer(management.New(e.bridge, http.NotFoundHandler(), token))
	t.Cleanup(api.Close)
	get := func(path string) []byte {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, api.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := api.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("API status=%d body=%s", resp.StatusCode, raw)
		}
		return raw
	}
	check := func(model, reason string, known bool, vision *bool) {
		t.Helper()
		var detail bridge.ManagedSession
		raw := get("/api/sessions/models")
		if err := json.Unmarshal(raw, &detail); err != nil {
			t.Fatal(err)
		}
		if detail.Model == nil || detail.Model.Id != model || detail.Reasoning != reason || (detail.Capabilities != nil) != known || !reflect.DeepEqual(detail.Model.SupportsVision, vision) {
			t.Fatalf("detail=%s", raw)
		}
		if detail.Model.Provider != bridge.Provider || detail.Model.Vendor == nil || *detail.Model.Vendor != "fakeprov" || !detail.Connected {
			t.Fatalf("model/connection=%s", raw)
		}
		var list struct {
			Sessions []bridge.ManagedSession `json:"sessions"`
		}
		if err := json.Unmarshal(get("/api/sessions"), &list); err != nil {
			t.Fatal(err)
		}
		if len(list.Sessions) != 1 || !reflect.DeepEqual(list.Sessions[0], detail) {
			t.Fatalf("list/detail differ: %+v / %+v", list.Sessions, detail)
		}
		var meta zotModelState
		if err := json.Unmarshal(state.Meta["zot"], &meta); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(meta, zotModelState{detail.Model, detail.Capabilities, detail.Reasoning}) {
			t.Fatalf("AHP/API differ: meta=%s detail=%s", state.Meta["zot"], raw)
		}
		if known {
			if !reflect.DeepEqual(detail.Capabilities.SupportsVision, vision) {
				t.Fatal("model/capabilities vision differ")
			}
			want := []string{"text"}
			if *vision {
				want = append(want, "image")
			}
			var input []string
			json.Unmarshal(detail.Model.Meta["input"], &input)
			if !reflect.DeepEqual(input, want) || !reflect.DeepEqual(detail.Capabilities.Input, want) || detail.Capabilities.SupportsReasoning != (model == "fake-large") {
				t.Fatalf("capabilities=%+v input=%v", detail.Capabilities, input)
			}
		} else {
			var fields map[string]json.RawMessage
			json.Unmarshal(raw, &fields)
			if _, ok := fields["capabilities"]; ok {
				t.Fatalf("unknown capabilities should be omitted: %s", raw)
			}
		}
	}
	waitState := func(model, reason string) {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			var meta zotModelState
			json.Unmarshal(state.Meta["zot"], &meta)
			if meta.Model != nil && meta.Model.Id == model && meta.Reasoning == reason {
				return
			}
			select {
			case ev, ok := <-sub.Events():
				if !ok {
					t.Fatal("session subscription closed")
				}
				if a, ok := ev.(ahp.SubscriptionEventAction); ok {
					if a.Envelope.RejectionReason != nil {
						t.Fatalf("rejected session action: %+v", a.Envelope)
					}
					ahp.ApplyActionToSession(state, a.Envelope.Action)
				}
			case <-deadline:
				t.Fatalf("model state did not converge: %s", state.Meta["zot"])
			}
		}
	}
	yes, no := true, false
	waitState("fake-large", "")
	check("fake-large", "", true, &yes)
	if err := tui.SetReasoning(ctxT(), "low"); err != nil {
		t.Fatal(err)
	}
	waitState("fake-large", "low")
	check("fake-large", "low", true, &yes)
	// Draft selection alone must not change the actual running configuration.
	if _, err := c.Dispatch(ctxT(), chat, ahptypes.StateAction{Value: &ahptypes.ChatDraftChangedAction{Type: ahptypes.ActionTypeChatDraftChanged, Draft: &ahptypes.Message{Text: "unsent", Model: &ahptypes.ModelSelection{Id: "fake-small"}}}}); err != nil {
		t.Fatal(err)
	}
	check("fake-large", "low", true, &yes)
	// Changes made by a second client are observed while idle, without a turn.
	if err := tui.SetModel(ctxT(), "fake-small"); err != nil {
		t.Fatal(err)
	}
	waitState("fake-small", "low")
	check("fake-small", "low", true, &no)
	if err := tui.SetReasoning(ctxT(), "high"); err != nil {
		t.Fatal(err)
	}
	waitState("fake-small", "high")
	check("fake-small", "high", true, &no)
	if err := tui.SetModel(ctxT(), "unlisted"); err != nil {
		t.Fatal(err)
	}
	waitState("unlisted", "high")
	check("unlisted", "high", false, nil)
	// Apply an explicit AHP selection on submission and observe both APIs.
	startTurn(t, c, chat, "model-turn", "hello", &ahptypes.ModelSelection{Id: "fake-large", Config: map[string]json.RawMessage{bridge.ReasoningKey: json.RawMessage(`"medium"`)}})
	waitAction(t, chatSub, turnEnded, chatState)
	waitState("fake-large", "medium")
	check("fake-large", "medium", true, &yes)

	// The startup probe here advertised no capabilities; the live session's
	// catalogue must refresh the root agent rather than keeping that seed.
	root, _, err := c.Subscribe(ctxT(), ahphost.RootURI)
	if err != nil {
		t.Fatal(err)
	}
	models := root.Snapshot.State.Root.Agents[0].Models
	if len(models) != 3 {
		t.Fatalf("root catalogue=%+v", models)
	}
	for _, model := range models {
		if model.Id == "unlisted" {
			if model.SupportsVision != nil {
				t.Fatal("unlisted root model must retain unknown vision")
			}
			continue
		}
		want := model.Id == "fake-large"
		if model.SupportsVision == nil || *model.SupportsVision != want || len(model.Meta["input"]) == 0 {
			t.Fatalf("root model lacks live capabilities: %+v", model)
		}
	}
}
