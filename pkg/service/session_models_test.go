package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const bridgeModelMetadata = `{"model":{"id":"running-model","provider":"zot","name":"Running Model","configSchema":{"type":"object","properties":{"reasoning":{"type":"string","title":"Reasoning","enum":["off","medium","high"],"enumLabels":["Off","Medium","High"],"default":"high"}}},"_meta":{"secret":"PRIVATE_MODEL_META"},"future":"PRIVATE_MODEL_EXTRA"},"reasoning":"medium","usage":{"secret":"PRIVATE_USAGE"},"capabilities":{"secret":"PRIVATE_CAPS"},"future":"PRIVATE_ZOT_EXTRA"}`

func TestBridgeRunningModelProjectionIsExplicitAndConfidential(t *testing.T) {
	state := &ahptypes.SessionState{Provider: "zot", Meta: map[string]json.RawMessage{"zot": json.RawMessage(bridgeModelMetadata), "other": json.RawMessage(`"PRIVATE_OTHER"`)}}
	var root ahptypes.RootState
	if err := json.Unmarshal([]byte(`{"agents":[{"provider":"zot","models":[{"id":"running-model","provider":"zot","name":"Running Model"},{"id":"second","provider":"zot","name":"Second Model"},{"id":"wrong-agent","provider":"other","name":"Not ours"}]},{"provider":"other","models":[{"id":"other","provider":"other","name":"Foreign Model"}]}]}`), &root); err != nil {
		t.Fatal(err)
	}
	projected := sessionProjection("host", "ahp-session:/one", state, 1, modelCatalog(&root))
	live := projected.ModelState
	if projected.Config != nil || live == nil || live.Model == nil || live.Model.ID != "running-model" || live.Model.Name != "Running Model" || live.Reasoning == nil || *live.Reasoning != "medium" || len(live.Models) != 2 {
		t.Fatalf("running model not projected: %+v", live)
	}
	if len(live.Model.ConfigSchema.Properties["reasoning"].Enum) != 3 {
		t.Fatal("reasoning options lost")
	}
	data, _ := json.Marshal(projected)
	for _, forbidden := range []string{"PRIVATE_", `"_meta"`, `"usage"`, `"capabilities"`, "wrong-agent", "Foreign Model"} {
		if strings.Contains(string(data), forbidden) {
			t.Fatalf("confidential or foreign field leaked: %s", forbidden)
		}
	}
	*live.Reasoning = "browser edit"
	live.Model.Name = "browser edit"
	if string(state.Meta["zot"]) != bridgeModelMetadata {
		t.Fatal("metadata mutated")
	}
	for _, raw := range []string{`{"reasoning":""}`, `{"reasoning":"high"}`, `{"model":null,"reasoning":null}`, `{"future":"PRIVATE_ONLY"}`, `{"reasoning":1}`} {
		state.Meta["zot"] = json.RawMessage(raw)
		out := runningModelState(state, nil)
		if strings.Contains(raw, `"reasoning":"`) {
			if out == nil || out.Reasoning == nil {
				t.Fatal("lost explicit reasoning value including off/empty")
			}
		} else if out != nil {
			t.Fatal("accepted absent or malformed known fields")
		}
	}
}

func TestBridgeRunningStateLoadsCatalogAndTracksSessionAndRootUpdates(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one")
	b.mu.Lock()
	b.sessions["one"][testSessionURI].Provider = "zot"
	b.sessions["one"][testSessionURI].Meta = map[string]json.RawMessage{"zot": json.RawMessage(bridgeModelMetadata)}
	b.roots["one"] = &ahptypes.RootState{Agents: []ahptypes.AgentInfo{{Provider: "zot", Models: []ahptypes.SessionModelInfo{{Id: "running-model", Provider: "zot", Name: "Running Model"}}}}}
	b.mu.Unlock()
	snapshot, err := s.Session(context.Background(), "one", model.Handle(testSessionURI))
	if err != nil || snapshot.ModelState == nil || len(snapshot.ModelState.Models) != 1 {
		t.Fatalf("catalog lookup failed: %v", err)
	}
	b.mu.Lock()
	state := testClone(b.sessions["one"][testSessionURI])
	b.mu.Unlock()
	state.Meta["zot"] = json.RawMessage(strings.Replace(bridgeModelMetadata, `"reasoning":"medium"`, `"reasoning":"high"`, 1))
	raw, _ := json.Marshal(state)
	b.emit("one", Update{Kind: "session", URI: testSessionURI, Generation: 1, Revision: 2, State: raw})
	s.mu.Lock()
	updated := detached(s.hosts["one"].sessions[model.Handle(testSessionURI)])
	s.unlockAndEmit()
	if updated.ModelState == nil || *updated.ModelState.Reasoning != "high" || len(updated.ModelState.Models) != 1 {
		t.Fatal("session/metaChanged model state not reflected")
	}
	root := &ahptypes.RootState{Agents: []ahptypes.AgentInfo{{Provider: "zot", Models: []ahptypes.SessionModelInfo{{Id: "new", Provider: "zot", Name: "New model"}}}}}
	raw, _ = json.Marshal(root)
	b.emit("one", Update{Kind: "root", Generation: 1, Revision: 3, State: raw})
	s.mu.Lock()
	updated = detached(s.hosts["one"].sessions[model.Handle(testSessionURI)])
	s.unlockAndEmit()
	if len(updated.ModelState.Models) != 1 || updated.ModelState.Models[0].ID != "new" || *updated.ModelState.Reasoning != "high" {
		t.Fatal("root/agentsChanged did not refresh model options independently")
	}
	if len(b.matching("Dispatch")) != 0 || len(b.matching("resolveSessionConfig")) != 0 {
		t.Fatal("model lookup performed a write or resolve")
	}
}
