package copilotbridge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dariopb/perch/internal/ahphost"
	"github.com/dariopb/perch/internal/bridge"
	"github.com/dariopb/perch/internal/copilotacp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func configurationCode(err error) string {
	var config *bridge.ConfigurationError
	if errors.As(err, &config) {
		return config.Code
	}
	return ""
}

func TestReasoningConfigurationPublishesConfirmedStateWithoutPrompt(t *testing.T) {
	cwd := t.TempDir()
	b, h, c := setup(t, Options{ACP: copilotacp.Options{Binary: fake(t)}, DefaultCWD: cwd})
	create(t, b, h, c, "s", cwd)
	h.Do(func() {
		meta := string(h.SessionLocked(ahphost.SessionURI("s")).Meta["copilot.reasoning"])
		if !strings.Contains(meta, `"value":"medium"`) || !strings.Contains(meta, `"Minimal"`) {
			t.Error("advertised effort choices or current value missing", meta)
		}
	})
	for _, level := range []string{"high", "minimal"} {
		out, err := b.ConfigureManagementSession(context.Background(), "s", bridge.SessionConfig{Reasoning: &level})
		if err != nil || out.ReasoningUnknown || out.Reasoning != level || out.Model.ConfigSchema == nil {
			t.Fatal("reasoning change not confirmed", out, err)
		}
		h.Do(func() {
			chat := h.ChatLocked(ahphost.ChatURI("s"))
			if len(chat.Turns) != 0 || chat.ActiveTurn != nil {
				t.Error("configuration sent a prompt")
			}
		})
	}
	bad := "invented"
	if _, err := b.ConfigureManagementSession(context.Background(), "s", bridge.SessionConfig{Reasoning: &bad}); configurationCode(err) != "invalid_config" {
		t.Fatal("unadvertised effort accepted", err)
	}
	model := "other-model"
	high := "high"
	if _, err := b.ConfigureManagementSession(context.Background(), "s", bridge.SessionConfig{Model: &model, Reasoning: &high}); configurationCode(err) != "unsupported" {
		t.Fatal("non-atomic model and reasoning update accepted")
	}
	out, err := b.ConfigureManagementSession(context.Background(), "s", bridge.SessionConfig{Model: &model})
	if err != nil || out.Model == nil || out.Model.Id != model || !out.ReasoningUnknown {
		t.Fatal("idle model change was not confirmed with fresh reasoning options", out, err)
	}
	h.Do(func() {
		chat := h.ChatLocked(ahphost.ChatURI("s"))
		if chat.ActiveTurn != nil || len(chat.Turns) != 0 {
			t.Error("model configuration sent a prompt")
		}
	})
	start(t, c, "s", "change-model", "fixture", &ahptypes.ModelSelection{Id: model})
	wait(t, h, func() bool { return b.sessions[ahphost.SessionURI("s")].model == model })
	settled(t, b, h, "s")
	h.Do(func() {
		if len(h.SessionLocked(ahphost.SessionURI("s")).Meta["copilot.reasoning"]) != 0 {
			t.Error("stale reasoning choices survived model change")
		}
	})
	if _, err := b.ConfigureManagementSession(context.Background(), "s", bridge.SessionConfig{Reasoning: &high}); configurationCode(err) != "unsupported" {
		t.Fatal("reasoning accepted for unsupported model", err)
	}
}

func TestReasoningConfigurationFencesTurnsAndCallerTimeout(t *testing.T) {
	cwd := t.TempDir()
	b, h, c := setup(t, Options{ACP: copilotacp.Options{Binary: fake(t), Env: []string{"FAKE_ACP_DELAY_REASONING=1"}}, DefaultCWD: cwd})
	create(t, b, h, c, "s", cwd)
	high := "high"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	var initial *configOption
	h.Do(func() { initial = b.sessions[ahphost.SessionURI("s")].reasoning })
	go func() {
		_, err := b.ConfigureManagementSession(ctx, "s", bridge.SessionConfig{Reasoning: &high})
		done <- err
	}()
	wait(t, h, func() bool { return b.sessions[ahphost.SessionURI("s")].configuring })
	h.Do(func() {
		a := action("chat/turnStarted", map[string]any{"turnId": "blocked", "message": map[string]any{"text": "fixture"}})
		if b.ValidateClientAction(ahphost.ChatURI("s"), a, "test") == "" {
			t.Error("turn admitted during reasoning change")
		}
	})
	if _, err := b.ConfigureManagementSession(context.Background(), "s", bridge.SessionConfig{Reasoning: &high}); configurationCode(err) != "conflict" {
		t.Fatal("overlapping configuration admitted", err)
	}
	// Cancellation of the HTTP waiter must not release the session fence while
	// an already-admitted ACP mutation is still outstanding.
	wait(t, h, func() bool { return b.sessions[ahphost.SessionURI("s")].reasoning != initial })
	cancel()
	if err := <-done; configurationCode(err) != "timeout" {
		t.Fatal("caller cancellation was not reported as unknown", err)
	}
	wait(t, h, func() bool {
		value, _, known := reasoningState(b.sessions[ahphost.SessionURI("s")])
		return known && value == high && !b.sessions[ahphost.SessionURI("s")].configuring
	})
	start(t, c, "s", "waiting", "wait", nil)
	wait(t, h, func() bool { return b.sessions[ahphost.SessionURI("s")].busy })
	if _, err := b.ConfigureManagementSession(context.Background(), "s", bridge.SessionConfig{Reasoning: &high}); configurationCode(err) != "conflict" {
		t.Fatal("reasoning changed during active prompt", err)
	}
}

func TestReasoningConfigurationRejectsUpstreamErrorsWithoutLeaking(t *testing.T) {
	cwd := t.TempDir()
	b, h, c := setup(t, Options{ACP: copilotacp.Options{Binary: fake(t), Env: []string{"FAKE_ACP_REJECT_REASONING=1"}}, DefaultCWD: cwd})
	create(t, b, h, c, "s", cwd)
	high := "high"
	_, err := b.ConfigureManagementSession(context.Background(), "s", bridge.SessionConfig{Reasoning: &high})
	if configurationCode(err) != "invalid_config" || strings.Contains(err.Error(), "PRIVATE_UPSTREAM") {
		t.Fatal("upstream error hidden or leaked", err)
	}
	state, _ := b.ManagementSession("s")
	if state.Reasoning != "medium" {
		t.Fatal("failed configuration published requested state")
	}
}

func TestPermissionPolicyUsesAdvertisedACPSettingWithoutPrompt(t *testing.T) {
	cwd := t.TempDir()
	b, h, c := setup(t, Options{ACP: copilotacp.Options{Binary: fake(t)}, DefaultCWD: cwd})
	create(t, b, h, c, "s", cwd)
	h.Do(func() {
		meta := string(h.SessionLocked(ahphost.SessionURI("s")).Meta["copilot.permissions"])
		if !strings.Contains(meta, `"value":"off"`) || !strings.Contains(meta, `"Assisted"`) {
			t.Error("permission policy not advertised", meta)
		}
	})
	for _, value := range []string{"auto", "on", "off"} {
		out, err := b.ConfigureManagementSession(context.Background(), "s", bridge.SessionConfig{Permissions: &value})
		if err != nil || out.Permissions == nil || *out.Permissions != value || out.Reasoning != "medium" {
			t.Fatal("permission change not independently confirmed", out, err)
		}
	}
	bad, high, on := "invented", "high", "on"
	for _, patch := range []bridge.SessionConfig{{Permissions: &bad}, {Permissions: &on, Reasoning: &high}} {
		if _, err := b.ConfigureManagementSession(context.Background(), "s", patch); configurationCode(err) != "invalid_config" {
			t.Fatal("unadvertised or combined policy accepted", err)
		}
	}
	h.Do(func() {
		chat := h.ChatLocked(ahphost.ChatURI("s"))
		if len(chat.Turns) != 0 || chat.ActiveTurn != nil {
			t.Error("permission setting sent a prompt")
		}
	})
	start(t, c, "s", "waiting", "wait", nil)
	wait(t, h, func() bool { return b.sessions[ahphost.SessionURI("s")].busy })
	if _, err := b.ConfigureManagementSession(context.Background(), "s", bridge.SessionConfig{Permissions: &on}); configurationCode(err) != "conflict" {
		t.Fatal("permission policy changed during active prompt", err)
	}
}

func TestPermissionPolicyUnavailableAndRejectedByHost(t *testing.T) {
	binary := fake(t)
	for _, test := range []struct{ env, code string }{{"FAKE_ACP_NO_PERMISSIONS=1", "unsupported"}, {"FAKE_ACP_REJECT_PERMISSIONS=1", "invalid_config"}} {
		t.Run(test.env, func(t *testing.T) {
			cwd := t.TempDir()
			b, h, c := setup(t, Options{ACP: copilotacp.Options{Binary: binary, Env: []string{test.env}}, DefaultCWD: cwd})
			create(t, b, h, c, "s", cwd)
			on := "on"
			_, err := b.ConfigureManagementSession(context.Background(), "s", bridge.SessionConfig{Permissions: &on})
			if configurationCode(err) != test.code || strings.Contains(err.Error(), "PRIVATE_UPSTREAM") {
				t.Fatal("unsupported policy hidden or error leaked", err)
			}
			out, _ := b.ManagementSession("s")
			if out.Permissions != nil && *out.Permissions != "off" {
				t.Fatal("unconfirmed policy published")
			}
		})
	}
}
