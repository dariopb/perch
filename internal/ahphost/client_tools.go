package ahphost

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type clientToolCall struct {
	session, chat, turn, client string
	reply                       chan ahptypes.ToolCallResult
}
type toolService struct {
	url       string
	server    *http.Server
	extension string
	listed    [sha256.Size]byte
	observed  bool
	changed   chan struct{}
}

// ClientToolsEndpointLocked provides a private session-scoped MCP endpoint.
// Only bridge-managed processes receive its random capability URL.
func (h *Host) ClientToolsEndpointLocked(session URI) (string, error) {
	if s := h.toolServices[session]; s != nil {
		return s.url, nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	token := make([]byte, 32)
	if _, err = rand.Read(token); err != nil {
		ln.Close()
		return "", err
	}
	path := "/" + hex.EncodeToString(token)
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second}
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			http.NotFound(w, r)
			return
		}
		if r.Method != "POST" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req); err != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		if len(req.ID) == 0 {
			w.WriteHeader(202)
			return
		}
		var result any
		var callErr error
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{"tools": map[string]any{"listChanged": true}}, "serverInfo": map[string]string{"name": "ahp-client-tools", "version": "1"}}
		case "ping":
			result = map[string]any{}
		case "tools/list", "perch/tools/poll":
			h.Do(func() {
				tools := h.clientToolDefinitionsLocked(session)
				result = map[string]any{"tools": tools}
				if svc := h.toolServices[session]; svc != nil && req.Method == "tools/list" {
					fingerprint := toolCatalogFingerprint(tools)
					if !svc.observed || svc.listed != fingerprint {
						svc.observed, svc.listed = true, fingerprint
						close(svc.changed)
						svc.changed = make(chan struct{})
					}
				}
			})
		case "tools/call":
			var p struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if err := json.Unmarshal(req.Params, &p); err != nil {
				callErr = err
			} else {
				ctx, cancel := context.WithTimeout(r.Context(), 55*time.Second)
				defer cancel()
				var res ahptypes.ToolCallResult
				res, callErr = h.callClientTool(ctx, session, p.Name, p.Arguments)
				if callErr == nil {
					result = mcpToolResult(res)
				}
			}
		default:
			callErr = fmt.Errorf("unsupported method")
		}
		w.Header().Set("Content-Type", "application/json")
		response := map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}
		if callErr != nil {
			delete(response, "result")
			response["error"] = map[string]any{"code": -32602, "message": callErr.Error()}
		}
		_ = json.NewEncoder(w).Encode(response)
	})
	url := "http://" + ln.Addr().String() + path
	h.toolServices[session] = &toolService{url: url, server: server, changed: make(chan struct{})}
	go func() { _ = server.Serve(ln) }()
	return url, nil
}

func toolCatalogFingerprint(tools []map[string]any) [sha256.Size]byte {
	raw, _ := json.Marshal(tools)
	return sha256.Sum256(raw)
}

// WaitClientToolsCatalog lets an already-discovering native client refresh
// after list_changed before the next prompt. Lazy and non-notifying clients
// must still be allowed to start their prompt.
func (h *Host) WaitClientToolsCatalog(ctx context.Context, session URI) {
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	for {
		var wait <-chan struct{}
		h.Do(func() {
			svc := h.toolServices[session]
			if svc != nil && svc.observed && svc.listed != toolCatalogFingerprint(h.clientToolDefinitionsLocked(session)) {
				wait = svc.changed
			}
		})
		if wait == nil {
			return
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return
		}
	}
}

func toolAlias(client, name string) string {
	sum := sha256.Sum256([]byte(client + "\x00" + name))
	visible := name
	if len(visible) > 40 {
		visible = visible[:40]
	}
	return "client_" + visible + "_" + hex.EncodeToString(sum[:8])
}
func (h *Host) clientToolDefinitionsLocked(session URI) []map[string]any {
	out := []map[string]any{}
	if s := h.sessions[session]; s != nil {
		for _, c := range s.ActiveClients {
			if !h.clientConnectedLocked(c.ClientId) {
				continue
			}
			for _, t := range c.Tools {
				schema := json.RawMessage(`{"type":"object","properties":{}}`)
				if t.InputSchema != nil {
					schema = *t.InputSchema
				}
				item := map[string]any{"name": toolAlias(c.ClientId, t.Name), "inputSchema": schema}
				if t.Description != nil {
					item["description"] = *t.Description
				}
				if t.Title != nil {
					item["title"] = *t.Title
				}
				if t.OutputSchema != nil {
					item["outputSchema"] = *t.OutputSchema
				}
				out = append(out, item)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["name"].(string) < out[j]["name"].(string) })
	return out
}

// ClientToolsExtensionLocked creates an explicit Zot extension without changing
// the user's ZOT_HOME, project configuration, or installed extensions.
func (h *Host) ClientToolsExtensionLocked(session URI) (string, error) {
	url, err := h.ClientToolsEndpointLocked(session)
	if err != nil {
		return "", err
	}
	s := h.toolServices[session]
	if s.extension != "" {
		return s.extension, nil
	}
	dir, err := os.MkdirTemp("", "perch-tools-")
	if err != nil {
		return "", err
	}
	exe, err := h.clientToolsExecutable()
	if err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	manifest, _ := json.Marshal(map[string]any{"name": "ahp-client-tools", "version": "1", "exec": exe, "args": []string{"--internal-client-tools", "zot", url}, "enabled": true})
	if err = os.WriteFile(filepath.Join(dir, "extension.json"), manifest, 0600); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	s.extension = dir
	return dir, nil
}

func (h *Host) clientToolsExecutable() (string, error) {
	if h.opts.ClientToolsExecutable != "" {
		return h.opts.ClientToolsExecutable, nil
	}
	return os.Executable()
}

// ClientToolsCommandLocked describes the session's private MCP stdio adapter.
func (h *Host) ClientToolsCommandLocked(session URI) (string, []string, error) {
	url, err := h.ClientToolsEndpointLocked(session)
	if err != nil {
		return "", nil, err
	}
	exe, err := h.clientToolsExecutable()
	return exe, []string{"--internal-client-tools", "mcp", url}, err
}

func (h *Host) clientConnectedLocked(id string) bool {
	for c := range h.conns {
		if c.clientID == id {
			select {
			case <-c.closed:
				continue
			default:
				return true
			}
		}
	}
	return false
}
func toolAction(kind string, p map[string]any) ahptypes.StateAction {
	p["type"] = kind
	raw, _ := json.Marshal(p)
	var a ahptypes.StateAction
	if err := json.Unmarshal(raw, &a); err != nil {
		panic(err)
	}
	return a
}
func (h *Host) callClientTool(ctx context.Context, session, name string, args json.RawMessage) (ahptypes.ToolCallResult, error) {
	var pending *clientToolCall
	var id string
	var startErr error
	h.Do(func() {
		if err := ctx.Err(); err != nil {
			startErr = err
			return
		}
		if len(h.toolCalls) >= 128 {
			startErr = fmt.Errorf("too many client tool executions")
			return
		}
		s := h.sessions[session]
		if s == nil {
			startErr = fmt.Errorf("session unavailable")
			return
		}
		var owner string
		var tool ahptypes.ToolDefinition
		for _, c := range s.ActiveClients {
			for _, t := range c.Tools {
				if toolAlias(c.ClientId, t.Name) == name {
					owner = c.ClientId
					tool = t
				}
			}
		}
		if owner == "" || !h.clientConnectedLocked(owner) {
			startErr = fmt.Errorf("tool owner unavailable")
			return
		}
		var chat URI
		for _, ch := range s.Chats {
			if state := h.chats[ch.Resource]; state != nil && state.ActiveTurn != nil {
				if chat != "" {
					startErr = fmt.Errorf("ambiguous active chat")
					return
				}
				chat = ch.Resource
			}
		}
		if chat == "" {
			startErr = fmt.Errorf("no active turn")
			return
		}
		if len(args) == 0 {
			args = json.RawMessage(`{}`)
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal(args, &obj) != nil || obj == nil {
			startErr = fmt.Errorf("arguments must be an object")
			return
		}
		buf := make([]byte, 16)
		if _, err := rand.Read(buf); err != nil {
			startErr = err
			return
		}
		id = "client-tool-" + hex.EncodeToString(buf)
		pending = &clientToolCall{session: session, chat: chat, turn: h.chats[chat].ActiveTurn.Id, client: owner, reply: make(chan ahptypes.ToolCallResult, 1)}
		h.toolCalls[id] = pending
		contributor := map[string]any{"kind": "client", "clientId": owner}
		title := tool.Name
		if tool.Title != nil {
			title = *tool.Title
		}
		h.DispatchLocked(chat, toolAction("chat/toolCallStart", map[string]any{"turnId": pending.turn, "toolCallId": id, "toolName": tool.Name, "displayName": title, "contributor": contributor}))
		h.DispatchLocked(chat, toolAction("chat/toolCallReady", map[string]any{"turnId": pending.turn, "toolCallId": id, "toolInput": string(args), "invocationMessage": title, "confirmed": "not-needed"}))
		// Mirror the running call so the executor needs only a session subscription.
		state := h.chats[chat]
		var running any
		for _, part := range state.ActiveTurn.ResponseParts {
			if tc, ok := part.Value.(*ahptypes.ToolCallResponsePart); ok {
				if v, ok := tc.ToolCall.Value.(*ahptypes.ToolCallRunningState); ok && v.ToolCallId == id {
					running = v
				}
			}
		}
		if running == nil {
			startErr = fmt.Errorf("tool did not enter running state")
			delete(h.toolCalls, id)
			return
		}
		h.DispatchLocked(session, toolAction("session/inputNeededSet", map[string]any{"request": map[string]any{"id": id, "kind": "toolClientExecution", "chat": chat, "turnId": pending.turn, "clientId": owner, "toolCall": running}}))
	})
	if startErr != nil {
		return ahptypes.ToolCallResult{}, startErr
	}
	select {
	case res := <-pending.reply:
		return res, nil
	case <-ctx.Done():
		h.Do(func() { h.failClientToolLocked(id, "Client tool cancelled or timed out") })
		return ahptypes.ToolCallResult{}, ctx.Err()
	}
}
func mcpToolResult(r ahptypes.ToolCallResult) map[string]any {
	content := []any{}
	for _, c := range r.Content {
		switch v := c.Value.(type) {
		case *ahptypes.ToolResultTextContent:
			content = append(content, map[string]any{"type": "text", "text": v.Text})
		case *ahptypes.ToolResultEmbeddedResourceContent:
			if strings.HasPrefix(v.ContentType, "image/") {
				content = append(content, map[string]any{"type": "image", "data": v.Data, "mimeType": v.ContentType})
			} else {
				content = append(content, map[string]any{"type": "resource", "resource": map[string]any{"uri": "ahp-tool:/result", "mimeType": v.ContentType, "blob": v.Data}})
			}
		default:
			raw, _ := json.Marshal(c)
			content = append(content, map[string]any{"type": "text", "text": string(raw)})
		}
	}
	if len(content) == 0 && r.Error != nil {
		content = append(content, map[string]any{"type": "text", "text": string(*r.Error)})
	}
	return map[string]any{"content": content, "isError": !r.Success, "structuredContent": r.StructuredContent}
}
func (h *Host) finishClientToolLocked(id string, result ahptypes.ToolCallResult) {
	p := h.toolCalls[id]
	if p == nil {
		return
	}
	delete(h.toolCalls, id)
	h.DispatchLocked(p.session, toolAction("session/inputNeededRemoved", map[string]any{"id": id}))
	p.reply <- result
}
func (h *Host) failClientToolLocked(id, message string) {
	p := h.toolCalls[id]
	if p == nil {
		return
	}
	a := toolAction("chat/toolCallComplete", map[string]any{"turnId": p.turn, "toolCallId": id, "result": map[string]any{"success": false, "pastTenseMessage": message, "content": []any{map[string]any{"type": "text", "text": message}}}})
	h.DispatchLocked(p.chat, a)
	h.finishClientToolLocked(id, a.Value.(*ahptypes.ChatToolCallCompleteAction).Result)
}
func (h *Host) cancelClientToolsLocked(session, chat, client string) {
	for id, p := range h.toolCalls {
		if (session == "" || p.session == session) && (chat == "" || p.chat == chat) && (client == "" || p.client == client) {
			h.failClientToolLocked(id, "Client tool executor unavailable or turn ended")
		}
	}
}

// CloseClientToolsLocked releases private listeners and outstanding executions.
func (h *Host) CloseClientToolsLocked(session URI) {
	h.cancelClientToolsLocked(session, "", "")
	for uri, s := range h.toolServices {
		if session == "" || session == uri {
			close(s.changed)
			_ = s.server.Close()
			if s.extension != "" {
				_ = os.RemoveAll(s.extension)
			}
			delete(h.toolServices, uri)
		}
	}
}
