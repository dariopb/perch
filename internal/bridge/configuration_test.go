package bridge

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type configAgent struct {
	agentClient
	done      chan struct{}
	configure func(context.Context, zotrpc.InferenceConfig) (zotrpc.State, error)
}

func (a *configAgent) Done() <-chan struct{} { return a.done }
func (a *configAgent) ConfigureInference(ctx context.Context, p zotrpc.InferenceConfig) (zotrpc.State, error) {
	return a.configure(ctx, p)
}
func (a *configAgent) GetModels(context.Context) ([]zotrpc.Model, error) { return nil, nil }
func configureFixture(t *testing.T, fn func(context.Context, zotrpc.InferenceConfig) (zotrpc.State, error)) (*Bridge, *session) {
	t.Helper()
	h := ahphost.New(ahphost.Options{}, nil)
	b := New(h, Options{})
	s := &session{uri: ahphost.SessionURI("s"), chat: ahphost.ChatURI("s"), model: "old", provider: "p", createdAt: now(), cmds: make(chan func(), 16), gen: 1}
	s.zot = &configAgent{done: make(chan struct{}), configure: fn}
	h.Do(func() {
		h.CreateSessionLocked(s.uri, &ahptypes.SessionState{Title: "S", Lifecycle: ahptypes.SessionLifecycleReady, Chats: []ahptypes.ChatSummary{{Resource: s.chat}}})
		h.CreateChatLocked(s.chat, &ahptypes.ChatState{Resource: s.chat})
		b.sessions[s.uri] = s
	})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for job := range s.cmds {
			job()
		}
	}()
	t.Cleanup(func() { b.cancel(); close(s.cmds); <-stopped })
	return b, s
}
func configCode(err error) string {
	var c *ConfigurationError
	if errors.As(err, &c) {
		return c.Code
	}
	return ""
}

func TestZotRejectsUnadvertisedPermissionPolicy(t *testing.T) {
	b, _ := configureFixture(t, func(context.Context, zotrpc.InferenceConfig) (zotrpc.State, error) {
		t.Error("permission policy reached Zot inference writer")
		return zotrpc.State{}, nil
	})
	on := "on"
	if _, err := b.ConfigureManagementSession(context.Background(), "s", SessionConfig{Permissions: &on}); configCode(err) != "unsupported" {
		t.Fatal("unsupported permissions accepted", err)
	}
}

func TestConfigurationDoesNotHoldHostLockAndRejectsConcurrentAdmission(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	b, s := configureFixture(t, func(ctx context.Context, p zotrpc.InferenceConfig) (zotrpc.State, error) {
		close(started)
		select {
		case <-release:
			return zotrpc.State{Provider: "p", Model: "new", Reasoning: "high", Revision: 10}, nil
		case <-ctx.Done():
			return zotrpc.State{}, ctx.Err()
		}
	})
	model, reason := "new", "high"
	result := make(chan error, 1)
	go func() {
		_, err := b.ConfigureManagementSession(context.Background(), "s", SessionConfig{Model: &model, Reasoning: &reason})
		result <- err
	}()
	<-started
	// Both calls must complete while the upstream configure is held.
	responsive := make(chan struct{})
	go func() {
		b.ManagementSession("s")
		b.host.Do(func() {
			if b.ValidateClientAction(s.chat, act(&ahptypes.ChatTurnStartedAction{TurnId: "new-turn"}), "client") == "" {
				t.Error("prompt allowed during update")
			}
		})
		close(responsive)
	}()
	select {
	case <-responsive:
	case <-time.After(time.Second):
		t.Fatal("configuration held host lock during IO")
	}
	if _, err := b.ConfigureManagementSession(context.Background(), "s", SessionConfig{Reasoning: &reason}); configCode(err) != "conflict" {
		t.Fatalf("concurrent update %v", err)
	}
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	b.host.Do(func() {
		if s.configuring || s.model != "new" || s.reasoning != "high" {
			t.Fatal("configuration result not committed")
		}
		b.onEventLocked(s, zotrpc.Event{Type: "state_changed", State: &zotrpc.State{Provider: "p", Model: "old", Revision: 9}})
		if s.model != "new" {
			t.Fatal("late watch commit overwrote newer write")
		}
	})
}
func TestConfigurationFailureDoesNotPublishAndCancellationReleasesReservation(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"conflict", &zotcontinuous.ProtocolError{Code: "conflict", Message: "SECRET"}, "conflict"},
		{"busy", zotcontinuous.ErrConversationBusy, "conflict"},
		{"transport", errors.New("SECRET endpoint"), "upstream_error"},
		{"forbidden", &zotcontinuous.ProtocolError{Code: "forbidden", Message: "SECRET"}, "forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, s := configureFixture(t, func(context.Context, zotrpc.InferenceConfig) (zotrpc.State, error) { return zotrpc.State{}, tc.err })
			level := "high"
			_, err := b.ConfigureManagementSession(context.Background(), "s", SessionConfig{Reasoning: &level})
			if configCode(err) != tc.want || strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("error %v", err)
			}
			b.host.Do(func() {
				if s.configuring || s.model != "old" || s.reasoning != "" {
					t.Fatal("failed update published optimistic state")
				}
			})
		})
	}
	started := make(chan struct{})
	b, s := configureFixture(t, func(ctx context.Context, _ zotrpc.InferenceConfig) (zotrpc.State, error) {
		close(started)
		<-ctx.Done()
		return zotrpc.State{}, ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	level := "high"
	go func() {
		_, err := b.ConfigureManagementSession(ctx, "s", SessionConfig{Reasoning: &level})
		result <- err
	}()
	<-started
	cancel()
	if err := <-result; configCode(err) != "timeout" {
		t.Fatalf("cancellation %v", err)
	}
	until := time.Now().Add(time.Second)
	for {
		busy := false
		b.host.Do(func() { busy = s.configuring })
		if !busy {
			break
		}
		if time.Now().After(until) {
			t.Fatal("reservation leaked")
		}
		time.Sleep(time.Millisecond)
	}
}
func TestConfigurationRejectsHostReplacementAndBusyOrMissingSession(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	b, s := configureFixture(t, func(context.Context, zotrpc.InferenceConfig) (zotrpc.State, error) {
		close(started)
		<-release
		return zotrpc.State{Provider: "p", Model: "new", Revision: 5}, nil
	})
	level := "high"
	if _, err := b.ConfigureManagementSession(context.Background(), "missing", SessionConfig{Reasoning: &level}); configCode(err) != "not_found" {
		t.Fatalf("missing %v", err)
	}
	b.host.Do(func() { s.draining = true })
	if _, err := b.ConfigureManagementSession(context.Background(), "s", SessionConfig{Reasoning: &level}); configCode(err) != "conflict" {
		t.Fatalf("draining %v", err)
	}
	b.host.Do(func() { s.draining = false })
	result := make(chan error, 1)
	go func() {
		_, err := b.ConfigureManagementSession(context.Background(), "s", SessionConfig{Reasoning: &level})
		result <- err
	}()
	<-started
	b.host.Do(func() { s.gen++ })
	close(release)
	if err := <-result; configCode(err) != "conflict" {
		t.Fatalf("replacement %v", err)
	}
	b.host.Do(func() {
		if s.model != "old" {
			t.Fatal("retired host published model")
		}
	})
}
