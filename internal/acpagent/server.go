// Package acpagent exposes a Perch AHP host as an ACP stdio agent.
package acpagent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/dariopb/perch/internal/ahphost"
	"github.com/dariopb/perch/pkg/ahpclient"
	"github.com/dariopb/perch/pkg/config"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/service"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/urfave/cli/v3"
)

const hostID = "upstream"

func parseEndpoint(endpoint string) (string, string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "/ahp-bridge" || u.Fragment != "" || (u.Scheme != "ws" && u.Scheme != "wss") {
		return "", "", errors.New("expected a ws/wss Perch /ahp-bridge endpoint")
	}
	query, err := url.ParseQuery(u.RawQuery)
	tokens := query["tkn"]
	if err != nil || u.RawQuery != "" && (len(query) != 1 || len(tokens) != 1 || strings.TrimSpace(tokens[0]) == "") {
		return "", "", errors.New("Perch endpoint may contain only one nonempty tkn query parameter")
	}
	u.RawQuery, u.ForceQuery = "", false
	return u.String(), query.Get("tkn"), nil
}

func Command(version string) *cli.Command {
	return &cli.Command{
		Name: "acp", Usage: "Expose a Perch backend as an ACP agent over stdio",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "endpoint", Value: "ws://127.0.0.1:8765/ahp-bridge", Sources: cli.EnvVars("PERCH_ACP_ENDPOINT")},
			&cli.StringFlag{Name: "token-file", Sources: cli.EnvVars("PERCH_ACP_TOKEN_FILE")},
			&cli.StringFlag{Name: "agent", Value: "zot", Usage: "Perch backend: zot or copilot"},
			&cli.StringFlag{Name: "workspace-root", Sources: cli.EnvVars("PERCH_ACP_WORKSPACE_ROOT"), Usage: "Require working directories to be inside this shared path"},
			&cli.StringFlag{Name: "bb-thread-storage", Sources: cli.EnvVars("PERCH_ACP_BB_THREAD_STORAGE"), Usage: "Embed UTF-8 file links from bb's per-thread Attachments directories"},
			&cli.StringFlag{Name: "diagnostics-file", Sources: cli.EnvVars("PERCH_ACP_DIAGNOSTICS_FILE"), Usage: "Append ACP session and MCP catalog diagnostics (no prompt or connection secrets)"},
			&cli.BoolFlag{Name: "allow-model-probes", Usage: "Allow read-only catalog probes from outside the workspace"},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			agent, root := c.String("agent"), c.String("workspace-root")
			endpoint, token, err := parseEndpoint(c.String("endpoint"))
			if err != nil {
				return err
			}
			if c.Args().Len() != 0 || agent != "zot" && agent != "copilot" {
				return errors.New("expected --agent zot or --agent copilot")
			}
			if root != "" {
				if !filepath.IsAbs(root) {
					return errors.New("workspace root must be absolute")
				}
				root, err = filepath.EvalSymlinks(root)
				if err != nil {
					return errors.New("workspace root is unavailable")
				}
			}
			if c.Bool("allow-model-probes") && root == "" {
				return errors.New("--allow-model-probes requires --workspace-root")
			}
			attachments := c.String("bb-thread-storage")
			if attachments != "" {
				if !filepath.IsAbs(attachments) {
					return errors.New("client attachment root must be absolute")
				}
				attachments = filepath.Clean(attachments)
				if filepath.Dir(attachments) == attachments {
					return errors.New("client attachment root must be an upload directory, not the filesystem root")
				}
			}
			if path := c.String("token-file"); path != "" {
				if token != "" {
					return errors.New("use either URL token or --token-file, not both")
				}
				token, err = config.ReadTokenFile(path)
				if err != nil {
					return err
				}
			}
			var diagnostics *os.File
			if path := c.String("diagnostics-file"); path != "" {
				diagnostics, err = os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
				if err != nil {
					return errors.New("Could not open ACP diagnostics file")
				}
				defer diagnostics.Close()
			}
			return serve(ctx, c.Reader, c.Writer, endpoint, token, agent, root, version, attachments, diagnostics, c.Bool("allow-model-probes"))
		},
	}
}

type packet struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return e.Message }

type server struct {
	ctx                                      context.Context
	out                                      *json.Encoder
	wire                                     sync.Mutex
	mu                                       sync.Mutex
	backend                                  *ahpclient.Backend
	endpoint, token, provider, root, version string
	clientAttachmentRoot                     string
	diagnostics                              *os.File
	initialized                              bool
	allowProbes, clientFS                    bool
	clientID                                 string
	sessions                                 map[string]*session
	replies                                  map[string]chan packet
	changed                                  chan struct{}
}

type session struct {
	id, uri, chat, cwd string
	probe              bool
	turn               *turn
	tools              *clientTools
}

func serve(ctx context.Context, in io.Reader, out io.Writer, endpoint, token, provider, root, version, attachments string, diagnostics *os.File, allowProbes bool) error {
	ctx, cancel := context.WithCancel(ctx)
	s := &server{ctx: ctx, out: json.NewEncoder(out), endpoint: endpoint, token: token, provider: provider, root: root, version: version,
		backend: ahpclient.New(ahpclient.Options{DisableProxy: true}), sessions: map[string]*session{}, replies: map[string]chan packet{}, changed: make(chan struct{}, 1),
		allowProbes: allowProbes, clientAttachmentRoot: attachments, diagnostics: diagnostics}
	defer func() {
		s.mu.Lock()
		sessions := s.sessions
		s.sessions = nil
		s.mu.Unlock()
		cleanup, end := context.WithTimeout(ctx, 2*time.Second)
		for _, a := range sessions {
			if a.probe {
				_ = s.dispose(cleanup, a)
			}
			a.tools.close()
		}
		end()
		cancel()
		ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		_ = s.backend.Shutdown(ctx)
	}()
	if closer, ok := in.(io.ReadCloser); ok {
		stop := context.AfterFunc(ctx, func() { _ = closer.Close() })
		defer stop()
	}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 32<<20)
	for sc.Scan() {
		var p packet
		if json.Unmarshal(sc.Bytes(), &p) != nil || p.JSONRPC != "2.0" {
			s.reply(json.RawMessage("null"), nil, &rpcError{-32700, "Invalid ACP message"})
			continue
		}
		if p.Method == "" {
			s.mu.Lock()
			to := s.replies[string(p.ID)]
			delete(s.replies, string(p.ID))
			s.mu.Unlock()
			if to != nil {
				to <- p
			}
			continue
		}
		if p.Method == "session/prompt" && len(p.ID) > 0 {
			s.startPrompt(p)
			continue
		}
		result, err := s.handle(p)
		if len(p.ID) > 0 {
			s.reply(p.ID, result, err)
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	return sc.Err()
}

func (s *server) write(v any) {
	s.wire.Lock()
	defer s.wire.Unlock()
	if s.ctx.Err() == nil {
		_ = s.out.Encode(v)
	}
}

func (s *server) reply(id json.RawMessage, result any, err error) {
	p := packet{JSONRPC: "2.0", ID: id}
	if err != nil {
		if !errors.As(err, &p.Error) {
			p.Error = &rpcError{-32000, err.Error()}
		}
	} else {
		if result == nil {
			result = object{}
		}
		p.Result, _ = json.Marshal(result)
	}
	s.write(p)
}

type object = map[string]any

func invalid(message string) error { return &rpcError{-32602, message} }

func (s *server) update(id string, update object) {
	s.write(object{"jsonrpc": "2.0", "method": "session/update", "params": object{"sessionId": id, "update": update}})
}

func (s *server) connect() error {
	return s.backend.Connect(s.ctx, model.Host{ID: hostID, Endpoint: s.endpoint}, s.token, func(u service.Update) {
		if u.Kind == "connection" {
			s.mu.Lock()
			s.clientID = u.ClientID
			s.mu.Unlock()
		}
		s.recordConfirmation(u)
		select {
		case s.changed <- struct{}{}:
		default:
		}
		s.handleToolUpdate(u)
	})
}

func (s *server) handle(p packet) (any, error) {
	if p.Method == "initialize" {
		var in struct {
			ProtocolVersion    int
			ClientCapabilities struct {
				FS struct{ ReadTextFile, WriteTextFile bool }
			}
		}
		if json.Unmarshal(p.Params, &in) != nil || in.ProtocolVersion < 1 {
			return nil, invalid("Unsupported ACP protocol version")
		}
		s.initialized = true
		s.trace("initialize", "", object{"protocolVersion": in.ProtocolVersion})
		s.clientFS = in.ClientCapabilities.FS.ReadTextFile || in.ClientCapabilities.FS.WriteTextFile
		return object{"protocolVersion": 1, "agentInfo": object{"name": "perch-" + s.provider, "title": "Perch (" + s.provider + ")", "version": s.version},
			"authMethods": []any{}, "agentCapabilities": object{"loadSession": true, "promptCapabilities": object{"image": true, "embeddedContext": true},
				"mcpCapabilities": object{"http": true, "sse": true}, "sessionCapabilities": object{"resume": object{}, "close": object{}, "delete": object{}},
				"_meta": object{"perch.dev/turn-mcp": true}}}, nil
	}
	if !s.initialized {
		return nil, invalid("Initialize ACP first")
	}
	switch p.Method {
	case "session/new", "session/load", "session/resume":
		return s.setup(p)
	case "session/set_config_option", "session/set_model", "session/set_mode":
		return s.configure(p)
	case "session/cancel", "session/close", "session/delete":
		var in struct{ SessionID string }
		if json.Unmarshal(p.Params, &in) != nil {
			return nil, invalid("Invalid session")
		}
		return nil, s.sessionCommand(in.SessionID, p.Method)
	default:
		return nil, &rpcError{-32601, "Method not supported"}
	}
}

var sessionID = regexp.MustCompile(`^acp-[0-9a-f]{32}$`)

func (s *server) setup(p packet) (any, error) {
	var in struct {
		SessionID, CWD string
		MCPServers     []mcpServer
	}
	if json.Unmarshal(p.Params, &in) != nil || !filepath.IsAbs(in.CWD) {
		return nil, invalid("A valid absolute working directory is required")
	}
	id := in.SessionID
	fresh := p.Method == "session/new"
	cwd, resolveErr := filepath.EvalSymlinks(in.CWD)
	outside := false
	if s.root != "" {
		rel, err := filepath.Rel(s.root, cwd)
		outside = err != nil || rel == ".." || strings.HasPrefix(rel, "../")
	}
	probe := false
	if resolveErr != nil || outside {
		// bb pokes the catalog with a session created from its own daemon cwd.
		// Only no-filesystem, no-MCP clients can open one, and it cannot run prompts.
		if !fresh || !s.allowProbes || s.clientFS || len(in.MCPServers) != 0 {
			return nil, invalid("Working directory is unavailable or outside the shared workspace")
		}
		cwd, probe = s.root, true
	}
	if fresh {
		id = "acp-" + model.NewID()
		if probe {
			id = "acp-probe-" + model.NewID()
		}
	} else if !sessionID.MatchString(id) {
		return nil, invalid("Unknown Perch ACP session")
	}
	names := make([]string, 0, len(in.MCPServers))
	for _, entry := range in.MCPServers {
		names = append(names, entry.Name)
	}
	s.trace(p.Method, id, object{"mcpServers": names})
	ctx, cancel := context.WithTimeout(s.ctx, 25*time.Second)
	defer cancel()
	if err := s.connect(); err != nil {
		return nil, err
	}
	a := &session{id: id, uri: "ahp-session:/" + id, cwd: cwd, probe: probe}
	dir := ahphost.PathToFileURI(cwd)
	if fresh {
		if err := s.backend.Request(ctx, hostID, "createSession", ahptypes.CreateSessionParams{
			Channel: a.uri, Provider: &s.provider, WorkingDirectories: []string{dir},
		}, nil); err != nil {
			return nil, err
		}
	}
	success := false
	defer func() {
		if fresh && !success {
			cleanup, end := context.WithTimeout(s.ctx, 2*time.Second)
			defer end()
			_ = s.dispose(cleanup, a)
		}
	}()
	var ready *ahptypes.SessionState
	for {
		state, err := s.backend.Session(ctx, hostID, a.uri)
		if err != nil {
			return nil, err
		}
		if state.Provider != s.provider || len(state.WorkingDirectories) != 1 || state.WorkingDirectories[0] != dir {
			return nil, invalid("Perch session belongs to a different backend or workspace")
		}
		if state.Lifecycle == ahptypes.SessionLifecycleFailed {
			return nil, errors.New("Perch backend failed to start; check sidecar logs and agent configuration")
		}
		if state.Lifecycle == ahptypes.SessionLifecycleReady && state.DefaultChat != nil {
			a.chat = *state.DefaultChat
			ready = state
			break
		}
		if err := wait(ctx, s.changed); err != nil {
			return nil, errors.New("Perch session did not become ready")
		}
	}
	chat, err := s.backend.Chat(ctx, hostID, a.chat)
	if err != nil {
		return nil, err
	}
	opts, err := s.options(ctx, ready)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	old := s.sessions[id]
	if old != nil && old.turn != nil {
		s.mu.Unlock()
		return nil, invalid("Session has an active prompt")
	}
	s.mu.Unlock()
	if a.tools, err = s.registerTools(ctx, a, nil, in.MCPServers); err != nil {
		return nil, err
	}
	s.traceTools("mcp/setup", id, a.tools.defs)
	s.mu.Lock()
	s.sessions[id] = a
	s.mu.Unlock()
	if old != nil {
		old.tools.close()
	}
	if p.Method == "session/load" {
		for _, t := range chat.Turns {
			s.replayMessage(id, t.Message)
			s.render(a, nil, t.ResponseParts, nil, &renderState{})
		}
		if !probe {
			s.emitSessionUsage(a, ready)
		}
	}
	success = true
	return object{"sessionId": id, "configOptions": opts}, nil
}

func (s *server) dispose(ctx context.Context, a *session) error {
	return s.backend.Request(ctx, hostID, "disposeSession", ahptypes.DisposeSessionParams{Channel: a.uri}, nil)
}

func (s *server) sessionCommand(id, method string) error {
	s.mu.Lock()
	a := s.sessions[id]
	if a == nil {
		s.mu.Unlock()
		if method == "session/cancel" {
			return nil
		}
		return invalid("Unknown Perch ACP session")
	}
	t := a.turn
	s.mu.Unlock()
	if method == "session/cancel" {
		if t != nil {
			t.cancel()
		}
		return nil
	}
	if t != nil {
		return invalid("Cancel the active prompt before closing the session")
	}
	if method == "session/delete" || a.probe {
		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		defer cancel()
		if err := s.dispose(ctx, a); err != nil {
			return err
		}
	} else {
		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		defer cancel()
		s.mu.Lock()
		client := s.clientID
		s.mu.Unlock()
		if client != "" {
			if err := s.dispatch(ctx, a.uri, object{"type": "session/activeClientRemoved", "clientId": client}); err != nil {
				return err
			}
		}
	}
	a.tools.close()
	s.mu.Lock()
	delete(s.sessions, id)
	s.mu.Unlock()
	return nil
}

func wait(ctx context.Context, changed <-chan struct{}) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-changed:
	case <-time.After(80 * time.Millisecond):
	}
	return nil
}

func (s *server) dispatch(ctx context.Context, channel string, value any) error {
	action, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var typed ahptypes.StateAction
	if err := json.Unmarshal(action, &typed); err != nil {
		return fmt.Errorf("invalid AHP action: %w", err)
	}
	_, err = s.backend.Dispatch(ctx, hostID, channel, typed)
	return err
}
