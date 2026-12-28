package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func agentTestRoot() *ahptypes.RootState {
	return &ahptypes.RootState{Agents: []ahptypes.AgentInfo{
		{Provider: "zot", DisplayName: "Zot", Capabilities: &ahptypes.AgentCapabilities{MultipleWorkingDirectories: &ahptypes.MultipleWorkingDirectoriesCapability{}}, Models: []ahptypes.SessionModelInfo{{Id: "zot-only", Provider: "zot", Name: "Zot Model"}}},
		{Provider: "copilot", DisplayName: "GitHub Copilot", Models: []ahptypes.SessionModelInfo{{Id: "cp-one", Provider: "copilot", Name: "Copilot One", Meta: map[string]json.RawMessage{"private": json.RawMessage(`"PRIVATE_MODEL"`)}}, {Id: "cp-two", Provider: "copilot", Name: "Copilot Two"}, {Id: "foreign", Provider: "zot", Name: "Foreign"}}},
	}}
}
func TestHostAgentsAndCopilotModelsAreScopedAndConfidential(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one", "two")
	ctx := context.Background()
	b.mu.Lock()
	b.roots["one"] = agentTestRoot()
	b.sessions["one"][testSessionURI].Provider = "copilot"
	b.sessions["one"][testSessionURI].Meta = map[string]json.RawMessage{"copilot.model": json.RawMessage(`"cp-one"`), "zot": json.RawMessage(bridgeModelMetadata)}
	b.catalogs["one"][0].Provider = "copilot"
	b.mu.Unlock()
	catalogue, err := s.Agents(ctx, "one")
	if err != nil || len(catalogue.Agents) != 2 || catalogue.HostID != "one" || catalogue.Generation != 1 {
		t.Fatal("agent discovery failed", err)
	}
	if !catalogue.Agents[0].MultipleWorkingDirectories || catalogue.Agents[1].MultipleWorkingDirectories || len(catalogue.Agents[1].Models) != 2 {
		t.Fatal("agent capabilities/model scope mixed")
	}
	raw, _ := json.Marshal(catalogue)
	if strings.Contains(string(raw), "PRIVATE") || strings.Contains(string(raw), "foreign") {
		t.Fatal("metadata or foreign models exposed")
	}
	// A Zot session on the same host may have detected the management route.
	s.mu.Lock()
	s.hosts["one"].inferenceSupported = true
	s.unlockAndEmit()
	session, err := s.Session(ctx, "one", model.Handle(testSessionURI))
	if err != nil || session.Provider != "copilot" || session.ModelState == nil || !session.ModelState.CanSelectPerTurn || session.ModelState.CanConfigure || session.ModelState.Reasoning != nil || session.ModelState.Model.ID != "cp-one" || len(session.ModelState.Models) != 2 {
		t.Fatal("Copilot session state not projected", err)
	}
	if _, err := s.prepare(ctx, model.Command{HostID: "one", Kind: "session.patch", Session: session.Handle, Body: json.RawMessage(`{"inference":{"model":"cp-two"}}`)}); model.ErrorCode(err) != "unsupported" {
		t.Fatal("Copilot management configuration incorrectly enabled")
	}
	list, err := s.Sessions(ctx, "one")
	if err != nil || list.Sessions[0].Provider != "copilot" {
		t.Fatal("session agent identity dropped")
	}
	other, err := s.Agents(ctx, "two")
	if err != nil || len(other.Agents) != 1 || other.Agents[0].Provider != "fake" {
		t.Fatal("agent discovery crossed hosts")
	}
	if err := s.Disconnect(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Agents(ctx, "one"); err == nil {
		t.Fatal("stale agent discovery accepted")
	}
}
func TestAgentCreationAndTurnModelSelectionValidateCurrentProvider(t *testing.T) {
	b := newFakeBackend()
	s := testService(t, b, "one")
	ctx := context.Background()
	b.mu.Lock()
	b.roots["one"] = agentTestRoot()
	b.sessions["one"][testSessionURI].Provider = "copilot"
	b.sessions["one"][testSessionURI].Meta = map[string]json.RawMessage{"copilot.model": json.RawMessage(`"cp-one"`)}
	b.mu.Unlock()
	create := func(body string) (prepared, error) {
		return s.prepare(ctx, model.Command{HostID: "one", Kind: "session.create", Body: json.RawMessage(body)})
	}
	for _, body := range []string{`{}`, `{"provider":"unknown"}`, `{"provider":"copilot","workingDirectories":["/one","/two"]}`} {
		if _, err := create(body); err == nil {
			t.Fatal("ambiguous or unsupported creation accepted")
		}
	}
	p, err := create(`{"provider":"copilot","workingDirectories":["/remote/copilot"]}`)
	if err != nil {
		t.Fatal(err)
	}
	params := p.params.(*ahptypes.CreateSessionParams)
	if *params.Provider != "copilot" || len(params.WorkingDirectories) != 1 || params.WorkingDirectories[0] != "file:///remote/copilot" {
		t.Fatal("creation target not routed")
	}
	if _, err = create(`{"provider":"zot","workingDirectories":["/one","/two"]}`); err != nil {
		t.Fatal("advertised multi-directory rejected", err)
	}
	for _, body := range []string{`{"text":"fixture","mode":"send","model":{"id":"zot-only"}}`, `{"text":"fixture","mode":"send","model":{"id":"unknown"}}`, `{"text":"fixture","mode":"send","model":{"id":"cp-one","provider":"copilot"}}`, `{"text":"fixture","mode":"send","model":{"id":"cp-one","config":{"reasoning":"high"}}}`, `{"text":"fixture","mode":"steer"}`} {
		if _, err := s.prepare(ctx, testCommand("chat.message", body)); err == nil {
			t.Fatal("foreign or unsupported turn model accepted")
		}
	}
	for _, mode := range []string{"send", "queue"} {
		p, err := s.prepare(ctx, testCommand("chat.message", `{"text":"fixture","mode":"`+mode+`","model":{"id":"cp-two"}}`))
		if err != nil {
			t.Fatal(err)
		}
		var message ahptypes.Message
		switch a := p.actions[0].Value.(type) {
		case *ahptypes.ChatTurnStartedAction:
			message = a.Message
		case *ahptypes.ChatPendingMessageSetAction:
			message = a.Message
		}
		if message.Model == nil || message.Model.Id != "cp-two" {
			t.Fatal("per-turn model dropped")
		}
	}
	if len(b.matching("Dispatch")) != 0 {
		t.Fatal("validation dispatched a model turn")
	}
}
