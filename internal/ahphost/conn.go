package ahphost

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"sync"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// ── JSON-RPC framing ────────────────────────────────────────────────────

type inbound struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type notification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type successResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result"`
}

type errorResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   rpcError        `json:"error"`
}

type rpcError struct {
	Code    int32  `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// ProtocolError is an error that maps to a JSON-RPC error response.
type ProtocolError struct {
	Code    int32
	Message string
	Data    any
}

func (e *ProtocolError) Error() string { return e.Message }

// Errorf builds a ProtocolError.
func Errorf(code int32, msg string) *ProtocolError { return &ProtocolError{Code: code, Message: msg} }

func invalidParams(msg string) *ProtocolError {
	return Errorf(ahptypes.ErrorCodeInvalidParams, msg)
}

func methodNotFound(method string) *ProtocolError {
	return Errorf(ahptypes.ErrorCodeMethodNotFound, "Method not found: "+method)
}

// ── Connection ──────────────────────────────────────────────────────────

// Transport is one message-framed, bidirectional client connection.
type Transport interface {
	// Read blocks for the next complete message.
	Read(ctx context.Context) ([]byte, error)
	// Write sends one complete message.
	Write(ctx context.Context, msg []byte) error
	Close() error
}

// Conn is one client connection. Its fields are guarded by the host mutex.
type Conn struct {
	host      *Host
	transport Transport

	clientID string
	isVSCode bool
	subs     map[URI]struct{}

	out       chan []byte
	closeOnce sync.Once
	closed    chan struct{}
}

// send queues a message; it never blocks. A client that cannot keep up is
// disconnected (it will reconnect and replay).
func (c *Conn) send(msg []byte) {
	select {
	case <-c.closed:
	case c.out <- msg:
	default:
		c.host.logf("client %s is not reading; closing its connection", c.clientID)
		c.close()
	}
}

// closeAfterFlush closes the connection once every queued message is written.
func (c *Conn) closeAfterFlush() {
	select {
	case <-c.closed:
	case c.out <- nil:
	default:
		c.close()
	}
}

func (c *Conn) close() {
	c.closeOnce.Do(func() {
		close(c.closed)
		_ = c.transport.Close()
	})
}

// Serve runs a connection until it closes.
func (h *Host) Serve(ctx context.Context, t Transport) {
	c := &Conn{
		host:      h,
		transport: t,
		subs:      map[URI]struct{}{},
		out:       make(chan []byte, 8192),
		closed:    make(chan struct{}),
	}
	h.Do(func() { h.conns[c] = struct{}{} })
	defer func() {
		h.Do(func() {
			delete(h.conns, c)
			if c.clientID != "" && !h.clientConnectedLocked(c.clientID) {
				h.cancelClientToolsLocked("", "", c.clientID)
				for uri, s := range h.sessions {
					for _, active := range s.ActiveClients {
						if active.ClientId == c.clientID {
							h.DispatchLocked(uri, toolAction("session/activeClientRemoved", map[string]any{"clientId": c.clientID}))
							break
						}
					}
				}
			}
		})
		c.close()
	}()

	go func() {
		for {
			select {
			case <-c.closed:
				return
			case msg := <-c.out:
				if msg == nil {
					c.close()
					return
				}
				if err := t.Write(ctx, msg); err != nil {
					c.close()
					return
				}
			}
		}
	}()

	for {
		data, err := t.Read(ctx)
		if err != nil {
			return
		}
		var msg inbound
		if err := json.Unmarshal(data, &msg); err != nil || msg.Method == "" {
			h.debugf("dropping unroutable frame")
			continue
		}
		if len(msg.ID) > 0 && string(msg.ID) != "null" {
			h.handleRequest(c, &msg)
		} else {
			h.handleNotification(c, &msg)
		}
		select {
		case <-c.closed:
			return
		default:
		}
	}
}

func (h *Host) respondLocked(c *Conn, id json.RawMessage, result any, err error) {
	var b []byte
	if err != nil {
		var pe *ProtocolError
		if !errors.As(err, &pe) {
			pe = Errorf(ahptypes.ErrorCodeInternalError, err.Error())
		}
		b, _ = json.Marshal(errorResponse{JSONRPC: "2.0", ID: id, Error: rpcError{Code: pe.Code, Message: pe.Message, Data: pe.Data}})
	} else {
		var mErr error
		b, mErr = json.Marshal(successResponse{JSONRPC: "2.0", ID: id, Result: result})
		if mErr != nil {
			b, _ = json.Marshal(errorResponse{JSONRPC: "2.0", ID: id, Error: rpcError{Code: ahptypes.ErrorCodeInternalError, Message: mErr.Error()}})
		}
	}
	c.send(b)
}

// ── Requests ────────────────────────────────────────────────────────────

var vscodeClientNames = map[string]bool{"vscode-editor-window": true, "vscode-agents-window": true}

func (h *Host) handleRequest(c *Conn, req *inbound) {
	if req.Method == "fetchTurns" {
		h.handleFetchTurns(c, req)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.debugf("← %s", req.Method)
	result, err := h.dispatchRequestLocked(c, req)
	if err != nil {
		h.logf("%s failed", req.Method)
	}
	h.respondLocked(c, req.ID, result, err)
	var pe *ProtocolError
	if req.Method == "initialize" && errors.As(err, &pe) && pe.Code == ahptypes.ErrorCodeUnsupportedProtocolVersion {
		// AHP requires closing after an unsupported-version response.
		c.closeAfterFlush()
	}
}

type channelParams struct {
	Channel URI             `json:"channel"`
	Meta    json.RawMessage `json:"_meta,omitempty"`
}

func decode[T any](raw json.RawMessage) (T, error) {
	var v T
	if len(raw) == 0 {
		return v, nil
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, invalidParams(err.Error())
	}
	return v, nil
}

func (h *Host) dispatchRequestLocked(c *Conn, req *inbound) (any, error) {
	handshake := req.Method == "initialize" || req.Method == "reconnect"
	if handshake && c.clientID != "" {
		return nil, Errorf(ahptypes.ErrorCodeInvalidRequest, "Connection is already initialized")
	}
	if !handshake && req.Method != "ping" && c.clientID == "" {
		return nil, Errorf(ahptypes.ErrorCodeInvalidRequest, "initialize or reconnect must be the first request")
	}

	switch req.Method {
	case "ping":
		return nil, nil
	case "getNetworkDiagnosticsInfo":
		// VS Code extension request, not a core AHP command. zot owns its
		// networking configuration; do not expose provider credentials or
		// proxy environment variables (which can contain credentials).
		os, arch := runtime.GOOS, runtime.GOARCH
		if os == "windows" {
			os = "win32"
		}
		if arch == "amd64" {
			arch = "x64"
		} else if arch == "386" {
			arch = "ia32"
		}
		return map[string]any{
			"version": h.opts.ServerVersion, "os": os, "arch": arch,
			"proxySettings": map[string]string{}, "proxyEnv": map[string]string{},
			"endpoints": []any{},
		}, nil
	case "initialize":
		return h.initializeLocked(c, req.Params)
	case "reconnect":
		return h.reconnectLocked(c, req.Params)
	case "subscribe":
		p, err := decode[ahptypes.SubscribeParams](req.Params)
		if err != nil {
			return nil, err
		}
		return h.subscribeLocked(c, p.Channel)
	case "listSessions":
		items := h.backend.ListSessions()
		if items == nil {
			items = []ahptypes.SessionSummary{}
		}
		return ahptypes.ListSessionsResult{Items: items}, nil
	case "createSession":
		p, err := decode[ahptypes.CreateSessionParams](req.Params)
		if err != nil {
			return nil, err
		}
		if KindOf(p.Channel) != KindSession {
			return nil, invalidParams("createSession requires an ahp-session: channel")
		}
		if h.sessions[p.Channel] != nil {
			return nil, Errorf(ahptypes.ErrorCodeSessionAlreadyExists, "Session already exists: "+p.Channel)
		}
		if p.ActiveClient != nil && p.ActiveClient.ClientId != c.clientID {
			return nil, invalidParams("activeClient.clientId must match the connection")
		}
		if p.ActiveClient != nil {
			if _, reason := h.validateToolActionLocked(p.Channel, ahptypes.StateAction{Value: &ahptypes.SessionActiveClientSetAction{ActiveClient: *p.ActiveClient}}, c.clientID); reason != "" {
				return nil, invalidParams(reason)
			}
		}
		if err := h.backend.CreateSession(p); err != nil {
			return nil, err
		}
		if p.ActiveClient != nil {
			h.DispatchLocked(p.Channel, ahptypes.StateAction{Value: &ahptypes.SessionActiveClientSetAction{Type: ahptypes.ActionTypeSessionActiveClientSet, ActiveClient: *p.ActiveClient}})
		}
		return nil, nil
	case "disposeSession":
		p, err := decode[channelParams](req.Params)
		if err != nil {
			return nil, err
		}
		if h.sessions[p.Channel] == nil {
			return nil, Errorf(ahptypes.ErrorCodeSessionNotFound, "Session not found: "+p.Channel)
		}
		if err := h.backend.DisposeSession(p.Channel, c.isVSCode); err != nil {
			return nil, err
		}
		return nil, nil
	case "completions":
		p, err := decode[ahptypes.CompletionsParams](req.Params)
		if err != nil {
			return nil, err
		}
		// VS Code asks for completions on the session rather than its chat.
		if id, ok := SessionID(p.Channel); ok {
			p.Channel = ChatURI(id)
		}
		res := h.backend.Completions(p)
		if res.Items == nil {
			res.Items = []ahptypes.CompletionItem{}
		}
		return res, nil
	case "resolveSessionConfig":
		p, err := decode[ahptypes.ResolveSessionConfigParams](req.Params)
		if err != nil {
			return nil, err
		}
		return h.backend.ResolveSessionConfig(p), nil
	case "invokeChangesetOperation":
		p, err := decode[ahptypes.InvokeChangesetOperationParams](req.Params)
		if err != nil {
			return nil, err
		}
		backend, ok := h.backend.(interface {
			InvokeChangesetOperation(ahptypes.InvokeChangesetOperationParams) (ahptypes.InvokeChangesetOperationResult, error)
		})
		if !ok {
			return nil, methodNotFound(req.Method)
		}
		return backend.InvokeChangesetOperation(p)
	case "sessionConfigCompletions":
		return ahptypes.SessionConfigCompletionsResult{Items: []ahptypes.SessionConfigValueItem{}}, nil
	case "fetchDeferredTurns":
		return struct{}{}, nil
	case "authenticate", "resourceRequest":
		// No protected resources: credentials stay with zot on the host.
		return struct{}{}, nil
	case "resourceRead", "resourceList", "resourceResolve", "resourceMkdir",
		"resourceWrite", "resourceDelete", "resourceMove", "resourceCopy":
		p, err := decode[ahptypes.ResourceReadParams](req.Params)
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(p.Uri, "zot-attachment:") {
			return h.handleMessageResourceLocked(c, req.Method, p)
		}
		if strings.HasPrefix(p.Uri, "zot-content:/") {
			switch req.Method {
			case "resourceRead":
				return h.readContentLocked(p)
			case "resourceResolve":
				return h.resolveContentLocked(p.Uri)
			default:
				return nil, Errorf(ahptypes.ErrorCodePermissionDenied, "Snapshot content is read-only")
			}
		}
		if h.opts.Resources == nil {
			return nil, methodNotFound(req.Method)
		}
		return h.opts.Resources.Handle(req.Method, req.Params)
	}
	return nil, methodNotFound(req.Method)
}

func (h *Host) bindClientLocked(c *Conn, clientID string) {
	for other := range h.conns {
		if other != c && other.clientID == clientID {
			// A half-open socket from the same client is replaced.
			delete(h.conns, other)
			other.close()
		}
	}
	c.clientID = clientID
	h.knownClients[clientID] = true
}

func (h *Host) initializeLocked(c *Conn, raw json.RawMessage) (any, error) {
	p, err := decode[ahptypes.InitializeParams](raw)
	if err != nil {
		return nil, err
	}
	if p.ClientId == "" {
		return nil, invalidParams("initialize requires a clientId")
	}
	if len(p.ProtocolVersions) == 0 {
		return nil, invalidParams("initialize requires a non-empty protocolVersions array")
	}
	version, err := ahptypes.NegotiateProtocolVersion(p.ProtocolVersions)
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	if version == "" {
		return nil, &ProtocolError{
			Code:    ahptypes.ErrorCodeUnsupportedProtocolVersion,
			Message: "No mutually supported protocol version. Offered: " + strings.Join(p.ProtocolVersions, ", "),
			Data:    ahptypes.UnsupportedProtocolVersionErrorData{SupportedVersions: ahptypes.SupportedProtocolVersions()},
		}
	}
	c.isVSCode = isVSCode(p.ClientInfo, p.Meta)
	h.bindClientLocked(c, p.ClientId)
	if c.isVSCode {
		h.debugf("client %s identified as VS Code", p.ClientId)
	}

	snapshots := []*rawSnapshot{}
	for _, uri := range p.InitialSubscriptions {
		if !h.hasChannelLocked(uri) {
			continue
		}
		c.subs[uri] = struct{}{}
		if s, err := h.snapshotLocked(uri); err == nil {
			snapshots = append(snapshots, s)
		}
	}

	result := map[string]any{
		"protocolVersion": version,
		"serverSeq":       h.seq,
		"snapshots":       snapshots,
		"serverInfo":      ahptypes.Implementation{Name: h.opts.ServerName, Version: strPtr(h.opts.ServerVersion)},
		"environment":     map[string]any{"pathStyle": pathStyle()},
	}
	if h.opts.DefaultDirectory != "" {
		result["defaultDirectory"] = h.opts.DefaultDirectory
	}
	return result, nil
}

func isVSCode(info *ahptypes.Implementation, meta map[string]json.RawMessage) bool {
	if info != nil && vscodeClientNames[info.Name] {
		return true
	}
	_, a := meta["vscode.telemetryLevel"]
	_, b := meta["vscode.clientConnectionKind"]
	return a || b
}

func (h *Host) reconnectLocked(c *Conn, raw json.RawMessage) (any, error) {
	p, err := decode[ahptypes.ReconnectParams](raw)
	if err != nil {
		return nil, err
	}
	if p.ClientId == "" {
		return nil, invalidParams("reconnect requires a clientId")
	}
	known := h.knownClients[p.ClientId]
	h.bindClientLocked(c, p.ClientId)

	missing := []URI{}
	for _, uri := range p.Subscriptions {
		if h.hasChannelLocked(uri) {
			c.subs[uri] = struct{}{}
		} else {
			missing = append(missing, uri)
		}
	}
	if known && h.canReplayFromLocked(p.LastSeenServerSeq) {
		return map[string]any{
			"type":    "replay",
			"actions": h.replayFromLocked(p.LastSeenServerSeq, c.subs),
			"missing": missing,
		}, nil
	}
	snapshots := []*rawSnapshot{}
	for uri := range c.subs {
		if s, err := h.snapshotLocked(uri); err == nil {
			snapshots = append(snapshots, s)
		}
	}
	return map[string]any{"type": "snapshot", "snapshots": snapshots}, nil
}

func (h *Host) subscribeLocked(c *Conn, uri URI) (any, error) {
	if uri == "" {
		return nil, invalidParams("subscribe requires a channel")
	}
	if !h.hasChannelLocked(uri) {
		if KindOf(uri) == KindUnknown {
			return nil, invalidParams("Unsupported channel scheme: " + uri)
		}
		return nil, Errorf(ahptypes.ErrorCodeNotFound, "Channel not found: "+uri)
	}
	c.subs[uri] = struct{}{}
	s, err := h.snapshotLocked(uri)
	if err != nil {
		return nil, err
	}
	return map[string]any{"snapshot": s}, nil
}

// ── Notifications ───────────────────────────────────────────────────────

func (h *Host) handleNotification(c *Conn, msg *inbound) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c.clientID == "" {
		h.debugf("ignoring %s before initialize", msg.Method)
		return
	}
	switch msg.Method {
	case "unsubscribe":
		if p, err := decode[channelParams](msg.Params); err == nil {
			delete(c.subs, p.Channel)
		}
	case "dispatchAction":
		// Do not log action bodies: messages can include attachment bytes and
		// credential-bearing metadata, even when debug tracing is enabled.
		h.debugf("← %s", msg.Method)
		p, err := decode[ahptypes.DispatchActionParams](msg.Params)
		if err != nil {
			h.logf("malformed dispatchAction")
			return
		}
		h.dispatchClientActionLocked(c, p)
	default:
		h.debugf("ignoring notification %s", msg.Method)
	}
}

// clientDispatchable lists the actions a client may dispatch to this host.
var clientDispatchable = map[ahptypes.ActionType]bool{
	ahptypes.ActionTypeRootConfigChanged:           true,
	ahptypes.ActionTypeChatTurnStarted:             true,
	ahptypes.ActionTypeChatTurnCancelled:           true,
	ahptypes.ActionTypeChatToolCallConfirmed:       true,
	ahptypes.ActionTypeChatToolCallComplete:        true,
	ahptypes.ActionTypeChatToolCallContentChanged:  true,
	ahptypes.ActionTypeChatPendingMessageSet:       true,
	ahptypes.ActionTypeChatPendingMessageRemoved:   true,
	ahptypes.ActionTypeChatQueuedMessagesReordered: true,
	ahptypes.ActionTypeChatDraftChanged:            true,
	ahptypes.ActionTypeChatIsReadChanged:           true,
	ahptypes.ActionTypeChatIsArchivedChanged:       true,
	ahptypes.ActionTypeSessionTitleChanged:         true,
	ahptypes.ActionTypeSessionIsReadChanged:        true,
	ahptypes.ActionTypeSessionIsArchivedChanged:    true,
	ahptypes.ActionTypeSessionActiveClientSet:      true,
	ahptypes.ActionTypeSessionActiveClientRemoved:  true,
}

func (h *Host) dispatchClientActionLocked(c *Conn, p ahptypes.DispatchActionParams) {
	channel := p.Channel
	typ := ahptypes.ActionType(ActionType(p.Action))
	// VS Code renames a default chat with session/titleChanged on the chat
	// channel; AHP defines it on the owning session.
	if c.isVSCode && typ == ahptypes.ActionTypeSessionTitleChanged {
		if id, ok := ChatID(channel); ok {
			channel = SessionURI(id)
		}
	}
	if !h.hasChannelLocked(channel) {
		h.debugf("ignoring %s for unknown channel %s", typ, channel)
		return
	}
	origin := &ahptypes.ActionOrigin{ClientId: c.clientID, ClientSeq: p.ClientSeq}
	reject := func(reason string) {
		h.logf("rejecting %s on %s: %s", typ, channel, reason)
		h.commitLocked(ahptypes.ActionEnvelope{Channel: channel, Action: p.Action, Origin: origin, RejectionReason: &reason})
	}
	if !clientDispatchable[typ] {
		reject("Action is not client-dispatchable: " + string(typ))
		return
	}
	prefix := map[Kind]string{KindRoot: "root/", KindSession: "session/", KindChat: "chat/", KindChangeset: "changeset/"}[KindOf(channel)]
	if !strings.HasPrefix(string(typ), prefix) {
		reject(string(typ) + " does not belong on " + channel)
		return
	}
	if reason := validateReducerInput(p.Action); reason != "" {
		reject(reason)
		return
	}
	handled, reason := h.validateToolActionLocked(channel, p.Action, c.clientID)
	if reason != "" {
		reject(reason)
		return
	}
	if !handled {
		if reason := h.backend.ValidateClientAction(channel, p.Action, c.clientID); reason != "" {
			reject(reason)
			return
		}
	}
	h.beforeToolActionLocked(channel, p.Action)
	h.reduceLocked(channel, p.Action)
	h.commitLocked(ahptypes.ActionEnvelope{Channel: channel, Action: p.Action, Origin: origin})
	if v, ok := p.Action.Value.(*ahptypes.ChatToolCallCompleteAction); ok {
		h.finishClientToolLocked(v.ToolCallId, v.Result)
	}
	if !handled {
		h.backend.AfterClientAction(channel, p.Action, c.clientID)
	}
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func pathStyle() string {
	if runtime.GOOS == "windows" {
		return "windows"
	}
	return "posix"
}
