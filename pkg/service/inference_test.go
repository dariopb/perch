package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type inferenceFake struct {
	*fakeBackend
	supported bool
	patches   []model.InferenceConfig
	failure   error
}

func (b *inferenceFake) InferenceSupported(context.Context, string, string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.supported, nil
}
func (b *inferenceFake) ConfigureInference(_ context.Context, host, session string, patch model.InferenceConfig) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.patches = append(b.patches, patch)
	if b.failure != nil {
		return b.failure
	}
	if b.sessions[host][session].Provider == "copilot" {
		key, value := "copilot.reasoning", patch.Reasoning
		if patch.Permissions != nil {
			key, value = "copilot.permissions", patch.Permissions
		}
		var meta map[string]json.RawMessage
		_ = json.Unmarshal(b.sessions[host][session].Meta[key], &meta)
		meta["value"], _ = json.Marshal(*value)
		raw, _ := json.Marshal(meta)
		b.sessions[host][session].Meta[key] = raw
		return nil
	}
	var meta struct {
		Model     *ahptypes.SessionModelInfo `json:"model"`
		Reasoning string                     `json:"reasoning"`
	}
	_ = json.Unmarshal(b.sessions[host][session].Meta["zot"], &meta)
	if patch.Model != nil {
		meta.Model.Id = *patch.Model
	}
	if patch.Reasoning != nil {
		meta.Reasoning = *patch.Reasoning
	}
	raw, _ := json.Marshal(meta)
	b.sessions[host][session].Meta["zot"] = raw
	return nil
}
func inferenceService(t *testing.T) (*Service, *inferenceFake) {
	t.Helper()
	b := &inferenceFake{fakeBackend: newFakeBackend(), supported: true}
	b.seed("one", "session")
	b.sessions["one"][testSessionURI].Meta = map[string]json.RawMessage{"zot": json.RawMessage(bridgeModelMetadata)}
	b.sessions["one"][testSessionURI].Provider = "zot"
	b.roots["one"] = &ahptypes.RootState{Agents: []ahptypes.AgentInfo{{Provider: "zot", Models: []ahptypes.SessionModelInfo{{Id: "running-model", Name: "Running", Provider: "zot"}, {Id: "next", Name: "Next", Provider: "zot"}}}}}
	s, err := New(Options{Backend: b, OperationTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	disabled := false
	if _, err := s.Register(context.Background(), model.HostInput{ID: "one", Endpoint: "wss://one.invalid/ahp-bridge", Enabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	if err := s.Connect(context.Background(), "one"); err != nil {
		t.Fatal(err)
	}
	return s, b
}

func TestInferenceUsesDetectedHTTPWriterAndIdempotency(t *testing.T) {
	s, b := inferenceService(t)
	cmd := testPatch(`{"inference":{"reasoning":"high"}}`)
	cmd.IdempotencyKey = "inference-once"
	op, err := s.Execute(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	awaitOperation(t, s, op, "confirmed", "")
	op2, err := s.Execute(context.Background(), cmd)
	if err != nil || op2.ID != op.ID {
		t.Fatal("idempotency was lost")
	}
	state, err := s.Session(context.Background(), "one", model.Handle(testSessionURI))
	if err != nil || state.ModelState == nil || !state.ModelState.CanConfigure || *state.ModelState.Reasoning != "high" {
		t.Fatal("confirmed running state not refreshed")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.patches) != 1 || b.patches[0].Reasoning == nil || *b.patches[0].Reasoning != "high" || b.patches[0].Model != nil {
		t.Fatal("inference patch expanded or retried")
	}
	for _, call := range b.calls {
		if call.method == "Dispatch" || call.method == "Request" {
			t.Fatal("sent AHP action or prompt instead of management configure")
		}
	}
}

func TestInferenceValidationAndFailureOutcomes(t *testing.T) {
	for _, body := range []string{`{"inference":{}}`, `{"inference":{"model":"foreign"}}`, `{"inference":{"reasoning":"invented"}}`, `{"inference":{"Model":"next"}}`, `{"inference":{"reasoning":null}}`, `{"inference":{"reasoning":"high"},"title":"also rename"}`} {
		t.Run(body, func(t *testing.T) {
			s, b := inferenceService(t)
			_, err := s.Execute(context.Background(), testPatch(body))
			if err == nil {
				t.Fatal("invalid patch accepted")
			}
			b.mu.Lock()
			defer b.mu.Unlock()
			if len(b.patches) != 0 {
				t.Fatal("invalid patch reached writer")
			}
		})
	}
	for _, tc := range []struct{ code, state string }{{"conflict", "failed"}, {"timeout", "unknown"}, {"unsupported", "failed"}} {
		t.Run(tc.code, func(t *testing.T) {
			s, b := inferenceService(t)
			b.failure = model.Err(tc.code, "PRIVATE_UPSTREAM")
			op, err := s.Execute(context.Background(), testPatch(`{"inference":{"model":"next"}}`))
			if err != nil {
				t.Fatal(err)
			}
			awaitOperation(t, s, op, tc.state, tc.code)
			b.mu.Lock()
			defer b.mu.Unlock()
			if len(b.patches) != 1 {
				t.Fatal("failed/ambiguous inference patch retried")
			}
		})
	}
	s, b := inferenceService(t)
	b.supported = false
	if _, err := s.Execute(context.Background(), testPatch(`{"inference":{"model":"next"}}`)); model.ErrorCode(err) != "unsupported" {
		t.Fatal("missing discovery accepted")
	}
}

func TestCopilotReasoningUsesAdvertisedSessionOptionsAndManagementWriter(t *testing.T) {
	s, b := inferenceService(t)
	b.mu.Lock()
	b.roots["one"] = agentTestRoot()
	b.sessions["one"][testSessionURI].Provider = "copilot"
	b.sessions["one"][testSessionURI].Meta = map[string]json.RawMessage{
		"copilot.model":     json.RawMessage(`"cp-one"`),
		"copilot.reasoning": json.RawMessage(`{"value":"medium","schema":{"type":"string","title":"Reasoning","enum":["minimal","medium","high"],"enumLabels":["Minimal","Medium","High"],"_meta":{"secret":"PRIVATE"}},"secret":"PRIVATE"}`),
	}

	b.mu.Unlock()
	state, err := s.Session(context.Background(), "one", model.Handle(testSessionURI))
	if err != nil || !state.ModelState.CanConfigure || !state.ModelState.CanSelectPerTurn || *state.ModelState.Reasoning != "medium" {
		t.Fatal("Copilot reasoning not exposed", err)
	}
	raw, _ := json.Marshal(state)
	if strings.Contains(string(raw), "PRIVATE") {
		t.Fatal("private ACP metadata exposed")
	}
	for _, body := range []string{`{"inference":{"model":"cp-two"}}`, `{"inference":{"model":"cp-two","reasoning":"high"}}`, `{"inference":{"reasoning":"invented"}}`} {
		if _, err := s.Execute(context.Background(), testPatch(body)); err == nil {
			t.Fatal("unsupported Copilot mutation accepted")
		}
	}
	op, err := s.Execute(context.Background(), testPatch(`{"inference":{"reasoning":"high"}}`))
	if err != nil {
		t.Fatal(err)
	}
	awaitOperation(t, s, op, "confirmed", "")
	state, err = s.Session(context.Background(), "one", model.Handle(testSessionURI))
	if err != nil || *state.ModelState.Reasoning != "high" {
		t.Fatal("reasoning confirmation not projected", err)
	}
	b.mu.Lock()
	if len(b.patches) != 1 || b.patches[0].Model != nil {
		t.Error("reasoning update expanded or retried")
	}
	delete(b.sessions["one"][testSessionURI].Meta, "copilot.reasoning")
	b.mu.Unlock()
	state, err = s.Session(context.Background(), "one", model.Handle(testSessionURI))
	if err != nil || state.ModelState.CanConfigure || state.ModelState.Reasoning != nil {
		t.Fatal("reasoning availability invented without ACP options")
	}
}

func TestCopilotPermissionPolicyValidatesAndConfirmsWithoutReasoningSupport(t *testing.T) {
	s, b := inferenceService(t)
	b.mu.Lock()
	b.roots["one"] = agentTestRoot()
	b.sessions["one"][testSessionURI].Provider = "copilot"
	b.sessions["one"][testSessionURI].Meta = map[string]json.RawMessage{
		"copilot.model":       json.RawMessage(`"cp-one"`),
		"copilot.permissions": json.RawMessage(`{"value":"off","schema":{"type":"string","title":"Permissions","enum":["off","auto","on"],"enumLabels":["Manual","Assisted","Allow All"]},"private":"PRIVATE"}`),
	}
	b.mu.Unlock()
	state, err := s.Session(context.Background(), "one", model.Handle(testSessionURI))
	if err != nil || !state.ModelState.CanConfigure || state.ModelState.Permissions.Value != "off" || state.ModelState.Reasoning != nil {
		t.Fatal("permissions incorrectly require reasoning support", err)
	}
	for _, body := range []string{`{"inference":{"permissions":"invented"}}`, `{"inference":{"permissions":null}}`, `{"inference":{"permissions":"on","reasoning":"high"}}`} {
		if _, err := s.Execute(context.Background(), testPatch(body)); err == nil {
			t.Fatal("invalid permission change accepted")
		}
	}
	op, err := s.Execute(context.Background(), testPatch(`{"inference":{"permissions":"on"}}`))
	if err != nil {
		t.Fatal(err)
	}
	awaitOperation(t, s, op, "confirmed", "")
	state, err = s.Session(context.Background(), "one", model.Handle(testSessionURI))
	if err != nil || state.ModelState.Permissions.Value != "on" {
		t.Fatal("confirmed permissions not projected", err)
	}
	raw, _ := json.Marshal(state)
	if strings.Contains(string(raw), "PRIVATE") {
		t.Fatal("permission metadata leaked")
	}
	b.mu.Lock()
	if len(b.patches) != 1 || b.patches[0].Reasoning != nil || b.patches[0].Model != nil {
		t.Error("permission change expanded or retried")
	}
	delete(b.sessions["one"][testSessionURI].Meta, "copilot.permissions")
	b.mu.Unlock()
	if _, err := s.Execute(context.Background(), testPatch(`{"inference":{"permissions":"on"}}`)); model.ErrorCode(err) != "unsupported" {
		t.Fatal("unadvertised policy accepted", err)
	}
}
