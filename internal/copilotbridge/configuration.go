package copilotbridge

import (
	"context"
	"errors"
	"time"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/dariopb/zot-ahp/internal/copilotacp"
)

func configError(code, message string) error {
	return &bridge.ConfigurationError{Code: code, Message: message}
}

// ACP has no atomic model-and-effort update. Keep model selection on the
// existing turn path and admit only one advertised session setting here.
func (b *Bridge) ConfigureManagementSession(ctx context.Context, id string, p bridge.SessionConfig) (bridge.ManagedSession, error) {
	if p.Model != nil || p.Provider != nil {
		return bridge.ManagedSession{}, configError("unsupported", "Select Copilot models per message; atomic model and reasoning changes are not supported")
	}
	if err := p.Validate(); err != nil {
		return bridge.ManagedSession{}, configError("invalid_config", err.Error())
	}
	requested, setting := p.Reasoning, "reasoning"
	if p.Permissions != nil {
		requested, setting = p.Permissions, "permissions"
	}
	value := *requested
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	type outcome struct {
		session bridge.ManagedSession
		err     error
	}
	result := make(chan outcome, 1)
	var admission error
	b.host.Do(func() {
		s := b.sessions[ahphost.SessionURI(id)]
		if s == nil || s.disposed {
			admission = configError("not_found", "Session not found")
			return
		}
		if b.closing || !s.ready || s.ctx.Err() != nil {
			admission = configError("unavailable", "Copilot session is not ready")
			return
		}
		chat := b.host.ChatLocked(s.chat)
		if s.busy || s.configuring || chat.ActiveTurn != nil || len(chat.QueuedMessages) > 0 {
			admission = configError("conflict", "Session must be idle before changing configuration")
			return
		}
		option := s.reasoning
		if setting == "permissions" {
			option = s.permissionPolicy
		}
		if option == nil {
			admission = configError("unsupported", "Copilot does not advertise this session setting")
			return
		}
		found := false
		for _, option := range option.Options {
			found = found || option.Value == value
		}
		if !found {
			admission = configError("invalid_config", "Value is not advertised for this session setting")
			return
		}
		configID := option.ID
		s.configuring = true
		job := func() {
			out := outcome{}
			defer func() {
				b.host.Do(func() {
					s.configuring = false
					if !s.disposed && !b.closing {
						b.queue(s)
					}
				})
				result <- out
			}()
			if ctx.Err() != nil {
				out.err = configError("timeout", "Configuration request expired before admission")
				return
			}
			call, cancel := context.WithTimeout(s.ctx, 30*time.Second)
			defer cancel()
			var updated sessionResult
			err := s.client.CallAdmitted(call, ctx, "session/set_config_option", map[string]any{"sessionId": s.record.SessionID, "configId": configID, "value": value}, &updated)
			b.host.Do(func() {
				if s.disposed || b.closing {
					out.err = configError("unavailable", "Copilot session closed during configuration")
					return
				}
				if call.Err() != nil {
					out.err = configError("timeout", "Configuration outcome is unknown; reconnect the session before retrying")
					s.ready = false
					b.host.DispatchLocked(s.uri, action("session/creationFailed", map[string]any{"error": map[string]any{"errorType": "connection", "message": "Copilot configuration did not settle; session stopped"}}))
					s.cancel()
					return
				}
				if err != nil {
					out.err = configError("upstream_error", "Copilot could not confirm session configuration; read session state before retrying")
					var rpc *copilotacp.RPCError
					if errors.As(err, &rpc) {
						switch rpc.Code {
						case -32602:
							out.err = configError("invalid_config", "Copilot rejected this setting; check session capabilities and managed policy")
						case -32601:
							out.err = configError("unsupported", "Copilot does not support this session setting")
						}
					}
					return
				}
				if updated.ConfigOptions != nil {
					b.catalog(s, updated)
				}
				current, _, known := reasoningState(s)
				if setting == "permissions" {
					current, _, known = selectState(s.permissionPolicy)
				}
				if !known || current != value {
					out.err = configError("timeout", "Copilot did not confirm the requested setting; read session state before retrying")
					return
				}
				out.session = b.managed(s)
			})
		}
		select {
		case s.commands <- job:
		default:
			s.configuring = false
			admission = configError("unavailable", "Session command queue is full")
		}
	})
	if admission != nil {
		return bridge.ManagedSession{}, admission
	}
	select {
	case out := <-result:
		return out.session, out.err
	case <-ctx.Done():
		return bridge.ManagedSession{}, configError("timeout", "Configuration outcome is unknown; read session state before retrying")
	case <-b.ctx.Done():
		return bridge.ManagedSession{}, configError("unavailable", "Bridge is shutting down")
	}
}
