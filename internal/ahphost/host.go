// Package ahphost is a small, agent-agnostic Agent Host Protocol server core.
//
// It owns the authoritative state of the root, session and chat channels,
// applies every action through the official AHP reducers, assigns server
// sequence numbers, keeps a replay buffer for `reconnect`, and broadcasts
// action envelopes to subscribed connections.
//
// Everything that touches state runs under one mutex. Methods whose names end
// in Locked must be called with that mutex held (from a Backend callback or
// inside Host.Do).
//
// See https://microsoft.github.io/agent-host-protocol/specification/overview
package ahphost

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// URI is an AHP channel URI.
type URI = ahptypes.URI

const (
	RootURI         = ahptypes.RootResourceURI
	sessionScheme   = "ahp-session:/"
	chatScheme      = "ahp-chat:/"
	changesetScheme = "ahp-changeset:/"
)

// ToolPermissionKindMetaKey carries the ACP kind of an AHP tool confirmation.
const ToolPermissionKindMetaKey = "perch.toolPermissionKind"

// Kind is a channel kind.
type Kind int

const (
	KindUnknown Kind = iota
	KindRoot
	KindSession
	KindChat
	KindChangeset
)

// KindOf classifies a channel URI.
func KindOf(uri URI) Kind {
	switch {
	case uri == RootURI:
		return KindRoot
	case strings.HasPrefix(uri, sessionScheme):
		return KindSession
	case strings.HasPrefix(uri, chatScheme):
		return KindChat
	case strings.HasPrefix(uri, changesetScheme):
		return KindChangeset
	}
	return KindUnknown
}

// SessionURI builds `ahp-session:/<id>`.
func SessionURI(id string) URI { return sessionScheme + id }

// ChatURI builds `ahp-chat:/<id>`.
func ChatURI(id string) URI { return chatScheme + id }

// ChangesetURI builds the session-wide changeset channel.
func ChangesetURI(id string) URI { return changesetScheme + id }

// SessionID extracts the id of a session URI.
func SessionID(uri URI) (string, bool) { return singleSegment(uri, sessionScheme) }

// ChatID extracts the id of a chat URI.
func ChatID(uri URI) (string, bool) { return singleSegment(uri, chatScheme) }

func singleSegment(uri, scheme string) (string, bool) {
	if !strings.HasPrefix(uri, scheme) {
		return "", false
	}
	id := uri[len(scheme):]
	if id == "" || strings.ContainsAny(id, "/?#") {
		return "", false
	}
	return id, true
}

// Backend is what a concrete agent integration plugs into the host. Every
// method is called with the host mutex held and must not block.
type Backend interface {
	// CreateSession handles `createSession`. It must create the session and
	// chat channels (Host.CreateSessionLocked / CreateChatLocked) before
	// returning, and start any slow backend work asynchronously.
	CreateSession(params ahptypes.CreateSessionParams) error
	// DisposeSession handles `disposeSession`.
	DisposeSession(session URI, fromVSCode bool) error
	// ListSessions returns the session catalogue.
	ListSessions() []ahptypes.SessionSummary
	// ValidateClientAction returns a rejection reason, or "" to accept. Called
	// after the generic checks and before the action is reduced.
	ValidateClientAction(channel URI, action ahptypes.StateAction, clientID string) string
	// AfterClientAction runs after an accepted client action was reduced and
	// broadcast.
	AfterClientAction(channel URI, action ahptypes.StateAction, clientID string)
	// Completions answers `completions` for a chat.
	Completions(params ahptypes.CompletionsParams) ahptypes.CompletionsResult
	// ResolveSessionConfig answers `resolveSessionConfig`.
	ResolveSessionConfig(params ahptypes.ResolveSessionConfigParams) ahptypes.ResolveSessionConfigResult
}

// Options configures a Host.
type Options struct {
	ServerName       string
	ServerVersion    string
	DefaultDirectory URI
	// ReplayCapacity bounds the reconnect replay buffer (default 4096).
	ReplayCapacity int
	// Resources serves the `resource*` commands; nil disables them.
	Resources ResourceHandler
	Logf      func(format string, args ...any)
	Debug     bool
	// ClientToolsExecutable is the perch executable used for private agent
	// adapters. Empty uses the current executable (the CLI's default).
	ClientToolsExecutable string
}

// Host is the AHP server state machine.
type Host struct {
	mu sync.Mutex

	opts    Options
	backend Backend

	seq int64
	// Snapshot replacements cannot be reconstructed from older action replay.
	snapshotFloor int64
	// replay is a ring buffer of committed envelopes. They are stored as
	// JSON because reducers keep pointers from actions (a response part is
	// appended to state as-is and later deltas grow it in place).
	replay []replayEntry
	head   int
	filled bool

	root             *ahptypes.RootState
	sessions         map[URI]*ahptypes.SessionState
	chats            map[URI]*ahptypes.ChatState
	changesets       map[URI]*ahptypes.ChangesetState
	contents         map[URI]map[URI]storedContent // immutable temporary files, owned by a changeset
	contentDirs      map[URI]string
	messageResources map[URI]messageResource

	conns        map[*Conn]struct{}
	knownClients map[string]bool
	toolServices map[URI]*toolService
	toolCalls    map[string]*clientToolCall
}

// New creates a host. Call SetBackend before serving connections.
func New(opts Options, agents []ahptypes.AgentInfo) *Host {
	if opts.ReplayCapacity <= 0 {
		opts.ReplayCapacity = 4096
	}
	if opts.Logf == nil {
		opts.Logf = log.Printf
	}
	if agents == nil {
		agents = []ahptypes.AgentInfo{}
	}
	zero := int64(0)
	return &Host{
		opts:             opts,
		replay:           make([]replayEntry, opts.ReplayCapacity),
		root:             &ahptypes.RootState{Agents: agents, ActiveSessions: &zero},
		sessions:         map[URI]*ahptypes.SessionState{},
		chats:            map[URI]*ahptypes.ChatState{},
		changesets:       map[URI]*ahptypes.ChangesetState{},
		contents:         map[URI]map[URI]storedContent{},
		contentDirs:      map[URI]string{},
		messageResources: map[URI]messageResource{},
		conns:            map[*Conn]struct{}{},
		knownClients:     map[string]bool{},
		toolServices:     map[URI]*toolService{},
		toolCalls:        map[string]*clientToolCall{},
	}
}

// SetBackend installs the agent integration.
func (h *Host) SetBackend(b Backend) { h.backend = b }

// Do runs fn with the host mutex held.
func (h *Host) Do(fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	fn()
}

func (h *Host) logf(format string, args ...any) { h.opts.Logf(format, args...) }

func (h *Host) debugf(format string, args ...any) {
	if h.opts.Debug {
		h.opts.Logf(format, args...)
	}
}

// ── State access (Locked) ───────────────────────────────────────────────

// RootLocked returns the live root state.
func (h *Host) RootLocked() *ahptypes.RootState { return h.root }

// UpdateActiveSessionsLocked counts sessions across all agent backends.
func (h *Host) UpdateActiveSessionsLocked() {
	h.DispatchLocked(RootURI, ahptypes.StateAction{Value: &ahptypes.RootActiveSessionsChangedAction{
		Type: ahptypes.ActionTypeRootActiveSessionsChanged, ActiveSessions: int64(len(h.sessions)),
	}})
}

// SessionLocked returns the live state of a session channel.
func (h *Host) SessionLocked(uri URI) *ahptypes.SessionState { return h.sessions[uri] }

// ChatLocked returns the live state of a chat channel.
func (h *Host) ChatLocked(uri URI) *ahptypes.ChatState { return h.chats[uri] }

// ChangesetLocked returns the live state of a changeset channel.
func (h *Host) ChangesetLocked(uri URI) *ahptypes.ChangesetState { return h.changesets[uri] }

// CreateSessionLocked registers a session channel.
func (h *Host) CreateSessionLocked(uri URI, state *ahptypes.SessionState) {
	h.sessions[uri] = state
}

// CreateChatLocked registers a chat channel.
func (h *Host) CreateChatLocked(uri URI, state *ahptypes.ChatState) {
	h.chats[uri] = state
}

// PublishChatSnapshotLocked installs a rebuilt chat without replaying its
// history as live deltas. Existing subscribers receive a replacement snapshot;
// reconnects from before this boundary must resnapshot rather than replay.
func (h *Host) PublishChatSnapshotLocked(uri URI, state *ahptypes.ChatState) {
	h.chats[uri] = state
	h.seq++
	h.snapshotFloor = h.seq
	if snap, err := h.snapshotLocked(uri); err == nil {
		h.NotifyLocked(uri, "channel/snapshot", map[string]any{"snapshot": snap})
	}
}

// CreateChangesetLocked registers a changeset channel.
func (h *Host) CreateChangesetLocked(uri URI, state *ahptypes.ChangesetState) {
	h.changesets[uri] = state
	h.contents[uri] = map[URI]storedContent{}
}

// DeleteChannelLocked removes a channel and drops its
// subscriptions.
func (h *Host) DeleteChannelLocked(uri URI) {
	if KindOf(uri) == KindSession {
		h.CloseClientToolsLocked(uri)
	} else {
		h.cancelClientToolsLocked("", uri, "")
	}
	delete(h.sessions, uri)
	delete(h.chats, uri)
	h.pruneMessageResourcesLocked()
	delete(h.changesets, uri)
	h.releaseContentsLocked(uri)
	for c := range h.conns {
		delete(c.subs, uri)
	}
}

func (h *Host) hasChannelLocked(uri URI) bool {
	switch KindOf(uri) {
	case KindRoot:
		return true
	case KindSession:
		return h.sessions[uri] != nil
	case KindChat:
		return h.chats[uri] != nil
	case KindChangeset:
		return h.changesets[uri] != nil
	}
	return false
}

// snapshotLocked serializes a channel's state now. The state is marshaled
// under the lock so later mutation cannot race the write.
func (h *Host) snapshotLocked(uri URI) (*rawSnapshot, error) {
	var state any
	switch KindOf(uri) {
	case KindRoot:
		state = h.root
	case KindSession:
		if s := h.sessions[uri]; s != nil {
			state = s
		}
	case KindChat:
		if c := h.chats[uri]; c != nil {
			state = c
		}
	case KindChangeset:
		state = h.changesets[uri]
		if h.changesets[uri] == nil {
			state = nil
		}
	}
	if state == nil {
		return nil, fmt.Errorf("unknown channel %s", uri)
	}
	b, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	return &rawSnapshot{Resource: uri, State: b, FromSeq: h.seq}, nil
}

type rawSnapshot struct {
	Resource URI             `json:"resource"`
	State    json.RawMessage `json:"state"`
	FromSeq  int64           `json:"fromSeq"`
}

// ── Actions ─────────────────────────────────────────────────────────────

func (h *Host) reduceLocked(channel URI, action ahptypes.StateAction) ahp.ReduceOutcome {
	switch KindOf(channel) {
	case KindRoot:
		return ahp.ApplyActionToRoot(h.root, action)
	case KindSession:
		if s := h.sessions[channel]; s != nil {
			return ahp.ApplyActionToSession(s, action)
		}
	case KindChat:
		if c := h.chats[channel]; c != nil {
			return ahp.ApplyActionToChat(c, action)
		}
	case KindChangeset:
		if c := h.changesets[channel]; c != nil {
			return ahp.ApplyActionToChangeset(c, action)
		}
	}
	return ahp.ReduceOutcomeOutOfScope
}

// DispatchLocked applies a host-originated action, sequences it and
// broadcasts it to subscribers of the channel.
func (h *Host) DispatchLocked(channel URI, action ahptypes.StateAction) {
	if !h.hasChannelLocked(channel) {
		h.debugf("dropping server action %s for unknown channel %s", ActionType(action), channel)
		return
	}
	if reason := validateReducerInput(action); reason != "" {
		h.logf("dropping invalid server action %s on %s: %s", ActionType(action), channel, reason)
		return
	}
	h.beforeToolActionLocked(channel, action)
	h.reduceLocked(channel, action)
	h.commitLocked(ahptypes.ActionEnvelope{Channel: channel, Action: action})
}

type replayEntry struct {
	seq     int64
	channel URI
	raw     json.RawMessage
}

func (h *Host) commitLocked(env ahptypes.ActionEnvelope) {
	h.seq++
	env.ServerSeq = h.seq
	raw, err := json.Marshal(env)
	if err != nil {
		h.logf("marshal action envelope: %v", err)
		return
	}
	h.replay[h.head] = replayEntry{seq: env.ServerSeq, channel: env.Channel, raw: raw}
	h.head = (h.head + 1) % len(h.replay)
	if h.head == 0 {
		h.filled = true
	}
	if h.opts.Debug {
		h.logf("→ %s %s seq=%d", env.Channel, ActionType(env.Action), env.ServerSeq)
	}
	h.broadcastLocked(env.Channel, "action", json.RawMessage(raw))
}

// NotifyLocked sends a protocol notification (e.g. root/sessionAdded) to
// every subscriber of channel.
func (h *Host) NotifyLocked(channel URI, method string, params map[string]any) {
	params["channel"] = channel
	h.broadcastLocked(channel, method, params)
}

func (h *Host) broadcastLocked(channel URI, method string, params any) {
	msg, err := json.Marshal(notification{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		h.logf("marshal %s: %v", method, err)
		return
	}
	for c := range h.conns {
		if _, ok := c.subs[channel]; ok {
			c.send(msg)
		}
	}
}

// canReplayFromLocked reports whether every action after seq is still buffered.
func (h *Host) canReplayFromLocked(seq int64) bool {
	if seq > h.seq || seq < h.snapshotFloor || seq < 0 {
		return false
	}
	if !h.filled {
		return true
	}
	oldest := h.replay[h.head].seq
	return seq+1 >= oldest
}

func (h *Host) replayFromLocked(seq int64, subs map[URI]struct{}) []json.RawMessage {
	out := []json.RawMessage{}
	n := len(h.replay)
	start, count := 0, h.head
	if h.filled {
		start, count = h.head, n
	}
	for i := 0; i < count; i++ {
		e := h.replay[(start+i)%n]
		if e.seq <= seq {
			continue
		}
		if _, ok := subs[e.channel]; ok {
			out = append(out, e.raw)
		}
	}
	return out
}

// ── Helpers ─────────────────────────────────────────────────────────────

// ActionType returns the wire `type` of an action.
func ActionType(a ahptypes.StateAction) string {
	b, _ := json.Marshal(a)
	var head struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(b, &head)
	return head.Type
}
