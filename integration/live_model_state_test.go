package integration

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/ahpclient"
	"github.com/dariopb/perch/pkg/config"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/service"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// Read-only opt-in: creates only its own client connection, never a remote
// session, draft, action, model request, prompt, or configuration write. Secrets
// are loaded privately from config; no endpoint/token/model/session text is logged.
func TestLiveModelStateReadOnly(t *testing.T) {
	path := os.Getenv("AHP_CLIENT_LIVE_MODEL_CONFIG")
	if path == "" {
		t.Skip("requires AHP_CLIENT_LIVE_MODEL_CONFIG; read-only existing sessions")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		t.Fatal("invalid config path")
	}
	t.Chdir(filepath.Dir(path))
	opts, err := config.Load(path, nil, nil)
	if err != nil {
		t.Fatal("could not load private host configuration")
	}
	var selected *config.Host
	for _, host := range opts.Hosts {
		if host.Enabled == nil || *host.Enabled {
			selected = &host
			break
		}
	}
	if selected == nil {
		t.Fatal("no enabled configured host")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	backend := ahpclient.New(ahpclient.Options{DialTimeout: 10 * time.Second, RequestTimeout: 10 * time.Second})
	svc, err := service.New(service.Options{Backend: backend, AllowInsecureUpstream: opts.AllowInsecureUpstream, RequestTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal("service setup failed")
	}
	defer svc.Shutdown(context.Background())
	disabled := false
	if _, err = svc.Register(ctx, model.HostInput{ID: "model-read-only", Endpoint: selected.Endpoint, Token: &selected.Token, Enabled: &disabled}); err != nil {
		t.Fatal("local host registration failed")
	}
	if err = svc.Connect(ctx, "model-read-only"); err != nil {
		t.Fatalf("read-only connection failed: %s", model.ErrorCode(err))
	}
	catalog, err := svc.Sessions(ctx, "model-read-only")
	if err != nil {
		t.Fatal("catalog read failed")
	}
	for _, session := range catalog.Sessions {
		raw, err := backend.Session(ctx, "model-read-only", session.URI)
		if err != nil || raw == nil {
			continue
		}
		var expected struct {
			Model     *ahptypes.SessionModelInfo `json:"model"`
			Reasoning *string                    `json:"reasoning"`
		}
		if json.Unmarshal(raw.Meta["zot"], &expected) != nil || expected.Model == nil {
			continue
		}
		projected, err := svc.Session(ctx, "model-read-only", session.Handle)
		if err != nil || projected.ModelState == nil || projected.ModelState.Model == nil {
			t.Fatal("running model not projected from live session metadata")
		}
		state := projected.ModelState
		if state.Model.ID != expected.Model.Id || state.Model.Name != expected.Model.Name {
			t.Fatal("running model does not match AHP metadata")
		}
		if expected.Reasoning != nil && (state.Reasoning == nil || *state.Reasoning != *expected.Reasoning) {
			t.Fatal("running reasoning does not match AHP metadata")
		}
		if len(state.Models) == 0 {
			t.Fatal("root agent model catalogue not queried")
		}
		if os.Getenv("AHP_CLIENT_LIVE_EXPECT_CONFIG") == "1" && !state.CanConfigure {
			t.Fatal("new management configuration route was not detected")
		}
		t.Logf("verified live AHP model/reasoning and %d model options; management configuration detected: %t; no remote writes or prompts", len(state.Models), state.CanConfigure)
		return
	}
	t.Fatal("existing sessions did not advertise _meta.zot model state")
}
