package bridge

import (
	"context"
	"errors"
	"time"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type SessionConfig struct {
	Provider    *string `json:"provider,omitempty"`
	Model       *string `json:"model,omitempty"`
	Reasoning   *string `json:"reasoning,omitempty"`
	Permissions *string `json:"permissions,omitempty"`
}

func (p SessionConfig) Validate() error {
	if p.Permissions != nil {
		if p.Provider != nil || p.Model != nil || p.Reasoning != nil {
			return errors.New("permissions must be changed separately")
		}
		if *p.Permissions == "" || len(*p.Permissions) > 512 {
			return errors.New("invalid permission policy")
		}
		return nil
	}
	return (zotrpc.InferenceConfig{Provider: p.Provider, Model: p.Model, Reasoning: p.Reasoning}).Validate()
}

// ConfigurationError contains only public categories, never upstream error text.
type ConfigurationError struct {
	Code    string
	Message string
}

func (e *ConfigurationError) Error() string { return e.Message }
func configurationError(code, message string) error {
	return &ConfigurationError{Code: code, Message: message}
}

type inferenceConfigurer interface {
	ConfigureInference(context.Context, zotrpc.InferenceConfig) (zotrpc.State, error)
}
type configurationResult struct {
	session ManagedSession
	err     error
}

// ConfigureManagementSession serializes with admission/model changes, but never
// performs socket IO under the host lock. It commits both fields together and
// returns a running-state snapshot, not an unsent draft selection.
func (b *Bridge) ConfigureManagementSession(ctx context.Context, id string, p SessionConfig) (ManagedSession, error) {
	if p.Permissions != nil {
		return ManagedSession{}, configurationError("unsupported", "Zot does not advertise mutable session permissions")
	}
	if err := p.Validate(); err != nil {
		return ManagedSession{}, configurationError("invalid_config", err.Error())
	}
	// Detach caller-owned pointers before the command can outlive its request.
	clone := func(v *string) *string {
		if v == nil {
			return nil
		}
		x := *v
		return &x
	}
	p = SessionConfig{Provider: clone(p.Provider), Model: clone(p.Model), Reasoning: clone(p.Reasoning)}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	stop := context.AfterFunc(b.ctx, cancel)
	defer func() { stop(); cancel() }()
	result := make(chan configurationResult, 1)
	var admission error
	b.host.Do(func() {
		s := b.sessions[ahphost.SessionURI(id)]
		if s == nil || s.disposed {
			admission = configurationError("not_found", "Session not found")
			return
		}
		if b.closing || s.starting || s.zot == nil {
			admission = configurationError("unavailable", "Session host is unavailable")
			return
		}
		select {
		case <-s.zot.Done():
			admission = configurationError("unavailable", "Session host is unavailable")
			return
		default:
		}
		st := b.host.SessionLocked(s.uri)
		chat := b.host.ChatLocked(s.chat)
		if st.Lifecycle != ahptypes.SessionLifecycleReady {
			admission = configurationError("unavailable", "Session is not ready")
			return
		}
		if s.configuring || s.mapper != nil || s.draining || s.refreshing || chat.ActiveTurn != nil || len(chat.QueuedMessages) > 0 {
			admission = configurationError("conflict", "Session must be idle before changing configuration")
			return
		}
		c, ok := s.zot.(inferenceConfigurer)
		if !ok {
			admission = configurationError("unsupported", "Session host does not support atomic configuration")
			return
		}
		client, gen := s.zot, s.gen
		s.configuring = true
		job := func() {
			var out configurationResult
			defer func() {
				b.host.Do(func() {
					s.configuring = false
					if !s.disposed && !b.closing {
						b.consumeQueueLocked(s)
					}
				})
				result <- out
			}()
			if err := ctx.Err(); err != nil {
				out.err = publicConfigurationError(err)
				return
			}
			current := false
			b.host.Do(func() { current = !b.closing && !s.disposed && s.gen == gen && s.zot == client })
			if !current {
				out.err = configurationError("conflict", "Session host changed before configuration")
				return
			}
			state, err := c.ConfigureInference(ctx, zotrpc.InferenceConfig{Provider: p.Provider, Model: p.Model, Reasoning: p.Reasoning})
			out.err = publicConfigurationError(err)
			b.host.Do(func() {
				if s.disposed || b.closing || s.gen != gen || s.zot != client {
					out.err = configurationError("conflict", "Session host changed during configuration")
					return
				}
				if err != nil {
					return
				}
				b.onEventLocked(s, zotrpc.Event{Type: "state_changed", State: &state})
				out.session = b.managementSessionLocked(s)
			})
		}
		select {
		case s.cmds <- job:
		default:
			s.configuring = false
			admission = configurationError("unavailable", "Session command queue is full")
		}
	})
	if admission != nil {
		return ManagedSession{}, admission
	}
	select {
	case out := <-result:
		return out.session, out.err
	case <-ctx.Done():
		return ManagedSession{}, publicConfigurationError(ctx.Err())
	}
}
func publicConfigurationError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return configurationError("timeout", "Configuration outcome is unknown; read session state before retrying")
	}
	if errors.Is(err, zotcontinuous.ErrConversationBusy) {
		return configurationError("conflict", "Session must be idle before changing configuration")
	}
	var p *zotcontinuous.ProtocolError
	if errors.As(err, &p) {
		switch p.Code {
		case "busy", "conflict":
			return configurationError("conflict", "Session changed or is busy; read session state before retrying")
		case "not_found":
			return configurationError("not_found", "Conversation not found")
		case "forbidden", "unauthorized":
			return configurationError("forbidden", "Host does not permit configuration changes")
		case "unsupported":
			return configurationError("unsupported", "Host does not support configuration changes")
		case "bad_request":
			return configurationError("invalid_config", "Host rejected model or reasoning configuration")
		}
	}
	return configurationError("upstream_error", "Host could not confirm configuration; read session state before retrying")
}
