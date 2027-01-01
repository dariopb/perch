// Package copilotbridge exposes Copilot CLI ACP sessions through an AHP host.
package copilotbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dariopb/perch/internal/ahphost"
	"github.com/dariopb/perch/internal/bridge"
	"github.com/dariopb/perch/internal/copilotacp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const Provider = "copilot"

type Options struct {
	ACP                     copilotacp.Options
	DefaultCWD, SessionsDir string
	Logf                    func(string, ...any)
}
type record struct {
	ID        string `json:"id"`
	CWD       string `json:"cwd"`
	Title     string `json:"title"`
	CreatedAt string `json:"createdAt"`
	SessionID string `json:"sessionId,omitempty"`
}
type permission struct {
	options map[string]string
	reply   chan string
}
type tool struct {
	ready, done bool
	title       string
	input       string
	content     []any
}
type sessionMetadata struct {
	title, modifiedAt         string
	chatStatus, sessionStatus ahptypes.SessionStatus
}
type session struct {
	uri, chat                      string
	record                         record
	ctx                            context.Context
	cancel                         context.CancelFunc
	client                         *copilotacp.Client
	commands                       chan func()
	ready, disposed, loading, busy bool
	image                          bool
	model                          string
	models                         []ahptypes.SessionModelInfo
	modelConfigID                  string
	reasoning                      *configOption
	permissionPolicy               *configOption
	contextUsage                   *contextUsage
	contextTier                    string
	usageTotals                    map[string]tokenTotal
	usageSeen                      map[string]bool
	latestUsage                    *usageCounts
	configuring                    bool
	turn, part, kind               string
	partSeq, historySeq            int
	started                        time.Time
	tools                          map[string]*tool
	permissions                    map[string]*permission
	history                        *ahptypes.ChatState
	historyUser                    bool
	cancelAdmission                context.CancelFunc
	cancelSent                     chan struct{}
	published                      *sessionMetadata
	toolsCommand                   string
	toolsArgs                      []string
}
type Bridge struct {
	host      *ahphost.Host
	opts      Options
	ctx       context.Context
	cancel    context.CancelFunc
	sessions  map[string]*session
	records   map[string]record
	restoring *record
	wg        sync.WaitGroup
	closing   bool
}

func New(host *ahphost.Host, opts Options) *Bridge {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &Bridge{host: host, opts: opts, ctx: ctx, cancel: cancel, sessions: map[string]*session{}, records: map[string]record{}}
	return b
}
func AgentInfo() ahptypes.AgentInfo {
	return ahptypes.AgentInfo{Provider: Provider, DisplayName: "GitHub Copilot", Description: "Copilot CLI via ACP", Models: []ahptypes.SessionModelInfo{}}
}
func action(kind string, p map[string]any) ahptypes.StateAction {
	if p == nil {
		p = map[string]any{}
	}
	p["type"] = kind
	data, _ := json.Marshal(p)
	var a ahptypes.StateAction
	if err := json.Unmarshal(data, &a); err != nil {
		panic(err)
	}
	return a
}
func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }
func (b *Bridge) emit(s *session, kind string, p map[string]any) {
	a := action(kind, p)
	if s.loading {
		ahp.ApplyActionToChat(s.history, a)
	} else {
		b.host.DispatchLocked(s.chat, a)
	}
}
func newChat(uri, title, created string) *ahptypes.ChatState {
	provider := Provider
	return &ahptypes.ChatState{Resource: uri, Title: title, Provider: &provider, Status: ahptypes.SessionStatusIdle, ModifiedAt: created, Turns: []ahptypes.Turn{}, Origin: &ahptypes.ChatOrigin{Value: &ahptypes.ChatUserOrigin{Kind: ahptypes.ChatOriginKindUser}}}
}
func (b *Bridge) CreateSession(p ahptypes.CreateSessionParams) error {
	if b.closing {
		return fmt.Errorf("bridge is shutting down")
	}
	if b.host.SessionLocked(p.Channel) != nil {
		return ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "Session already exists")
	}
	id, ok := ahphost.SessionID(p.Channel)
	if !ok {
		return ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "Invalid session URI")
	}
	if b.restoring == nil && b.HasSavedSessionLocked(id) {
		return ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "Session already exists in the Copilot registry")
	}
	if p.Provider != nil && *p.Provider != "" && *p.Provider != Provider {
		return ahphost.Errorf(ahptypes.ErrorCodeProviderNotFound, "Unknown provider")
	}
	if len(p.WorkingDirectories) > 1 {
		return ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "Copilot ACP supports one working directory per session")
	}
	if len(p.Config) > 0 {
		return ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "Copilot startup configuration uses --copilot-arg; session config must be empty")
	}
	cwd := b.opts.DefaultCWD
	if len(p.WorkingDirectories) == 1 {
		var err error
		cwd, err = ahphost.FileURIToPath(p.WorkingDirectories[0])
		if err != nil {
			return err
		}
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return err
	}
	cwd, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "Working directory is unavailable")
	}
	info, err := os.Stat(cwd)
	if err != nil || !info.IsDir() {
		return ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "Not a working directory")
	}
	r := record{ID: id, CWD: cwd, Title: "New Session", CreatedAt: now()}
	if b.restoring != nil {
		r = *b.restoring
	}
	if err = b.saveRecord(r); err != nil {
		return err
	}
	toolsCommand, toolsArgs, err := b.host.ClientToolsCommandLocked(p.Channel)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(b.ctx)
	s := &session{uri: p.Channel, chat: ahphost.ChatURI(id), record: r, ctx: ctx, cancel: cancel, commands: make(chan func(), 256), toolsCommand: toolsCommand, toolsArgs: toolsArgs, tools: map[string]*tool{}, permissions: map[string]*permission{}}
	b.sessions[s.uri] = s
	b.host.CreateSessionLocked(s.uri, &ahptypes.SessionState{Provider: Provider, Title: r.Title, Status: ahptypes.SessionStatusIdle, Lifecycle: ahptypes.SessionLifecycleCreating, WorkingDirectories: []string{ahphost.PathToFileURI(cwd)}, Chats: []ahptypes.ChatSummary{}, ActiveClients: []ahptypes.SessionActiveClient{}})
	b.host.CreateChatLocked(s.chat, newChat(s.chat, r.Title, r.CreatedAt))
	b.host.DispatchLocked(s.uri, action("session/chatAdded", map[string]any{"summary": map[string]any{"resource": s.chat, "title": r.Title, "status": ahptypes.SessionStatusIdle, "modifiedAt": r.CreatedAt, "provider": Provider}}))
	b.host.DispatchLocked(s.uri, action("session/defaultChatChanged", map[string]any{"defaultChat": s.chat}))
	b.host.NotifyLocked(ahphost.RootURI, "root/sessionAdded", map[string]any{"summary": b.summary(s)})
	b.host.UpdateActiveSessionsLocked()
	b.wg.Add(1)
	go b.run(s)
	return nil
}
func (b *Bridge) run(s *session) {
	defer b.wg.Done()
	opts := b.opts.ACP
	opts.CWD = s.record.CWD
	client, err := copilotacp.Start(s.ctx, opts, func(ctx context.Context, method string, p json.RawMessage) (any, error) {
		return b.handle(s, ctx, method, p)
	})
	if err != nil {
		b.failStartup(s)
		return
	}
	defer client.Close()
	b.host.Do(func() { s.client = client })
	startup, cancel := context.WithTimeout(s.ctx, 45*time.Second)
	defer cancel()
	var init struct {
		ProtocolVersion   int `json:"protocolVersion"`
		AgentCapabilities struct {
			LoadSession        bool `json:"loadSession"`
			PromptCapabilities struct {
				Image bool `json:"image"`
			} `json:"promptCapabilities"`
		} `json:"agentCapabilities"`
	}
	err = client.Call(startup, "initialize", map[string]any{"protocolVersion": 1, "clientInfo": map[string]string{"name": "perch", "version": "0.1.0"}, "clientCapabilities": map[string]any{"_meta": map[string]any{"github.com/copilot": map[string]any{"interactive": true, "events": []string{"assistant.usage", "session.usage_info"}}}}}, &init)
	if err != nil || init.ProtocolVersion != 1 {
		b.failStartup(s)
		return
	}
	b.host.Do(func() { s.image = init.AgentCapabilities.PromptCapabilities.Image })
	var result sessionResult
	params := map[string]any{"cwd": s.record.CWD, "mcpServers": []any{map[string]any{"name": "ahp-client-tools", "command": s.toolsCommand, "args": s.toolsArgs, "env": []any{}}}}
	method := "session/new"
	if s.record.SessionID != "" {
		if !init.AgentCapabilities.LoadSession {
			b.failStartup(s)
			return
		}
		method = "session/load"
		params["sessionId"] = s.record.SessionID
		b.host.Do(func() { s.loading = true; s.history = newChat(s.chat, s.record.Title, s.record.CreatedAt) })
	}
	if err = client.Call(startup, method, params, &result); err != nil {
		b.failStartup(s)
		return
	}
	b.host.Do(func() {
		if s.disposed || b.closing || s.ctx.Err() != nil {
			return
		}
		if s.loading {
			if s.turn != "" {
				b.finish(s, "", false)
			}
			s.loading = false
			b.host.DispatchLocked(s.chat, ahptypes.StateAction{Value: &ahptypes.ChatTurnsLoadedAction{
				Type: ahptypes.ActionTypeChatTurnsLoaded, Turns: s.history.Turns,
			}})
			s.history = nil
		}
		if result.SessionID != "" {
			s.record.SessionID = result.SessionID
		}
		if s.record.SessionID == "" {
			return
		}
		if err := b.saveRecord(s.record); err != nil {
			b.opts.Logf("copilot session registry could not be updated")
			return
		}
		b.catalog(s, result)
		s.ready = true
		b.host.DispatchLocked(s.uri, action("session/ready", nil))
		b.publish(s)
		b.queue(s)
	})
	if !b.isReady(s) {
		b.failStartup(s)
		return
	}
	for {
		select {
		case fn := <-s.commands:
			fn()
		case <-s.ctx.Done():
			return
		case <-client.Done():
			b.host.Do(func() {
				if !s.disposed && !b.closing {
					if s.turn != "" {
						b.finish(s, "Copilot CLI disconnected", false)
					}
					s.ready = false
					b.host.DispatchLocked(s.uri, action("session/creationFailed", map[string]any{"error": map[string]any{"errorType": "connection", "message": "Copilot CLI disconnected"}}))
					b.publish(s)
				}
			})
			return
		}
	}
}
func (b *Bridge) isReady(s *session) bool {
	var ok bool
	b.host.Do(func() { ok = s.ready && !s.disposed && !b.closing && s.ctx.Err() == nil })
	return ok
}
func (b *Bridge) failStartup(s *session) {
	b.host.Do(func() {
		if s.disposed || b.closing {
			return
		}
		s.loading = false
		s.history = nil
		if s.turn != "" {
			b.finish(s, "Copilot CLI session could not start", false)
		}
		b.host.DispatchLocked(s.uri, action("session/creationFailed", map[string]any{"error": map[string]any{"errorType": "connection", "message": "Copilot CLI session could not start; check installation, login and provider configuration"}}))
		b.publish(s)
	})
}
func (b *Bridge) owner(uri string) *session {
	if s := b.sessions[uri]; s != nil {
		return s
	}
	for _, s := range b.sessions {
		if s.chat == uri {
			return s
		}
	}
	return nil
}
func (b *Bridge) ValidateClientAction(channel string, a ahptypes.StateAction, clientID string) string {
	s := b.owner(channel)
	if s == nil {
		return "Unknown Copilot session"
	}
	chat := b.host.ChatLocked(s.chat)
	switch v := a.Value.(type) {
	case *ahptypes.ChatTurnStartedAction:
		if !s.ready {
			return "Copilot session is not ready"
		}
		if s.busy || s.configuring || chat.ActiveTurn != nil {
			return "A turn is already in progress"
		}
		if v.TurnId == "" {
			return "turnId is required"
		}
		for _, t := range chat.Turns {
			if t.Id == v.TurnId {
				return "turnId must be unique"
			}
		}
		if reason := validateAttachments(v.Message); reason != "" {
			return reason
		}
	case *ahptypes.ChatPendingMessageSetAction:
		if v.Id == "" {
			return "Pending message ID is required"
		}
		if v.Kind == ahptypes.PendingMessageKindSteering {
			return "ACP steering is not supported; queue a follow-up"
		}
		if reason := validateAttachments(v.Message); reason != "" {
			return reason
		}
	case *ahptypes.ChatTurnCancelledAction:
		if s.turn != v.TurnId || !s.busy || chat.ActiveTurn == nil || chat.ActiveTurn.Id != v.TurnId {
			return "No matching active turn"
		}
	case *ahptypes.ChatToolCallConfirmedAction:
		pending := s.permissions[v.ToolCallId]
		if pending == nil || v.TurnId != s.turn {
			return "No pending permission request"
		}
		if v.EditedToolInput != nil || v.UserSuggestion != nil {
			return "ACP permission input cannot be edited"
		}
		if v.SelectedOptionId != nil {
			kind, ok := pending.options[*v.SelectedOptionId]
			if !ok || (v.Approved != strings.HasPrefix(kind, "allow")) {
				return "Invalid ACP permission option"
			}
		} else if v.Approved {
			found := false
			for _, kind := range pending.options {
				if kind == "allow_once" {
					found = true
				}
			}
			if !found {
				return "Select an advertised ACP approval option"
			}
		}
		if v.Approved {
			reason := ahptypes.ToolCallConfirmationReasonUserAction
			v.Confirmed = &reason
		}
	case *ahptypes.SessionTitleChangedAction:
		if strings.TrimSpace(v.Title) == "" {
			return "Title must not be blank"
		}
	}
	return ""
}
func (b *Bridge) AfterClientAction(channel string, a ahptypes.StateAction, clientID string) {
	s := b.owner(channel)
	if s == nil {
		return
	}
	switch v := a.Value.(type) {
	case *ahptypes.ChatTurnStartedAction:
		b.begin(s, v.TurnId, v.Message)
	case *ahptypes.ChatTurnCancelledAction:
		if s.cancelAdmission != nil {
			s.cancelAdmission()
		}
		b.cancelPermissions(s)
		client := s.client
		sid := s.record.SessionID
		turnID := v.TurnId
		s.cancelSent = make(chan struct{})
		sent := s.cancelSent
		go func() { defer close(sent); _ = client.Notify("session/cancel", map[string]any{"sessionId": sid}) }()
		go func() {
			select {
			case <-client.Done():
				return
			case <-time.After(10 * time.Second):
			}
			b.host.Do(func() {
				if !s.disposed && s.busy && s.turn == turnID {
					s.ready = false
					b.host.DispatchLocked(s.uri, action("session/creationFailed", map[string]any{"error": map[string]any{"errorType": "connection", "message": "Copilot did not settle cancellation; session stopped"}}))
					s.cancel()
				}
			})
		}()
	case *ahptypes.ChatToolCallConfirmedAction:
		p := s.permissions[v.ToolCallId]
		if p == nil {
			return
		}
		delete(s.permissions, v.ToolCallId)
		selected := ""
		if v.SelectedOptionId != nil {
			selected = *v.SelectedOptionId
		} else {
			want := "reject_once"
			if v.Approved {
				want = "allow_once"
			}
			for id, kind := range p.options {
				if kind == want {
					selected = id
					break
				}
			}
		}
		p.reply <- selected
	case *ahptypes.ChatPendingMessageSetAction:
		b.queue(s)
	case *ahptypes.SessionTitleChangedAction:
		s.record.Title = v.Title
		if err := b.saveRecord(s.record); err != nil {
			b.opts.Logf("copilot title persistence failed")
		}
	}
	b.publish(s)
}
func (b *Bridge) begin(s *session, id string, msg ahptypes.Message) {
	s.turn = id
	s.usageTotals = nil
	s.usageSeen = nil
	s.latestUsage = nil
	s.started = time.Now()
	s.part = ""
	s.partSeq = 0
	s.busy = true
	s.cancelSent = nil
	s.tools = map[string]*tool{}
	admission, cancel := context.WithCancel(s.ctx)
	s.cancelAdmission = cancel
	s.commands <- func() {
		blocks, err := promptBlocks(msg, s.record.CWD, s.image)
		if err == nil && msg.Model != nil && msg.Model.Id != "" {
			err = s.client.CallAdmitted(s.ctx, admission, "session/set_model", map[string]any{"sessionId": s.record.SessionID, "modelId": msg.Model.Id}, nil)
			if err == nil {
				b.host.Do(func() {
					if s.model != msg.Model.Id {
						s.reasoning = nil
						s.contextUsage = nil
						s.model = msg.Model.Id
						b.catalog(s, sessionResult{})
					}
				})
			}
		}
		var result struct {
			StopReason string `json:"stopReason"`
		}
		if err == nil {
			b.host.WaitClientToolsCatalog(admission, s.uri)
			err = s.client.CallAdmitted(s.ctx, admission, "session/prompt", map[string]any{"sessionId": s.record.SessionID, "prompt": blocks}, &result)
		}
		for {
			var pending chan struct{}
			b.host.Do(func() {
				if s.disposed {
					return
				}
				// Serialize settlement with cancellation admission: an old
				// cancellation must never arrive after the next queued prompt.
				if s.cancelSent != nil && s.ctx.Err() == nil {
					select {
					case <-s.cancelSent:
					default:
						pending = s.cancelSent
						return
					}
				}
				message := ""
				if err != nil {
					message = "Copilot could not complete the turn"
				}
				if result.StopReason != "" && result.StopReason != "end_turn" && result.StopReason != "cancelled" {
					message = "Copilot stopped: " + result.StopReason
				}
				b.finish(s, message, result.StopReason == "cancelled")
				s.busy = false
				b.publish(s)
				b.queue(s)
			})
			if pending == nil {
				break
			}
			select {
			case <-pending:
			case <-s.ctx.Done():
			}
		}
	}
}
func (b *Bridge) queue(s *session) {
	chat := b.host.ChatLocked(s.chat)
	if !s.ready || s.busy || s.configuring || chat.ActiveTurn != nil || len(chat.QueuedMessages) == 0 {
		return
	}
	m := chat.QueuedMessages[0]
	id := fmt.Sprintf("copilot-%d", time.Now().UnixNano())
	b.host.DispatchLocked(s.chat, action("chat/turnStarted", map[string]any{"turnId": id, "startedAt": now(), "message": m.Message, "queuedMessageId": m.Id}))
	b.begin(s, id, m.Message)
}
func (b *Bridge) finish(s *session, message string, cancelled bool) {
	if s.turn == "" {
		return
	}
	id := s.turn
	if s.cancelAdmission != nil {
		s.cancelAdmission()
	}
	b.cancelPermissions(s)
	active := false
	if s.loading {
		active = s.history.ActiveTurn != nil
	} else {
		active = b.host.ChatLocked(s.chat).ActiveTurn != nil
	}
	if active {
		if message != "" {
			b.emit(s, "chat/error", map[string]any{"turnId": id, "duration": time.Since(s.started).Milliseconds(), "part": map[string]any{"kind": "error", "error": map[string]any{"errorType": "query", "message": message}}})
		} else {
			kind := "chat/turnComplete"
			if cancelled {
				kind = "chat/turnCancelled"
			}
			b.emit(s, kind, map[string]any{"turnId": id, "duration": time.Since(s.started).Milliseconds()})
		}
	}
	s.turn = ""
	s.part = ""
}
func (b *Bridge) cancelPermissions(s *session) {
	for id, p := range s.permissions {
		p.reply <- ""
		delete(s.permissions, id)
	}
}
func (b *Bridge) summary(s *session) ahptypes.SessionSummary {
	st := b.host.SessionLocked(s.uri)
	ch := b.host.ChatLocked(s.chat)
	status := (st.Status &^ ahptypes.SessionStatus(0x1f)) | (ch.Status & ahptypes.SessionStatus(0x1f))
	if st.Lifecycle == ahptypes.SessionLifecycleFailed {
		status = (status &^ ahptypes.SessionStatus(0x1f)) | ahptypes.SessionStatusError
	}
	return ahptypes.SessionSummary{Resource: s.uri, Provider: Provider, Title: st.Title, Status: status, CreatedAt: s.record.CreatedAt, ModifiedAt: ch.ModifiedAt, WorkingDirectories: st.WorkingDirectories, DefaultChat: &s.chat, Chats: []ahptypes.SessionChatSummary{{Resource: s.chat, Title: st.Title, Status: &status}}}
}
func (b *Bridge) publish(s *session) {
	if s.disposed {
		return
	}
	ch := b.host.ChatLocked(s.chat)
	st := b.host.SessionLocked(s.uri)
	var published string
	_ = json.Unmarshal(st.Meta["copilot.model"], &published)
	if published != s.model {
		meta := map[string]json.RawMessage{}
		for key, value := range st.Meta {
			meta[key] = value
		}
		meta["copilot.model"], _ = json.Marshal(s.model)
		b.host.DispatchLocked(s.uri, action("session/metaChanged", map[string]any{"_meta": meta}))
	}
	metadata := sessionMetadata{title: st.Title, modifiedAt: ch.ModifiedAt, chatStatus: ch.Status, sessionStatus: b.summary(s).Status}
	if s.published != nil && *s.published == metadata {
		return
	}
	s.published = &metadata
	b.host.DispatchLocked(s.uri, action("session/chatUpdated", map[string]any{"chat": s.chat, "changes": map[string]any{"status": ch.Status, "title": st.Title, "modifiedAt": ch.ModifiedAt}}))
	b.host.NotifyLocked(ahphost.RootURI, "root/sessionSummaryChanged", map[string]any{"session": s.uri, "changes": map[string]any{"status": metadata.sessionStatus, "title": st.Title, "modifiedAt": ch.ModifiedAt}})
}
func (b *Bridge) ListSessions() []ahptypes.SessionSummary {
	out := []ahptypes.SessionSummary{}
	for _, s := range b.sessions {
		out = append(out, b.summary(s))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out
}
func (b *Bridge) DisposeSession(uri string, _ bool) error {
	s := b.sessions[uri]
	if s == nil {
		return ahphost.Errorf(ahptypes.ErrorCodeNotFound, "Session not found")
	}
	if err := b.removeRecord(s.record.ID); err != nil {
		return err
	}
	s.disposed = true
	b.cancelPermissions(s)
	s.cancel()
	delete(b.sessions, uri)
	b.host.DeleteChannelLocked(s.chat)
	b.host.DeleteChannelLocked(s.uri)
	b.host.NotifyLocked(ahphost.RootURI, "root/sessionRemoved", map[string]any{"session": uri})
	b.host.UpdateActiveSessionsLocked()
	return nil
}
func (b *Bridge) Completions(ahptypes.CompletionsParams) ahptypes.CompletionsResult {
	return ahptypes.CompletionsResult{Items: []ahptypes.CompletionItem{}}
}
func (b *Bridge) ResolveSessionConfig(ahptypes.ResolveSessionConfigParams) ahptypes.ResolveSessionConfigResult {
	return ahptypes.ResolveSessionConfigResult{Schema: ahptypes.SessionConfigSchema{Type: "object", Properties: map[string]ahptypes.SessionConfigPropertySchema{}}, Values: map[string]json.RawMessage{}}
}
func (b *Bridge) Shutdown() {
	b.host.Do(func() {
		b.closing = true
		for _, s := range b.sessions {
			b.host.CloseClientToolsLocked(s.uri)
			s.ready = false
			b.cancelPermissions(s)
			s.cancel()
		}
	})
	b.cancel()
	b.wg.Wait()
}

func (b *Bridge) managed(s *session) bridge.ManagedSession {
	sum := b.summary(s)
	st := b.host.SessionLocked(s.uri)
	m := bridge.ManagedSession{ID: s.record.ID, Agent: Provider, Resource: s.uri, Title: sum.Title, Status: sum.Status, Lifecycle: st.Lifecycle, CWD: s.record.CWD, CreatedAt: s.record.CreatedAt, ModifiedAt: sum.ModifiedAt, Managed: true, ReasoningUnknown: true, Starting: !s.ready && st.Lifecycle == ahptypes.SessionLifecycleCreating, Connected: s.ready, ConversationID: s.record.SessionID, Connections: bridge.ManagedConnections{AHP: b.host.ConnectionCountLocked(s.uri, s.chat)}}
	if value, _, known := selectState(s.permissionPolicy); known {
		m.Permissions = &value
	}
	if s.model != "" {
		m.Model = &ahptypes.SessionModelInfo{Id: s.model, Provider: Provider, Name: s.model}
		for _, model := range s.models {
			if model.Id == s.model {
				copy := model
				m.Model = &copy
				break
			}
		}
		if value, schema, known := reasoningState(s); known {
			m.Reasoning, m.ReasoningUnknown = value, false
			if m.Model != nil {
				m.Model.ConfigSchema = &ahptypes.ConfigSchema{Type: "object", Properties: map[string]ahptypes.ConfigPropertySchema{"reasoning": *schema}}
			}
		}
	}
	return m
}
func (b *Bridge) ManagementSessions() []bridge.ManagedSession {
	out := []bridge.ManagedSession{}
	b.host.Do(func() {
		for _, s := range b.sessions {
			out = append(out, b.managed(s))
		}
	})
	return out
}
func (b *Bridge) ManagementSession(id string) (bridge.ManagedSession, bool) {
	var m bridge.ManagedSession
	found := false
	b.host.Do(func() {
		if s := b.sessions[ahphost.SessionURI(id)]; s != nil {
			m = b.managed(s)
			found = true
		}
	})
	return m, found
}
func (b *Bridge) StopManagementSession(id string) bool {
	ok := false
	b.host.Do(func() { ok = b.DisposeSession(ahphost.SessionURI(id), false) == nil })
	return ok
}
func (b *Bridge) ManagementConnections() int {
	n := 0
	b.host.Do(func() { n = b.host.ConnectionCountLocked() })
	return n
}
