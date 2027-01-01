package acpagent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dariopb/perch/pkg/service"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type nameValue struct{ Name, Value string }

type mcpServer struct {
	Type, Name, Command, URL string
	Args                     []string
	Env, Headers             []nameValue
}

type mcpTool struct {
	session *mcp.ClientSession
	name    string
}

type mcpConnection struct {
	config  mcpServer
	session *mcp.ClientSession
}

type clientTools struct {
	mu       sync.Mutex
	sessions []mcpConnection
	tools    map[string]mcpTool
	defs     []ahptypes.ToolDefinition
	id       string
	pending  map[string]context.CancelFunc
	closed   bool
}

func (t *clientTools) close() { t.retire(nil) }

func (t *clientTools) retire(keep []mcpConnection) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.closed = true
	for _, cancel := range t.pending {
		cancel()
	}
	t.mu.Unlock()
	for _, cs := range t.sessions {
		if !slices.ContainsFunc(keep, func(next mcpConnection) bool { return cs.session == next.session }) {
			_ = cs.session.Close()
		}
	}
}

type mcpHeaders struct {
	origin  url.URL
	headers []nameValue
}

func (r mcpHeaders) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != r.origin.Scheme || req.URL.Host != r.origin.Host || req.URL.User != nil {
		return nil, errors.New("MCP endpoint changed origin")
	}
	copy := req.Clone(req.Context())
	for _, h := range r.headers {
		if strings.EqualFold(h.Name, "Host") {
			continue
		}
		copy.Header.Set(h.Name, h.Value)
	}
	return mcpHTTP.RoundTrip(copy)
}

var mcpHTTP = &http.Transport{ResponseHeaderTimeout: 10 * time.Second, IdleConnTimeout: 30 * time.Second}

func (m mcpServer) transport(cwd string) (mcp.Transport, error) {
	switch m.Type {
	case "", "stdio":
		if m.Command == "" {
			return nil, invalid("Missing MCP stdio command")
		}
		cmd := exec.Command(m.Command, m.Args...)
		cmd.Dir, cmd.Env, cmd.Stderr = cwd, os.Environ(), io.Discard
		for _, e := range m.Env {
			if e.Name == "" || strings.Contains(e.Name, "=") {
				return nil, invalid("Invalid MCP environment variable")
			}
			cmd.Env = append(cmd.Env, e.Name+"="+e.Value)
		}
		return &mcp.CommandTransport{Command: cmd}, nil
	case "http", "sse":
		u, err := url.Parse(m.URL)
		if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || u.Scheme != "http" && u.Scheme != "https" {
			return nil, invalid("Invalid MCP HTTP endpoint")
		}
		httpClient := &http.Client{Transport: mcpHeaders{*u, m.Headers}, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
		if m.Type == "sse" {
			return &mcp.SSEClientTransport{Endpoint: m.URL, HTTPClient: httpClient}, nil
		}
		return &mcp.StreamableClientTransport{Endpoint: m.URL, HTTPClient: httpClient, MaxRetries: -1}, nil
	default:
		return nil, invalid("Unsupported MCP transport")
	}
}

var invalidToolName = regexp.MustCompile(`[^A-Za-z0-9_-]`)

func (s *server) registerTools(ctx context.Context, a *session, previous *clientTools, servers []mcpServer) (*clientTools, error) {
	if len(servers) > 32 {
		return nil, invalid("Too many MCP servers")
	}
	t := &clientTools{id: a.id, tools: map[string]mcpTool{}, pending: map[string]context.CancelFunc{}}
	ok := false
	var opened []*mcp.ClientSession
	defer func() {
		if !ok {
			for _, cs := range opened {
				_ = cs.Close()
			}
		}
	}()
	reused := map[*mcp.ClientSession]bool{}
	for _, entry := range servers {
		var cs *mcp.ClientSession
		if previous != nil {
			for _, old := range previous.sessions {
				if !reused[old.session] && reflect.DeepEqual(old.config, entry) {
					cs = old.session
					reused[cs] = true
					break
				}
			}
		}
		if cs == nil {
			transport, err := entry.transport(a.cwd)
			if err != nil {
				return nil, err
			}
			client := mcp.NewClient(&mcp.Implementation{Name: "perch-acp", Version: s.version}, &mcp.ClientOptions{
				ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) {
					s.trace("mcp/list_changed", a.id, object{"mcpServer": entry.Name})
				},
			})
			cs, err = client.Connect(ctx, transport, nil)
			if err != nil {
				return nil, errors.New("Could not connect to an ACP-supplied MCP server")
			}
			opened = append(opened, cs)
		}
		t.sessions = append(t.sessions, mcpConnection{entry, cs})
		if cs.InitializeResult().Capabilities.Tools == nil {
			continue
		}
		for tool, err := range cs.Tools(ctx, nil) {
			if err != nil {
				return nil, errors.New("Could not list tools from an ACP-supplied MCP server")
			}
			if len(t.defs) >= 128 {
				return nil, invalid("Too many MCP tools")
			}
			name := invalidToolName.ReplaceAllString(entry.Name+"_"+tool.Name, "_")
			if len(name) > 64 {
				name = name[:64]
			}
			if _, exists := t.tools[name]; exists {
				return nil, invalid("ACP-supplied MCP tools have conflicting names")
			}
			schema, err := json.Marshal(tool.InputSchema)
			if err != nil || len(schema) > 64<<10 {
				return nil, invalid("Invalid or oversized MCP tool schema")
			}
			def := ahptypes.ToolDefinition{Name: name, Description: &tool.Description}
			if len(schema) > 0 && string(schema) != "null" {
				raw := json.RawMessage(schema)
				def.InputSchema = &raw
			}
			t.defs = append(t.defs, def)
			t.tools[name] = mcpTool{cs, tool.Name}
		}
	}
	slices.SortFunc(t.defs, func(a, b ahptypes.ToolDefinition) int { return strings.Compare(a.Name, b.Name) })
	ok = true
	return t, nil
}

func (s *server) refreshTools(ctx context.Context, a *session, config *turnMCP) error {
	s.mu.Lock()
	old := a.tools
	s.mu.Unlock()
	var servers []mcpServer
	if config != nil {
		servers = config.MCPServers
	} else {
		for _, entry := range old.sessions {
			servers = append(servers, entry.config)
		}
	}
	next, err := s.registerTools(ctx, a, old, servers)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.sessions[a.id] != a {
		s.mu.Unlock()
		next.retire(old.sessions)
		return context.Canceled
	}
	a.tools = next
	s.mu.Unlock()
	old.retire(next.sessions)
	s.traceTools("mcp/refresh", a.id, next.defs)
	return s.ensureTools(ctx, a, next.defs)
}

func (s *server) ensureTools(ctx context.Context, a *session, defs []ahptypes.ToolDefinition) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	s.mu.Lock()
	client := s.clientID
	s.mu.Unlock()
	if client == "" {
		return errors.New("No connected Perch client for MCP tools")
	}
	registered := func(st *ahptypes.SessionState) bool {
		for _, active := range st.ActiveClients {
			if active.ClientId == client {
				return len(defs) != 0 && slices.EqualFunc(active.Tools, defs, func(a, b ahptypes.ToolDefinition) bool {
					return reflect.DeepEqual(a, b)
				})
			}
		}
		return len(defs) == 0
	}
	st, err := s.backend.Session(ctx, hostID, a.uri)
	if err != nil || registered(st) {
		return err
	}
	action := object{"type": "session/activeClientRemoved", "clientId": client}
	if len(defs) != 0 {
		action = object{"type": "session/activeClientSet", "activeClient": ahptypes.SessionActiveClient{ClientId: client, Tools: defs}}
	}
	if err := s.dispatch(ctx, a.uri, action); err != nil {
		return err
	}
	for wait(ctx, s.changed) == nil {
		st, err := s.backend.Session(ctx, hostID, a.uri)
		if err != nil || registered(st) {
			if err == nil {
				s.traceTools("mcp/publish", a.id, defs)
			}
			return err
		}
	}
	return errors.New("Perch did not confirm MCP tool registration")
}

func (s *server) handleToolUpdate(u service.Update) {
	if u.Kind != "session" || len(u.State) == 0 {
		return
	}
	s.mu.Lock()
	a := s.sessions[strings.TrimPrefix(u.URI, "ahp-session:/")]
	var t *clientTools
	if a != nil {
		t = a.tools
	}
	s.mu.Unlock()
	if t == nil || len(t.defs) == 0 {
		return
	}
	var st ahptypes.SessionState
	if json.Unmarshal(u.State, &st) != nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	active := map[string]bool{}
	for _, needed := range st.InputNeeded {
		call, ok := needed.Value.(*ahptypes.SessionToolClientExecutionRequest)
		if !ok || call.ClientId != u.ClientID {
			continue
		}
		active[call.Id] = true
		if _, seen := t.pending[call.Id]; !seen {
			ctx, cancel := context.WithTimeout(s.ctx, 50*time.Second)
			t.pending[call.Id] = cancel
			go func() {
				defer cancel()
				s.executeTool(ctx, t, call)
			}()
		}
	}
	for id, cancel := range t.pending {
		if !active[id] {
			cancel()
			delete(t.pending, id)
		}
	}
}

func (s *server) executeTool(ctx context.Context, tools *clientTools, call *ahptypes.SessionToolClientExecutionRequest) {
	tool, found := tools.tools[call.ToolCall.ToolName]
	s.trace("mcp/call", tools.id, object{"tool": call.ToolCall.ToolName, "registered": found})
	result := object{"success": false, "pastTenseMessage": "MCP tool failed", "content": []object{{"type": "text", "text": "MCP tool or input unavailable"}}}
	if found && call.ToolCall.ToolInput != nil && call.ToolCall.ToolInput.Inline != nil {
		var args map[string]json.RawMessage
		if json.Unmarshal([]byte(*call.ToolCall.ToolInput.Inline), &args) == nil && args != nil {
			out, err := tool.session.CallTool(ctx, &mcp.CallToolParams{Name: tool.name, Arguments: args})
			if err == nil && out != nil {
				result = mcpResult(out)
			}
		}
	}
	if ctx.Err() == nil {
		_ = s.dispatch(ctx, call.Chat, object{"type": "chat/toolCallComplete", "toolCallId": call.ToolCall.ToolCallId, "turnId": call.TurnId, "result": result})
	}
}

func mcpResult(out *mcp.CallToolResult) object {
	var content []object
	for _, item := range out.Content {
		switch v := item.(type) {
		case *mcp.TextContent:
			content = append(content, object{"type": "text", "text": v.Text})
		case *mcp.ImageContent:
			content = append(content, object{"type": "embeddedResource", "contentType": v.MIMEType, "data": base64.StdEncoding.EncodeToString(v.Data)})
		default:
			raw, err := json.Marshal(v)
			if err == nil {
				content = append(content, object{"type": "text", "text": string(raw)})
			}
		}
	}
	result := object{"success": !out.IsError, "pastTenseMessage": "Called MCP tool", "content": content}
	if data, err := json.Marshal(out.StructuredContent); err == nil && len(data) > 0 && data[0] == '{' {
		result["structuredContent"] = json.RawMessage(data)
	}
	return result
}
