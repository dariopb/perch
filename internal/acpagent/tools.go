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
	"regexp"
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

type clientTools struct {
	mu       sync.Mutex
	sessions []*mcp.ClientSession
	tools    map[string]mcpTool
	defs     []ahptypes.ToolDefinition
	pending  map[string]context.CancelFunc
	closed   bool
}

func (t *clientTools) close() {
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
		_ = cs.Close()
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

func (s *server) registerTools(ctx context.Context, cwd string, servers []mcpServer) (*clientTools, error) {
	if len(servers) > 32 {
		return nil, invalid("Too many MCP servers")
	}
	t := &clientTools{tools: map[string]mcpTool{}, pending: map[string]context.CancelFunc{}}
	ok := false
	defer func() {
		if !ok {
			t.close()
		}
	}()
	for _, entry := range servers {
		transport, err := entry.transport(cwd)
		if err != nil {
			return nil, err
		}
		client := mcp.NewClient(&mcp.Implementation{Name: "perch-acp", Version: s.version}, nil)
		cs, err := client.Connect(ctx, transport, nil)
		if err != nil {
			return nil, errors.New("Could not connect to an ACP-supplied MCP server")
		}
		t.sessions = append(t.sessions, cs)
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
	ok = true
	return t, nil
}

func (s *server) ensureTools(ctx context.Context, a *session) error {
	if len(a.tools.defs) == 0 {
		return nil
	}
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
			if active.ClientId == client && len(active.Tools) == len(a.tools.defs) {
				return true
			}
		}
		return false
	}
	st, err := s.backend.Session(ctx, hostID, a.uri)
	if err != nil || registered(st) {
		return err
	}
	if err := s.dispatch(ctx, a.uri, object{"type": "session/activeClientSet", "activeClient": ahptypes.SessionActiveClient{ClientId: client, Tools: a.tools.defs}}); err != nil {
		return err
	}
	for wait(ctx, s.changed) == nil {
		st, err := s.backend.Session(ctx, hostID, a.uri)
		if err != nil || registered(st) {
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
	s.mu.Unlock()
	if a == nil || a.tools == nil || len(a.tools.defs) == 0 {
		return
	}
	var st ahptypes.SessionState
	if json.Unmarshal(u.State, &st) != nil {
		return
	}
	t := a.tools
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
