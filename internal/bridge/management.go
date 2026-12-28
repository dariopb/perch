package bridge

import (
	"encoding/json"
	"sort"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// ManagedConnections counts AHP transports subscribed to a session, its chat,
// or its changeset (each transport counted once). TUI is unknown: continuous
// hosts do not currently expose per-conversation connection presence.
type ManagedConnections struct {
	AHP int  `json:"ahp"`
	TUI *int `json:"tui"`
}

// ManagedSession is a detached management snapshot; it never contains tokens.
type ManagedSession struct {
	Agent          string                     `json:"agent"`
	ID             string                     `json:"id"`
	Resource       ahphost.URI                `json:"resource"`
	Title          string                     `json:"title"`
	Status         ahptypes.SessionStatus     `json:"status"`
	Lifecycle      ahptypes.SessionLifecycle  `json:"lifecycle"`
	CWD            string                     `json:"cwd"`
	CreatedAt      string                     `json:"createdAt"`
	ModifiedAt     string                     `json:"modifiedAt"`
	Managed        bool                       `json:"managed"`
	Starting       bool                       `json:"starting"`
	Connected      bool                       `json:"connected"`
	Endpoint       string                     `json:"endpoint,omitempty"`
	ConversationID string                     `json:"conversationId,omitempty"`
	AttachCommand  string                     `json:"attachCommand,omitempty"`
	Connections    ManagedConnections         `json:"connections"`
	Model          *ahptypes.SessionModelInfo `json:"model,omitempty"`
	Capabilities   *ModelCapabilities         `json:"capabilities,omitempty"`
	Reasoning      string                     `json:"reasoning"`
	Permissions    *string                    `json:"permissions,omitempty"`
	// Backends without a running reasoning snapshot omit it rather than report off.
	ReasoningUnknown bool               `json:"-"`
	Usage            *zotrpc.Accounting `json:"usage,omitempty"`
}

func (m ManagedSession) MarshalJSON() ([]byte, error) {
	type plain ManagedSession
	if !m.ReasoningUnknown {
		return json.Marshal(plain(m))
	}
	return json.Marshal(struct {
		plain
		Reasoning *string `json:"reasoning,omitempty"`
	}{plain: plain(m)})
}

func (b *Bridge) managementSessionLocked(s *session) ManagedSession {
	sum := b.summaryLocked(s)
	id, _ := ahphost.SessionID(s.uri)
	m := ManagedSession{
		ID: id, Agent: Provider, Resource: s.uri, Title: sum.Title, Status: sum.Status,
		Lifecycle: b.host.SessionLocked(s.uri).Lifecycle, CWD: s.cwd,
		CreatedAt: s.createdAt, ModifiedAt: sum.ModifiedAt,
		Managed: b.opts.Endpoint == "", Starting: s.starting,
		ConversationID: s.conversation,
		Connections:    ManagedConnections{AHP: b.host.ConnectionCountLocked(s.uri, s.chat, s.changeset)},
	}
	m.Model, m.Capabilities = b.currentModelLocked(s)
	m.Reasoning = s.reasoning
	if s.accounting != nil {
		copy := *s.accounting
		m.Usage = &copy
	}
	if s.zot != nil {
		select {
		case <-s.zot.Done():
		default:
			m.Connected = true
		}
		if c, ok := s.zot.(*zotcontinuous.Client); ok && m.Connected {
			m.Endpoint, m.ConversationID = c.Endpoint(), c.ConversationID()
			m.AttachCommand = b.attachCommand(s.cwd, m.Endpoint, m.ConversationID)
		}
	}
	return m
}

func (b *Bridge) ManagementSessions() []ManagedSession {
	out := []ManagedSession{}
	b.host.Do(func() {
		for _, s := range b.sessions {
			out = append(out, b.managementSessionLocked(s))
		}
	})
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (b *Bridge) ManagementSession(id string) (ManagedSession, bool) {
	var out ManagedSession
	var found bool
	b.host.Do(func() {
		if s := b.sessions[ahphost.SessionURI(id)]; s != nil {
			out, found = b.managementSessionLocked(s), true
		}
	})
	return out, found
}

// StopManagementSession removes the AHP session, stopping its owned host or
// merely detaching from an external one. Active owned work is interrupted.
func (b *Bridge) StopManagementSession(id string) bool {
	var stopped bool
	b.host.Do(func() {
		stopped = b.DisposeSession(ahphost.SessionURI(id), false) == nil
	})
	return stopped
}

func (b *Bridge) ManagementConnections() int {
	var n int
	b.host.Do(func() { n = b.host.ConnectionCountLocked() })
	return n
}
