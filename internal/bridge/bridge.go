// Package bridge serves zot sessions over the Agent Host Protocol.
//
// Each AHP session has a main chat backed by a private continuous host or a
// connection to an externally owned host. Client turns are reduced first,
// then admitted to the continuous conversation. Committed host changes and
// live previews become host-originated AHP actions through turnMapper.
// Legacy subprocess RPC remains available internally for compatibility tests.
package bridge

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dariopb/zot-ahp/internal/agentusage"
	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// Provider is the AHP agent provider id this host advertises.
const Provider = "zot"

const (
	newSessionTitle = "New Session"
	// ReasoningKey is the model config key carrying zot's reasoning level.
	ReasoningKey       = "reasoning"
	statusActivityMask = ahptypes.SessionStatus(0x1f)
)

var reasoningLevels = []string{"off", "minimum", "low", "medium", "high", "xhigh", "max"}

// Options configures the bridge.
type Options struct {
	// AgentName is the advertised display name; empty defaults to "zot".
	// The stable protocol provider ID remains "zot".
	AgentName string
	// Zot configures managed hosts. CWD is overwritten per session.
	Zot zotrpc.Options
	// SequentialTools opts managed conversations out of the parallel default.
	// External conversations retain their host's scheduling policy.
	SequentialTools bool
	// Endpoint selects an existing continuous host. Empty starts an owned host
	// per AHP session. Workspace/Conversation select an external conversation.
	Endpoint, EndpointToken, EndpointTokenFile, EndpointTLSCA string
	Workspace, Conversation                                   string
	// LegacyRPC is reserved for compatibility tests of the old RPC mapper.
	LegacyRPC bool
	// RPCToken, if set, is passed to zot as ZOTCORE_RPC_TOKEN and sent in hello.
	RPCToken string
	// DefaultCWD is used when createSession names no working directory.
	DefaultCWD string
	// SessionsDir enables durable owned continuous sessions; empty is ephemeral.
	// The caller must hold an exclusive lock on it before New/RestoreSessions
	// and through Shutdown; registry loading also removes orphaned stores.
	SessionsDir string
	// AttachmentDir is stable storage for AHP-only message metadata when
	// attaching to external hosts. Managed stores supply their own default.
	AttachmentDir string
	// DefaultModel and DefaultReasoning seed new chats' model picker.
	DefaultModel     string
	DefaultReasoning string
	Logf             func(format string, args ...any)
}

type session struct {
	uri, chat    ahphost.URI
	changeset    ahphost.URI
	baseline     *fileSnapshot
	current      *fileSnapshot // last successfully published snapshot
	refreshing   bool
	refreshAgain bool
	cwd          string
	createdAt    string

	zot           agentClient
	starting      bool
	startupCancel context.CancelFunc
	gen           int // incremented per zot process, so stale event loops are ignored

	model, reasoning string // what zot is currently set to
	provider         string
	accounting       *zotrpc.Accounting
	contextUsage     *agentusage.ContextUsage
	configuring      bool
	configRevision   uint64
	models           []zotrpc.Model // catalogue from this session's host
	draftModel       string         // last model selected in the client draft

	mapper             *turnMapper // the turn being streamed, nil when idle
	children           map[string]*childView
	attachmentRequests map[string]string
	draining           bool     // a cancelled turn is still winding down in zot
	deferred           []func() // work waiting for zot to be up or idle

	cmds chan func() // serialized calls into zot

	published *ahptypes.SessionSummary
	disposed  bool

	record              *sessionRecord
	store, conversation string
	starts              sync.WaitGroup
	clients             []agentClient // all returned hosts, including failed/stale startups
}

// Bridge implements ahphost.Backend for zot.
type Bridge struct {
	host        *ahphost.Host
	opts        Options
	sessions    map[ahphost.URI]*session
	turnSeq     atomic.Int64
	closing     bool
	ctx         context.Context
	cancel      context.CancelFunc
	starts      sync.WaitGroup
	histories   map[ahphost.URI]*historyState
	cleanups    sync.WaitGroup           // explicit deletion, including cancelled startups
	registryDir string                   // absolute durable registry directory, under host lock
	records     map[string]sessionRecord // includes records not yet restored
	restoring   *sessionRecord           // only set under host.Do around CreateSession
}

// New wires a bridge into host.
func New(host *ahphost.Host, opts Options) *Bridge {
	if opts.AgentName == "" {
		opts.AgentName = "zot"
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &Bridge{host: host, opts: opts, sessions: map[ahphost.URI]*session{}, histories: map[ahphost.URI]*historyState{}, ctx: ctx, cancel: cancel}
	host.SetBackend(b)
	host.Do(func() {
		for i := range host.RootLocked().Agents {
			if host.RootLocked().Agents[i].Provider == Provider {
				host.RootLocked().Agents[i].DisplayName = opts.AgentName
			}
		}
	})
	return b
}

func (b *Bridge) logf(format string, args ...any) { b.opts.Logf(format, args...) }

func now() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

// ── Agent info ──────────────────────────────────────────────────────────

// Probe starts a throwaway `zot rpc` to discover the configured provider,
// model and model catalogue.
func Probe(ctx context.Context, opts zotrpc.Options, token string) (zotrpc.State, []zotrpc.Model, error) {
	var st zotrpc.State
	if token != "" {
		opts.Env = append(opts.Env, "ZOTCORE_RPC_TOKEN="+token)
	}
	c, err := zotrpc.Start(opts)
	if err != nil {
		return st, nil, err
	}
	defer c.Close()
	go func() {
		for range c.Events() {
		}
	}()
	if err := c.Hello(ctx, token); err != nil {
		return st, nil, err
	}
	if st, err = c.GetState(ctx); err != nil {
		return st, nil, err
	}
	models, err := c.GetModels(ctx)
	return st, models, err
}

func reasoningSchema(def string) *ahptypes.ConfigSchema {
	if def == "" {
		def = "off"
	}
	d, _ := json.Marshal(def)
	raw := json.RawMessage(d)
	enum := make([]json.RawMessage, len(reasoningLevels))
	labels := make([]string, len(reasoningLevels))
	for i, l := range reasoningLevels {
		v, _ := json.Marshal(l)
		enum[i] = v
		labels[i] = strings.ToUpper(l[:1]) + l[1:]
	}
	desc := "How much reasoning effort the model spends before answering."
	return &ahptypes.ConfigSchema{Type: "object", Properties: map[string]ahptypes.ConfigPropertySchema{
		ReasoningKey: {Type: "string", Title: "Reasoning", Description: &desc, Default: &raw, Enum: enum, EnumLabels: labels},
	}}
}

// AgentInfo builds the single agent this host advertises.
func AgentInfo(st zotrpc.State, models []zotrpc.Model) ahptypes.AgentInfo {
	seen := map[string]bool{}
	var list []ahptypes.SessionModelInfo
	add := func(m zotrpc.Model) {
		if m.ID == "" || seen[m.ID] {
			return
		}
		seen[m.ID] = true
		list = append(list, modelInfo(m, st.Reasoning))
	}
	// The configured model first, so it is the natural default.
	for _, m := range models {
		if m.ID == st.Model {
			add(m)
		}
	}
	if st.Model != "" && !seen[st.Model] {
		add(zotrpc.Model{ID: st.Model, Provider: st.Provider})
	}
	for _, m := range models {
		add(m)
	}
	if list == nil {
		list = []ahptypes.SessionModelInfo{}
	}
	desc := "zot coding agent"
	if st.Provider != "" {
		desc += " (" + st.Provider + ")"
	}
	return ahptypes.AgentInfo{
		Provider:    Provider,
		DisplayName: "zot",
		Description: desc,
		Models:      list,
		// zot resolves provider credentials itself.
		ProtectedResources: []ahptypes.ProtectedResourceMetadata{},
	}
}

// ── Catalogue ───────────────────────────────────────────────────────────

func (b *Bridge) summaryLocked(s *session) ahptypes.SessionSummary {
	st := b.host.SessionLocked(s.uri)
	chat := b.host.ChatLocked(s.chat)
	sum := ahptypes.SessionSummary{
		Resource:           s.uri,
		Provider:           Provider,
		Title:              st.Title,
		Status:             st.Status,
		CreatedAt:          s.createdAt,
		ModifiedAt:         s.createdAt,
		WorkingDirectories: st.WorkingDirectories,
		DefaultChat:        st.DefaultChat,
	}
	if chat != nil {
		sum.Status = (st.Status &^ statusActivityMask) | (chat.Status & statusActivityMask)
		sum.ModifiedAt = chat.ModifiedAt
		for _, summary := range st.Chats {
			if c := b.host.ChatLocked(summary.Resource); c != nil {
				status := c.Status
				sum.Chats = append(sum.Chats, ahptypes.SessionChatSummary{Resource: c.Resource, Title: summary.Title, Status: &status, Origin: c.Origin, Interactivity: c.Interactivity, Provider: c.Provider})
			}
		}
	}
	return sum
}

// ListSessions implements ahphost.Backend.
func (b *Bridge) ListSessions() []ahptypes.SessionSummary {
	out := make([]ahptypes.SessionSummary, 0, len(b.sessions))
	for _, s := range b.sessions {
		out = append(out, b.summaryLocked(s))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ModifiedAt > out[j].ModifiedAt })
	return out
}

// publishLocked keeps the session's chat catalogue entry and the root
// catalogue in step with the chat's state.
func (b *Bridge) publishLocked(s *session) {
	if s.disposed {
		return
	}
	st := b.host.SessionLocked(s.uri)
	chat := b.host.ChatLocked(s.chat)
	if st == nil || chat == nil {
		return
	}
	if err := b.persistSessionLocked(s); err != nil {
		b.logf("session %s: persist metadata: %v", s.uri, err)
	}
	if len(st.Chats) > 0 {
		prev := st.Chats[0]
		cur := chatSummaryOf(chat)
		// The session's main chat is named after the session: AHP has no
		// chat rename action, and VS Code renames a chat via its session.
		cur.Title = st.Title
		if prev.Activity != nil && cur.Activity == nil {
			// A partial update cannot clear an optional field; upsert instead.
			b.host.DispatchLocked(s.uri, act(&ahptypes.SessionChatAddedAction{Summary: cur}))
		} else {
			var ch ahptypes.PartialChatSummary
			changed := false
			if prev.Title != cur.Title {
				ch.Title, changed = &cur.Title, true
			}
			if prev.Status != cur.Status {
				ch.Status, changed = &cur.Status, true
			}
			if !eqStr(prev.Activity, cur.Activity) {
				ch.Activity, changed = cur.Activity, true
			}
			if prev.ModifiedAt != cur.ModifiedAt {
				ch.ModifiedAt, changed = &cur.ModifiedAt, true
			}
			if changed {
				b.host.DispatchLocked(s.uri, act(&ahptypes.SessionChatUpdatedAction{Chat: s.chat, Changes: ch}))
			}
		}
	}

	sum := b.summaryLocked(s)
	if s.published == nil {
		s.published = &sum
		return
	}
	changes := map[string]any{}
	p := s.published
	if p.Title != sum.Title {
		changes["title"] = sum.Title
	}
	if p.Status != sum.Status {
		changes["status"] = sum.Status
	}
	if p.ModifiedAt != sum.ModifiedAt {
		changes["modifiedAt"] = sum.ModifiedAt
	}
	if !reflect.DeepEqual(p.Chats, sum.Chats) {
		changes["chats"] = sum.Chats
	}
	if len(changes) > 0 {
		b.host.NotifyLocked(ahphost.RootURI, "root/sessionSummaryChanged", map[string]any{"session": s.uri, "changes": changes})
	}
	s.published = &sum
}

func chatSummaryOf(c *ahptypes.ChatState) ahptypes.ChatSummary {
	return ahptypes.ChatSummary{
		Resource: c.Resource, Title: c.Title, Status: c.Status, Activity: c.Activity,
		ModifiedAt: c.ModifiedAt, Origin: c.Origin, Interactivity: c.Interactivity, Provider: c.Provider, WorkingDirectories: c.WorkingDirectories,
	}
}

func eqStr(a, b *string) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }

func eqStatus(a, b *ahptypes.SessionStatus) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func (b *Bridge) bumpActiveLocked() {
	b.host.UpdateActiveSessionsLocked()
}

// ── Session lifecycle ───────────────────────────────────────────────────

// ResolveSessionConfig implements ahphost.Backend. zot has nothing to
// configure before a session exists, so the schema is empty.
func (b *Bridge) ResolveSessionConfig(ahptypes.ResolveSessionConfigParams) ahptypes.ResolveSessionConfigResult {
	return ahptypes.ResolveSessionConfigResult{
		Schema: ahptypes.SessionConfigSchema{Type: "object", Properties: map[string]ahptypes.SessionConfigPropertySchema{}},
		Values: map[string]json.RawMessage{},
	}
}

// CreateSession implements ahphost.Backend.
func (b *Bridge) CreateSession(p ahptypes.CreateSessionParams) error {
	if p.ActiveClient != nil && len(p.ActiveClient.Tools) > 0 && b.opts.Endpoint != "" {
		return ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "Client tools require a bridge-managed Zot host")
	}
	if b.closing {
		return fmt.Errorf("bridge is shutting down")
	}
	if b.sessions[p.Channel] != nil {
		return fmt.Errorf("session already exists: %s", p.Channel)
	}
	if b.opts.Endpoint != "" && (b.opts.Conversation != "" || b.opts.Workspace != "") && len(b.sessions) != 0 {
		return ahphost.Errorf(ahptypes.ErrorCodeInvalidRequest, "This external conversation already has an AHP session; reuse it instead of creating another")
	}
	id, ok := ahphost.SessionID(p.Channel)
	if !ok {
		return ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "Not a session URI: "+p.Channel)
	}
	if p.Provider != nil && *p.Provider != "" && *p.Provider != Provider {
		return ahphost.Errorf(ahptypes.ErrorCodeProviderNotFound, "Unknown provider: "+*p.Provider)
	}
	if len(p.WorkingDirectories) > 1 {
		return ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "zot supports one working directory per session")
	}
	cwd := b.opts.DefaultCWD
	if len(p.WorkingDirectories) > 0 {
		path, err := ahphost.FileURIToPath(p.WorkingDirectories[0])
		if err != nil {
			return err
		}
		cwd = path
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "Invalid working directory: "+cwd)
	}
	cwd, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "Cannot resolve working directory: "+err.Error())
	}
	if fi, err := os.Stat(cwd); err != nil || !fi.IsDir() {
		return ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "Not a working directory: "+cwd)
	}

	chatURI := ahphost.ChatURI(id)
	created, title := now(), newSessionTitle
	if b.restoring != nil {
		created, title = b.restoring.CreatedAt, b.restoring.Title
	}
	record, err := b.prepareRecordLocked(id, cwd, title, created)
	if err != nil {
		return fmt.Errorf("persist session %q: %w", id, err)
	}
	dirs := []ahphost.URI{ahphost.PathToFileURI(cwd)}
	b.host.CreateSessionLocked(p.Channel, &ahptypes.SessionState{
		Provider:           Provider,
		Title:              title,
		Status:             ahptypes.SessionStatusIdle,
		Lifecycle:          ahptypes.SessionLifecycleCreating,
		WorkingDirectories: dirs,
		ActiveClients:      []ahptypes.SessionActiveClient{},
		Chats:              []ahptypes.ChatSummary{},
	})
	chat := &ahptypes.ChatState{
		Resource:   chatURI,
		Title:      title,
		Status:     ahptypes.SessionStatusIdle,
		ModifiedAt: created,
		Origin:     &ahptypes.ChatOrigin{Value: &ahptypes.ChatUserOrigin{Kind: ahptypes.ChatOriginKindUser}},
		Turns:      []ahptypes.Turn{},
	}
	if sel := b.defaultSelection(); sel != nil {
		// A client initializes its input (and model picker) from the draft.
		chat.Draft = &ahptypes.Message{Text: "", Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}, Model: sel}
	}
	b.host.CreateChatLocked(chatURI, chat)
	b.host.DispatchLocked(p.Channel, act(&ahptypes.SessionChatAddedAction{Summary: chatSummaryOf(chat)}))
	b.host.DispatchLocked(p.Channel, act(&ahptypes.SessionDefaultChatChangedAction{DefaultChat: &chatURI}))

	s := &session{uri: p.Channel, chat: chatURI, changeset: ahphost.ChangesetURI(id), cwd: cwd, createdAt: created, cmds: make(chan func(), 256), record: record}
	if record != nil {
		s.store = filepath.Join(b.registryDir, "stores", record.StorageID)
		s.conversation = record.ConversationID
	}
	b.host.CreateChangesetLocked(s.changeset, &ahptypes.ChangesetState{Status: ahptypes.ChangesetStatusComputing, Files: []ahptypes.ChangesetFile{}, Operations: changesetOperations()})
	catalogue := []ahptypes.Changeset{{Label: "Session Changes", UriTemplate: s.changeset, ChangeKind: "session"}}
	b.host.DispatchLocked(p.Channel, act(&ahptypes.SessionChangesetsChangedAction{Changesets: catalogue}))
	b.host.DispatchLocked(chatURI, act(&ahptypes.ChatChangesetsChangedAction{Changesets: catalogue}))
	if chat.Draft != nil && chat.Draft.Model != nil {
		s.draftModel = chat.Draft.Model.Id
	}
	b.sessions[p.Channel] = s
	go func() {
		for fn := range s.cmds {
			fn()
		}
	}()

	sum := b.summaryLocked(s)
	s.published = &sum
	b.host.NotifyLocked(ahphost.RootURI, "root/sessionAdded", map[string]any{"summary": sum})
	b.bumpActiveLocked()
	b.logf("session %s created in %s", id, cwd)
	b.startZotLocked(s, true)
	return nil
}

func (b *Bridge) defaultSelection() *ahptypes.ModelSelection {
	if b.opts.DefaultModel == "" {
		return nil
	}
	sel := &ahptypes.ModelSelection{Id: b.opts.DefaultModel}
	if b.opts.DefaultReasoning != "" {
		v, _ := json.Marshal(b.opts.DefaultReasoning)
		sel.Config = map[string]json.RawMessage{ReasoningKey: v}
	}
	return sel
}

// startZotLocked launches the session's zot process in the background.
func (b *Bridge) startZotLocked(s *session, first bool) {
	if b.closing || s.starting || s.zot != nil || s.disposed {
		return
	}
	s.starting = true
	s.gen++
	gen := s.gen
	opts := b.opts.Zot
	opts.CWD = s.cwd
	if b.opts.Endpoint == "" {
		dir, err := b.host.ClientToolsExtensionLocked(s.uri)
		if err != nil {
			s.starting = false
			b.logf("client tool adapter could not start")
			b.host.DispatchLocked(s.uri, act(&ahptypes.SessionCreationFailedAction{Error: ahptypes.ErrorInfo{ErrorType: "connection", Message: "Client tool adapter could not start"}}))
			return
		}
		opts.Args = append(append([]string{}, opts.Args...), "--ext", dir)
	}
	if b.opts.RPCToken != "" {
		opts.Env = append(append([]string{}, opts.Env...), "ZOTCORE_RPC_TOKEN="+b.opts.RPCToken)
	}
	ctx, cancel := context.WithTimeout(b.ctx, 60*time.Second)
	s.startupCancel = cancel
	b.starts.Add(1)
	s.starts.Add(1)
	store, conversation := s.store, s.conversation
	if store == "" && b.opts.Endpoint == "" {
		// Ephemeral owned hosts cannot reuse an exited host's conversation.
		conversation = ""
	}
	go func() {
		defer b.starts.Done()
		defer s.starts.Done()
		defer cancel()
		var baseline *fileSnapshot
		var snapshotErr error
		if first {
			if b.opts.Endpoint != "" && strings.Contains(b.opts.Endpoint, ":") && !filepath.IsAbs(b.opts.Endpoint) {
				snapshotErr = fmt.Errorf("local changesets are unavailable for TCP continuous hosts; the remote filesystem is not exposed by this protocol")
			} else {
				baseline, snapshotErr = scanFiles(s.cwd)
			}
		}
		id, _ := ahphost.SessionID(s.uri)
		c, err := b.openAgent(ctx, opts, id, store, conversation)
		retained := false
		var st zotrpc.State
		var models []zotrpc.Model
		if err == nil {
			err = c.Hello(ctx, b.opts.RPCToken)
			if err == nil {
				st, err = c.GetState(ctx)
			}
			if err == nil {
				var modelErr error
				models, modelErr = c.GetModels(ctx)
				if modelErr != nil {
					b.logf("session %s: could not query model capabilities: %v", s.uri, modelErr)
				}
			}
			if err != nil {
				c.Close()
			}
		}
		b.host.Do(func() {
			if c != nil {
				s.clients = append(s.clients, c)
			}
			if cc, ok := c.(*zotcontinuous.Client); ok && !s.disposed {
				s.conversation = cc.ConversationID()
				if persistErr := b.persistSessionLocked(s); persistErr != nil {
					err = fmt.Errorf("persist conversation ID: %w", persistErr)
					c.Close()
				}
			}
			s.starting = false
			if b.closing || s.disposed || gen != s.gen {
				if err == nil {
					c.Close()
				}
				return
			}
			if first {
				s.baseline = baseline
				s.current = baseline
				if snapshotErr != nil {
					b.changesetErrorLocked(s, snapshotErr)
				} else {
					b.host.DispatchLocked(s.changeset, act(&ahptypes.ChangesetStatusChangedAction{Status: ahptypes.ChangesetStatusReady}))
				}
			}
			if err != nil {
				b.logf("session %s: zot failed to start: %v", s.uri, err)
				if first {
					b.host.DispatchLocked(s.uri, act(&ahptypes.SessionCreationFailedAction{
						Error: ahptypes.ErrorInfo{ErrorType: "backendStartFailed", Message: err.Error()},
					}))
				}
				if s.mapper != nil {
					b.finishTurnLocked(s, s.mapper.fail("zot failed to start: "+err.Error()))
				}
				s.deferred = nil
				return
			}
			s.zot = c
			retained = true
			b.logf("session %s: zot working directory: %s", s.uri, s.cwd)
			s.model, s.reasoning, s.provider = st.Model, st.Reasoning, st.Provider
			s.configRevision = st.Revision
			s.models = models
			b.publishModelsLocked(s)
			b.publishModelStateLocked(s)
			if cc, ok := c.(*zotcontinuous.Client); ok {
				b.logf("session %s: attach a TUI:\n%s", s.uri, b.attachCommand(s.cwd, cc.Endpoint(), cc.ConversationID()))
				if first {
					b.loadHistoryLocked(s, cc)
				}
			}
			go b.eventLoop(s, c, gen)
			if first {
				b.host.DispatchLocked(s.uri, act(&ahptypes.SessionReadyAction{}))
			}
			b.runDeferredLocked(s)
		})
		if !retained && c != nil {
			c.Close()
			if store != "" {
				<-c.Done()
			} else {
				select {
				case <-c.Done():
				case <-time.After(5 * time.Second):
				}
			}
		}
	}()
}

func (b *Bridge) runDeferredLocked(s *session) {
	if s.refreshing || s.draining {
		return
	}
	work := s.deferred
	s.deferred = nil
	for _, fn := range work {
		fn()
	}
}

// DisposeSession implements ahphost.Backend.
func (b *Bridge) DisposeSession(uri ahphost.URI, fromVSCode bool) error {
	s := b.sessions[uri]
	if s == nil {
		return ahphost.Errorf(ahptypes.ErrorCodeSessionNotFound, "Session not found: "+uri)
	}
	if fromVSCode {
		// VS Code disposes every loaded session when the window's workspace
		// folders change (microsoft/vscode#343406). Keep any session that
		// has a conversation in it rather than treating this as explicit deletion.
		if c := b.host.ChatLocked(s.chat); c != nil && (len(c.Turns) > 0 || c.ActiveTurn != nil) {
			return ahphost.Errorf(ahptypes.ErrorCodeInvalidRequest,
				"Deleting sessions with history from VS Code is disabled because VS Code can dispose sessions unintentionally; this session was kept.")
		}
	}
	if s.record != nil {
		if err := b.setRecordLocked(s.record.ID, nil); err != nil {
			return fmt.Errorf("remove session from registry: %w", err)
		}
	}
	s.disposed = true
	if s.startupCancel != nil {
		s.startupCancel()
	}
	if s.zot != nil {
		s.zot.Close()
		s.zot = nil
	}
	close(s.cmds)
	delete(b.sessions, uri)
	for _, child := range s.children {
		delete(b.histories, child.uri)
		b.host.DeleteChannelLocked(child.uri)
	}
	delete(b.histories, s.chat)
	b.host.DeleteChannelLocked(s.chat)
	b.host.DeleteChannelLocked(s.changeset)
	s.baseline = nil
	b.host.DeleteChannelLocked(uri)
	b.host.NotifyLocked(ahphost.RootURI, "root/sessionRemoved", map[string]any{"session": uri})
	b.bumpActiveLocked()
	b.logf("session %s disposed", uri)
	if s.store != "" {
		b.cleanups.Add(1)
		go func() {
			defer b.cleanups.Done()
			b.cleanupStore(s)
		}()
	}
	return nil
}

// Shutdown stops owned hosts, detaches external connections, and waits briefly
// for active connections, in-progress startups and explicit store deletions.
// Durable sessions not explicitly disposed remain available for restoration.
func (b *Bridge) Shutdown() {
	deadline := time.After(6 * time.Second)
	var procs []agentClient
	b.host.Do(func() {
		b.closing = true
		b.cancel()
		b.host.CloseContentsLocked()
		for _, s := range b.sessions {
			b.host.CloseClientToolsLocked(s.uri)
			if s.zot != nil {
				procs = append(procs, s.zot)
				s.zot.Close()
			}
		}
	})
	started := make(chan struct{})
	go func() { b.starts.Wait(); close(started) }()
	select {
	case <-started:
	case <-deadline:
		return
	}
	for _, c := range procs {
		select {
		case <-c.Done():
		case <-deadline:
			return
		}
	}
	cleaned := make(chan struct{})
	go func() { b.cleanups.Wait(); close(cleaned) }()
	select {
	case <-cleaned:
	case <-deadline:
	}
}

// ── zot events ──────────────────────────────────────────────────────────

func (b *Bridge) eventLoop(s *session, c agentClient, gen int) {
	for ev := range c.Events() {
		b.host.Do(func() {
			if b.closing || s.disposed || gen != s.gen {
				return
			}
			b.onEventLocked(s, ev)
		})
	}
	// The process exited.
	b.host.Do(func() {
		if b.closing || s.disposed || gen != s.gen || s.zot != c {
			return
		}
		b.logf("session %s: zot exited: %v", s.uri, c.Err())
		s.zot = nil
		s.draining = false
		if s.mapper != nil {
			recovery := "the next message starts a new zot process without this conversation's context"
			if s.store != "" {
				recovery = "the next message restarts zot using this conversation's durable store"
			}
			b.finishTurnLocked(s, s.mapper.fail(fmt.Sprintf("zot exited unexpectedly (%v); %s", c.Err(), recovery)))
		} else {
			b.refreshChangesetLocked(s)
			b.afterTurnLocked(s)
		}
	})
}

func (b *Bridge) onEventLocked(s *session, ev zotrpc.Event) {
	if ev.Type == "child_chat" && ev.Child != nil {
		b.onChildChatLocked(s, ev.Child)
		return
	}
	if ev.Type == "warning" {
		b.logf("session %s: %s", s.uri, ev.Message)
		return
	}
	if ev.Type == "accounting" && ev.Accounting != nil {
		copy := *ev.Accounting
		s.accounting = &copy
		b.publishModelStateLocked(s)
		return
	}
	if ev.Type == "state_changed" && ev.State != nil {
		if ev.State.Revision != 0 && ev.State.Revision < s.configRevision {
			return
		}
		s.configRevision = ev.State.Revision
		changed := s.provider != ev.State.Provider || s.model != ev.State.Model
		if changed {
			s.contextUsage = nil
			if s.mapper != nil {
				s.mapper.contextTokens = nil
				s.mapper.latestRoot = nil
			}
		}
		s.model, s.reasoning, s.provider = ev.State.Model, ev.State.Reasoning, ev.State.Provider
		if s.mapper != nil {
			s.mapper.model = s.model
			b.setContextWindowLocked(s)
		}
		b.publishModelStateLocked(s)
		if changed {
			b.refreshModelsLocked(s)
		}
		return
	}
	if ev.Type == "user_message" && !b.opts.LegacyRPC {
		b.remoteMessageEventLocked(s, ev)
		return
	}
	if ev.Type == "history_window" {
		chat := b.host.ChatLocked(s.chat)
		b.setHistoryWindowLocked(s, chat, s.conversation, ev.HistoryBefore, ev.HistoryFloor, ev.HistoryMore)
		b.host.DispatchLocked(s.chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnsLoadedAction{Type: ahptypes.ActionTypeChatTurnsLoaded, Turns: []ahptypes.Turn{}, TurnsNextCursor: chat.TurnsNextCursor}})
		return
	}
	if ev.Type == "history_reset" {
		b.logf("session %s: continuous conversation was reset externally", s.uri)
		b.clearHistoryLocked(s.chat)
		s.mapper = nil
		s.contextUsage = nil
		b.publishModelStateLocked(s)
		b.publishLocked(s)
		return
	}
	if ev.Type == "done" {
		if s.draining {
			// The turn was already closed when the client cancelled it.
			s.draining = false
			b.refreshChangesetLocked(s)
			b.afterTurnLocked(s)
			return
		}
		if s.mapper != nil {
			b.finishTurnLocked(s, s.mapper.finish())
		}
		return
	}
	if s.draining || s.mapper == nil {
		return
	}
	for _, a := range s.mapper.handle(ev) {
		b.host.DispatchLocked(s.chat, a)
	}
	if ev.Type == "usage" {
		b.captureContextUsageLocked(s)
		b.publishModelStateLocked(s)
	}
	b.publishLocked(s)
}

func (b *Bridge) finishTurnLocked(s *session, actions []ahptypes.StateAction) {
	for _, a := range actions {
		b.host.DispatchLocked(s.chat, a)
	}
	s.mapper = nil
	b.publishLocked(s)
	b.refreshChangesetLocked(s)
	b.afterTurnLocked(s)
}

// afterTurnLocked runs once zot is idle: deferred turns first, then the
// head of the pending-message queue.
func (b *Bridge) afterTurnLocked(s *session) {
	if s.refreshing || s.draining || s.disposed || b.closing {
		return
	}
	if len(s.deferred) > 0 && s.zot != nil {
		b.runDeferredLocked(s)
		return
	}
	b.consumeQueueLocked(s)
}

// consumeQueueLocked starts the next pending message as a new turn when the
// chat is idle. zot cannot inject steering into a running turn, so steering
// messages are delivered the same way, ahead of queued ones.
func (b *Bridge) consumeQueueLocked(s *session) {
	chat := b.host.ChatLocked(s.chat)
	if chat == nil || chat.ActiveTurn != nil || s.mapper != nil || s.draining || s.refreshing || s.configuring || len(chat.QueuedMessages) == 0 {
		return
	}
	next := chat.QueuedMessages[0]
	for _, m := range chat.QueuedMessages {
		if m.Kind != nil && *m.Kind == ahptypes.PendingMessageKindSteering {
			next = m
			break
		}
	}
	kind := ahptypes.PendingMessageKindQueued
	if next.Kind != nil {
		kind = *next.Kind
	}
	b.host.DispatchLocked(s.chat, act(&ahptypes.ChatPendingMessageRemovedAction{Kind: kind, Id: next.Id}))
	turnID := fmt.Sprintf("t%d-%d", time.Now().UnixMilli(), b.turnSeq.Add(1))
	if prepared := s.attachmentRequests["queued:"+next.Id]; prepared != "" {
		s.attachmentRequests[turnID] = prepared
		delete(s.attachmentRequests, "queued:"+next.Id)
		if c, ok := s.zot.(*zotcontinuous.Client); ok {
			_ = c.UpdatePreparedTurn(prepared, turnID)
		}
	}
	id := next.Id
	started := &ahptypes.ChatTurnStartedAction{TurnId: turnID, StartedAt: now(), Message: next.Message, QueuedMessageId: &id}
	b.host.DispatchLocked(s.chat, act(started))
	b.beginTurnLocked(s, turnID, next.Message)
}

// ── Client actions ──────────────────────────────────────────────────────

func (b *Bridge) sessionForChannel(uri ahphost.URI) *session {
	if s := b.sessions[uri]; s != nil {
		return s
	}
	if id, ok := ahphost.ChatID(uri); ok {
		return b.sessions[ahphost.SessionURI(id)]
	}
	return nil
}

// ValidateClientAction implements ahphost.Backend.
func (b *Bridge) ValidateClientAction(channel ahphost.URI, action ahptypes.StateAction, clientID string) string {
	if a, ok := action.Value.(*ahptypes.SessionActiveClientSetAction); ok && len(a.ActiveClient.Tools) > 0 && b.opts.Endpoint != "" {
		return "Client tools require a bridge-managed Zot host; external hosts cannot load the adapter"
	}
	if _, ok := action.Value.(*ahptypes.ChatToolCallConfirmedAction); ok {
		return "zot does not accept client tool confirmations"
	}
	if chat := b.host.ChatLocked(channel); chat != nil && chat.Interactivity != nil && *chat.Interactivity == ahptypes.ChatInteractivityReadOnly {
		switch action.Value.(type) {
		case *ahptypes.ChatIsReadChangedAction, *ahptypes.ChatIsArchivedChangedAction:
		default:
			return "Subagent chats are read-only"
		}
	}
	s := b.sessionForChannel(channel)
	if s == nil {
		if channel == ahphost.RootURI {
			// VS Code pushes host settings on connect. With no advertised
			// root config schema the official reducer acknowledges these as
			// a no-op; they must not alter zot's own configuration.
			if _, ok := action.Value.(*ahptypes.RootConfigChangedAction); ok {
				return ""
			}
			return "root actions are not supported by this host"
		}
		return ""
	}
	chat := b.host.ChatLocked(s.chat)
	switch a := action.Value.(type) {
	case *ahptypes.ChatTurnStartedAction:
		if s.configuring {
			return "Session configuration is being updated"
		}
		if chat.ActiveTurn != nil {
			return "A turn is already in progress"
		}
		if a.TurnId == "" {
			return "turnId is required"
		}
		for _, turn := range chat.Turns {
			if turn.Id == a.TurnId {
				return "turnId must be unique in this chat"
			}
		}
		if st := b.host.SessionLocked(s.uri); st.Lifecycle == ahptypes.SessionLifecycleFailed {
			return "The session failed to start"
		}
		if !b.opts.LegacyRPC {
			if reason := b.prepareAttachmentMessageLocked(s, a.TurnId, &a.Message); reason != "" {
				return reason
			}
		}
	case *ahptypes.ChatPendingMessageSetAction:
		if !b.opts.LegacyRPC && len(a.Message.Attachments) > 0 {
			if a.Id == "" {
				return "Pending message ID is required"
			}
			if reason := b.prepareAttachmentMessageLocked(s, "queued:"+a.Id, &a.Message); reason != "" {
				return reason
			}
		}
	case *ahptypes.ChatTurnCancelledAction:
		if chat.ActiveTurn == nil || chat.ActiveTurn.Id != a.TurnId {
			return "No matching active turn"
		}
	case *ahptypes.ChatPendingMessageRemovedAction:
		for _, m := range chat.QueuedMessages {
			k := ahptypes.PendingMessageKindQueued
			if m.Kind != nil {
				k = *m.Kind
			}
			if m.Id == a.Id && k == a.Kind {
				return ""
			}
		}
		if a.Kind == ahptypes.PendingMessageKindSteering && chat.SteeringMessage != nil && chat.SteeringMessage.Id == a.Id {
			return ""
		}
		return "No pending message " + a.Id
	case *ahptypes.SessionTitleChangedAction:
		if strings.TrimSpace(a.Title) == "" {
			return "title must not be empty"
		}
	}
	return ""
}

// AfterClientAction implements ahphost.Backend.
func (b *Bridge) AfterClientAction(channel ahphost.URI, action ahptypes.StateAction, clientID string) {
	s := b.sessionForChannel(channel)
	if s == nil {
		for _, owner := range b.sessions {
			for _, child := range owner.children {
				if child.uri == channel {
					b.publishChildSummary(owner, child)
					b.publishLocked(owner)
					return
				}
			}
		}
		return
	}
	switch a := action.Value.(type) {
	case *ahptypes.ChatDraftChangedAction:
		// Drafts update on every keystroke. Trace only a new model selection,
		// separately from the successful backend change logged before a turn.
		if a.Draft != nil && a.Draft.Model != nil && a.Draft.Model.Id != "" && a.Draft.Model.Id != s.draftModel {
			b.logf("session %s: model selected: %s -> %s (draft; not yet applied)", s.uri, s.draftModel, a.Draft.Model.Id)
			s.draftModel = a.Draft.Model.Id
		}
	case *ahptypes.ChatTurnStartedAction:
		b.beginTurnLocked(s, a.TurnId, a.Message)
	case *ahptypes.ChatTurnCancelledAction:
		b.cancelTurnLocked(s)
	case *ahptypes.ChatPendingMessageSetAction:
		b.consumeQueueLocked(s)
	}
	b.publishLocked(s)
}

// beginTurnLocked starts streaming a turn whose chat/turnStarted has already
// been reduced.
func (b *Bridge) beginTurnLocked(s *session, turnID string, msg ahptypes.Message) {
	model := s.model
	if msg.Model != nil && msg.Model.Id != "" {
		model = msg.Model.Id
	}
	s.mapper = newTurnMapper(turnID, time.Now(), s.cwd, model)
	b.setContextWindowLocked(s)
	b.autoTitleLocked(s, msg.Text)
	for _, a := range s.mapper.setActivity(activityThinking) {
		b.host.DispatchLocked(s.chat, a)
	}

	run := func() { b.sendPromptLocked(s, turnID, msg) }
	switch {
	case s.zot == nil:
		s.deferred = append(s.deferred, run)
		b.startZotLocked(s, false)
	case s.draining || s.refreshing:
		// Wait for a cancelled turn or filesystem scan before prompting.
		s.deferred = append(s.deferred, run)
	default:
		run()
	}
}

func (b *Bridge) sendPromptLocked(s *session, turnID string, msg ahptypes.Message) {
	c := s.zot
	if c == nil || s.mapper == nil || s.mapper.turnID != turnID {
		return
	}
	modelMessage, err := b.modelMessageLocked(msg)
	if err != nil {
		b.finishTurnLocked(s, s.mapper.fail("Attachment content is unavailable"))
		return
	}
	text, images := promptFor(modelMessage, s.cwd)
	prepared := s.attachmentRequests[turnID]
	delete(s.attachmentRequests, turnID)
	wantModel, wantReasoning := "", ""
	if msg.Model != nil {
		if msg.Model.Id != "" && msg.Model.Id != s.model {
			wantModel = msg.Model.Id
		}
		if raw, ok := msg.Model.Config[ReasoningKey]; ok {
			var level string
			if json.Unmarshal(raw, &level) == nil && level != s.reasoning && !(level == "off" && s.reasoning == "") {
				wantReasoning = level
			}
		}
	}
	s.cmds <- func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var err error
		if wantModel != "" {
			if err = c.SetModel(ctx, wantModel); err == nil {
				b.host.Do(func() {
					b.logf("session %s: model changed: %s -> %s", s.uri, s.model, wantModel)
					s.model = wantModel
					b.publishModelStateLocked(s)
				})
			}
		}
		if err == nil && wantReasoning != "" {
			level := wantReasoning
			if level == "off" {
				level = ""
			}
			if err = c.SetReasoning(ctx, level); err == nil {
				b.host.Do(func() {
					s.reasoning = level
					b.publishModelStateLocked(s)
				})
			}
		}
		if err == nil {
			if prepared != "" {
				err = c.(*zotcontinuous.Client).PromptPrepared(ctx, text, images, prepared)
			} else {
				err = c.Prompt(ctx, text, images)
			}
		}
		if err != nil {
			b.host.Do(func() {
				if s.mapper != nil && s.mapper.turnID == turnID {
					b.finishTurnLocked(s, s.mapper.fail(err.Error()))
				}
			})
		}
	}
}

func (b *Bridge) cancelTurnLocked(s *session) {
	// The reducer has already ended the turn as cancelled. Stop zot and drop
	// what it still streams for that turn until its `done`.
	if s.mapper == nil {
		return
	}
	s.mapper = nil
	s.deferred = nil
	if s.zot == nil || s.draining || s.refreshing {
		// No prompt for this turn was sent yet. Do not abort an idle zot
		// and then wait for a done event that will never arrive.
		b.host.DispatchLocked(s.chat, act(&ahptypes.ChatActivityChangedAction{}))
		b.consumeQueueLocked(s)
		return
	}
	s.draining = true
	c := s.zot
	b.host.DispatchLocked(s.chat, act(&ahptypes.ChatActivityChangedAction{}))
	s.cmds <- func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := c.Abort(ctx); err != nil {
			b.logf("session %s: abort: %v", s.uri, err)
		}
	}
}

func (b *Bridge) autoTitleLocked(s *session, text string) {
	st := b.host.SessionLocked(s.uri)
	if st == nil || st.Title != newSessionTitle {
		return
	}
	title := truncate(firstLine(text), 60)
	if title == "" {
		return
	}
	b.host.DispatchLocked(s.uri, act(&ahptypes.SessionTitleChangedAction{Title: title}))
}

// Completions implements ahphost.Backend. zot resolves file paths itself, so
// no inline completions are offered.
func (b *Bridge) Completions(ahptypes.CompletionsParams) ahptypes.CompletionsResult {
	return ahptypes.CompletionsResult{Items: []ahptypes.CompletionItem{}}
}

// ── Message input ───────────────────────────────────────────────────────

// promptFor turns an AHP message into zot prompt text plus images.
// Attached files are referenced by path (zot reads them with its own tools);
// embedded text is inlined; embedded images are passed as images.
func promptFor(msg ahptypes.Message, cwd string) (string, []zotrpc.Image) {
	var refs, inline []string
	var images []zotrpc.Image
	for _, att := range msg.Attachments {
		switch a := att.Value.(type) {
		case *ahptypes.MessageResourceAttachment:
			path, err := ahphost.FileURIToPath(a.Uri)
			if err != nil || path == "" {
				path = a.Uri
			} else if rel, err := filepath.Rel(cwd, path); err == nil && !strings.HasPrefix(rel, "..") {
				path = rel
			}
			ref := "- " + path
			if a.Selection != nil {
				if b, err := json.Marshal(a.Selection); err == nil {
					ref += " (selection " + string(b) + ")"
				}
			}
			refs = append(refs, ref)
		case *ahptypes.MessageEmbeddedResourceAttachment:
			if strings.HasPrefix(a.ContentType, "image/") {
				if data, err := base64.StdEncoding.DecodeString(a.Data); err == nil {
					images = append(images, zotrpc.Image{MimeType: a.ContentType, Data: data})
				}
				continue
			}
			content := a.Data
			if data, err := base64.StdEncoding.DecodeString(a.Data); err == nil && isText(data) {
				content = string(data)
			}
			inline = append(inline, fmt.Sprintf("<attachment name=%q type=%q>\n%s\n</attachment>", a.Label, a.ContentType, content))
		}
	}
	text := msg.Text
	if len(refs) > 0 {
		text += "\n\nAttached files:\n" + strings.Join(refs, "\n")
	}
	if len(inline) > 0 {
		text += "\n\n" + strings.Join(inline, "\n\n")
	}
	return text, images
}

func isText(b []byte) bool {
	for _, c := range b {
		if c == 0 {
			return false
		}
	}
	return true
}
