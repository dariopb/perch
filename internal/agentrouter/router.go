// Package agentrouter multiplexes agent backends behind one AHP state machine.
package agentrouter

import (
	"context"
	"sort"
	"strings"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type Backend interface {
	ahphost.Backend
	ManagementSessions() []bridge.ManagedSession
	ManagementSession(string) (bridge.ManagedSession, bool)
	StopManagementSession(string) bool
	Shutdown()
	RestoreSessions() (int, error)
}
type Router struct {
	host            *ahphost.Host
	backends        map[string]Backend
	providers       []string
	defaultProvider string
}

func New(host *ahphost.Host, backends map[string]Backend, defaultProvider string) *Router {
	r := &Router{host: host, backends: backends, defaultProvider: defaultProvider}
	for p := range backends {
		r.providers = append(r.providers, p)
	}
	sort.Strings(r.providers)
	host.SetBackend(r)
	return r
}
func (r *Router) provider(p *string) string {
	if p == nil || *p == "" {
		return r.defaultProvider
	}
	return *p
}

// Called only under the host lock. Derive chat ownership from the authoritative
// session catalogue, so child chats and globally client-supplied IDs cannot collide.
func (r *Router) owner(channel string) Backend {
	if st := r.host.SessionLocked(channel); st != nil {
		return r.backends[st.Provider]
	}
	if strings.HasPrefix(channel, "ahp-changeset:/") {
		id := strings.TrimPrefix(channel, "ahp-changeset:/")
		if st := r.host.SessionLocked(ahphost.SessionURI(id)); st != nil {
			return r.backends[st.Provider]
		}
	}
	for _, p := range r.providers {
		b := r.backends[p]
		for _, s := range b.ListSessions() {
			for _, ch := range s.Chats {
				if ch.Resource == channel {
					return b
				}
			}
		}
	}
	return nil
}
func (r *Router) CreateSession(p ahptypes.CreateSessionParams) error {
	if r.host.SessionLocked(p.Channel) != nil {
		return ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "Session already exists")
	}
	provider := r.provider(p.Provider)
	b := r.backends[provider]
	if b == nil {
		return ahphost.Errorf(ahptypes.ErrorCodeProviderNotFound, "Unknown provider: "+provider)
	}
	p.Provider = &provider
	return b.CreateSession(p)
}
func (r *Router) DisposeSession(uri string, vs bool) error {
	b := r.owner(uri)
	if b == nil {
		return ahphost.Errorf(ahptypes.ErrorCodeNotFound, "Session not found")
	}
	return b.DisposeSession(uri, vs)
}
func (r *Router) ListSessions() []ahptypes.SessionSummary {
	out := []ahptypes.SessionSummary{}
	for _, p := range r.providers {
		out = append(out, r.backends[p].ListSessions()...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Resource < out[j].Resource })
	return out
}
func (r *Router) ValidateClientAction(channel string, a ahptypes.StateAction, id string) string {
	if channel == ahphost.RootURI {
		if _, ok := a.Value.(*ahptypes.RootConfigChangedAction); ok {
			return ""
		}
		return "Root action is unsupported"
	}
	if b := r.owner(channel); b != nil {
		return b.ValidateClientAction(channel, a, id)
	}
	return "No agent owns this channel"
}
func (r *Router) AfterClientAction(channel string, a ahptypes.StateAction, id string) {
	if b := r.owner(channel); b != nil {
		b.AfterClientAction(channel, a, id)
	}
}
func (r *Router) Completions(p ahptypes.CompletionsParams) ahptypes.CompletionsResult {
	if b := r.owner(p.Channel); b != nil {
		return b.Completions(p)
	}
	return ahptypes.CompletionsResult{}
}
func (r *Router) ResolveSessionConfig(p ahptypes.ResolveSessionConfigParams) ahptypes.ResolveSessionConfigResult {
	if b := r.backends[r.provider(p.Provider)]; b != nil {
		return b.ResolveSessionConfig(p)
	}
	return ahptypes.ResolveSessionConfigResult{}
}
func (r *Router) InvokeChangesetOperation(p ahptypes.InvokeChangesetOperationParams) (ahptypes.InvokeChangesetOperationResult, error) {
	if b, ok := r.owner(p.Channel).(interface {
		InvokeChangesetOperation(ahptypes.InvokeChangesetOperationParams) (ahptypes.InvokeChangesetOperationResult, error)
	}); ok {
		return b.InvokeChangesetOperation(p)
	}
	return ahptypes.InvokeChangesetOperationResult{}, ahphost.Errorf(ahptypes.ErrorCodeMethodNotFound, "Agent does not support changeset operations")
}
func (r *Router) FetchTurns(ctx context.Context, p ahptypes.FetchTurnsParams) error {
	var backend Backend
	r.host.Do(func() { backend = r.owner(p.Channel) })
	if b, ok := backend.(interface {
		FetchTurns(context.Context, ahptypes.FetchTurnsParams) error
	}); ok {
		return b.FetchTurns(ctx, p)
	}
	return ahphost.Errorf(ahptypes.ErrorCodeMethodNotFound, "Agent does not support paginated history")
}
func (r *Router) ManagementSessions() []bridge.ManagedSession {
	out := []bridge.ManagedSession{}
	for _, p := range r.providers {
		out = append(out, r.backends[p].ManagementSessions()...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
func (r *Router) ManagementSession(id string) (bridge.ManagedSession, bool) {
	for _, p := range r.providers {
		if s, ok := r.backends[p].ManagementSession(id); ok {
			return s, true
		}
	}
	return bridge.ManagedSession{}, false
}
func (r *Router) StopManagementSession(id string) bool {
	var b Backend
	r.host.Do(func() { b = r.owner(ahphost.SessionURI(id)) })
	return b != nil && b.StopManagementSession(id)
}
func (r *Router) ManagementConnections() int {
	n := 0
	r.host.Do(func() { n = r.host.ConnectionCountLocked() })
	return n
}
func (r *Router) ConfigureManagementSession(ctx context.Context, id string, p bridge.SessionConfig) (bridge.ManagedSession, error) {
	var backend Backend
	r.host.Do(func() { backend = r.owner(ahphost.SessionURI(id)) })
	if backend == nil {
		return bridge.ManagedSession{}, &bridge.ConfigurationError{Code: "not_found", Message: "Session not found"}
	}
	if b, ok := backend.(interface {
		ConfigureManagementSession(context.Context, string, bridge.SessionConfig) (bridge.ManagedSession, error)
	}); ok {
		return b.ConfigureManagementSession(ctx, id, p)
	}
	return bridge.ManagedSession{}, &bridge.ConfigurationError{Code: "unsupported", Message: "Agent configuration unsupported"}
}
func (r *Router) RestoreSessions() (int, error) {
	n := 0
	for _, p := range r.providers {
		count, err := r.backends[p].RestoreSessions()
		n += count
		if err != nil {
			return n, err
		}
	}
	return n, nil
}
func (r *Router) Shutdown() {
	for _, p := range r.providers {
		r.backends[p].Shutdown()
	}
}
