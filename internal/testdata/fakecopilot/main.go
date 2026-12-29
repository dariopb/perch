// A scripted ACP agent used by transport/bridge tests. It never calls a model.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var out sync.Mutex

func send(v any) { out.Lock(); defer out.Unlock(); _ = json.NewEncoder(os.Stdout).Encode(v) }
func response(id json.RawMessage, result any) {
	send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}
func update(sid string, u any) {
	send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": sid, "update": u}})
}

type entry struct {
	Text, Reply string
	Prompt      []json.RawMessage
}

func configOptions(model, reasoning, permissions string) []any {
	options := []any{map[string]any{"type": "select", "id": "model", "category": "model", "currentValue": model}}
	if os.Getenv("FAKE_ACP_NO_PERMISSIONS") == "" {
		options = append(options, map[string]any{"type": "select", "id": "allow_all", "name": "Permissions", "category": "permissions", "currentValue": permissions, "options": []any{
			map[string]string{"value": "off", "name": "Manual"},
			map[string]string{"value": "auto", "name": "Assisted"},
			map[string]string{"value": "on", "name": "Allow All"},
		}})
	}
	if model != "other-model" && os.Getenv("FAKE_ACP_NO_REASONING") == "" {
		options = append(options, map[string]any{"type": "select", "id": "reasoning_effort", "category": "thought_level", "currentValue": reasoning, "options": []any{
			map[string]string{"value": "minimal", "name": "Minimal"},
			map[string]string{"value": "medium", "name": "Medium"},
			map[string]string{"value": "high", "name": "High"},
		}})
	}
	return options
}

func main() {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64<<10), 32<<20)
	var sid string
	var mcpServers []mcpServer
	var history []entry
	var mu sync.Mutex
	waiters := map[string]chan json.RawMessage{}
	var cancel chan struct{}
	store := os.Getenv("FAKE_ACP_STORE")
	model := "fake-model"
	reasoning := "medium"
	permissions := "off"
	usageEvents := false
	for scanner.Scan() {
		var f struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal(scanner.Bytes(), &f) != nil {
			return
		}
		if f.Method == "" {
			mu.Lock()
			ch := waiters[string(f.ID)]
			mu.Unlock()
			if ch != nil {
				ch <- f.Result
			}
			continue
		}
		var p map[string]json.RawMessage
		_ = json.Unmarshal(f.Params, &p)
		switch f.Method {
		case "initialize":
			var capabilities struct {
				ClientCapabilities struct {
					Meta map[string]struct {
						Events []string `json:"events"`
					} `json:"_meta"`
				} `json:"clientCapabilities"`
			}
			_ = json.Unmarshal(f.Params, &capabilities)
			for _, name := range capabilities.ClientCapabilities.Meta["github.com/copilot"].Events {
				if name == "assistant.usage" {
					usageEvents = true
				}
			}
			response(f.ID, map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"loadSession": true, "promptCapabilities": map[string]bool{"image": true}}})
		case "session/new", "session/load":
			_ = json.Unmarshal(p["mcpServers"], &mcpServers)
			var cwd string
			_ = json.Unmarshal(p["cwd"], &cwd)
			sid = "fake-" + filepath.Base(cwd)
			if f.Method == "session/load" {
				if gate := os.Getenv("FAKE_ACP_LOAD_GATE"); gate != "" {
					for {
						if _, err := os.Stat(gate); err == nil {
							break
						} else if !os.IsNotExist(err) {
							os.Exit(3)
						}
						time.Sleep(5 * time.Millisecond)
					}
				}
				_ = json.Unmarshal(p["sessionId"], &sid)
				if data, err := os.ReadFile(store + "-" + sid); err == nil {
					_ = json.Unmarshal(data, &history)
				}
				for _, e := range history {
					if len(e.Prompt) == 0 {
						update(sid, map[string]any{"sessionUpdate": "user_message_chunk", "content": map[string]string{"type": "text", "text": e.Text}})
					}
					for _, block := range e.Prompt {
						update(sid, map[string]any{"sessionUpdate": "user_message_chunk", "content": block})
					}
					update(sid, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": e.Reply}})
				}
			}
			response(f.ID, map[string]any{"sessionId": sid, "configOptions": configOptions(model, reasoning, permissions), "models": map[string]any{"currentModelId": model, "availableModels": []any{map[string]string{"modelId": model, "name": "Fake Model"}, map[string]string{"modelId": "other-model", "name": "Other Model"}}}})
		case "session/set_model":
			_ = json.Unmarshal(p["modelId"], &model)
			update(sid, map[string]any{"sessionUpdate": "config_option_update", "configOptions": configOptions(model, reasoning, permissions)})
			if model == "delayed-model" {
				update(sid, map[string]any{"sessionUpdate": "current_model_update", "currentModelId": model})
				id := append(json.RawMessage(nil), f.ID...)
				go func() { time.Sleep(100 * time.Millisecond); response(id, map[string]any{}) }()
			} else {
				response(f.ID, map[string]any{})
			}
		case "session/set_config_option":
			var configID, value string
			_ = json.Unmarshal(p["configId"], &configID)
			_ = json.Unmarshal(p["value"], &value)
			rejected := configID != "reasoning_effort" && configID != "allow_all"
			if configID == "reasoning_effort" {
				rejected = model == "other-model" || os.Getenv("FAKE_ACP_REJECT_REASONING") != ""
			}
			if configID == "allow_all" {
				rejected = os.Getenv("FAKE_ACP_REJECT_PERMISSIONS") != ""
			}
			if rejected {
				send(map[string]any{"jsonrpc": "2.0", "id": f.ID, "error": map[string]any{"code": -32602, "message": "PRIVATE_UPSTREAM locked effort"}})
				continue
			}
			previous := configOptions(model, reasoning, permissions)
			if configID == "allow_all" {
				permissions = value
			} else {
				reasoning = value
			}
			options := configOptions(model, reasoning, permissions)
			id := append(json.RawMessage(nil), f.ID...)
			current := sid
			go func() {
				if os.Getenv("FAKE_ACP_DELAY_REASONING") != "" {
					update(current, map[string]any{"sessionUpdate": "config_option_update", "configOptions": previous})
					time.Sleep(150 * time.Millisecond)
				}
				update(current, map[string]any{"sessionUpdate": "config_option_update", "configOptions": options})
				response(id, map[string]any{"configOptions": options})
			}()
		case "session/prompt":
			var prompt []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			_ = json.Unmarshal(p["prompt"], &prompt)
			text := ""
			for _, b := range prompt {
				if b.Type == "text" {
					text += b.Text
				}
			}
			mu.Lock()
			cancel = make(chan struct{})
			stop := cancel
			mu.Unlock()
			id := append(json.RawMessage(nil), f.ID...)
			current := sid
			currentModel := model
			var blocks []json.RawMessage
			_ = json.Unmarshal(p["prompt"], &blocks)
			go func() {
				if text == "client-tool" {
					result, err := callClientTool(mcpServers)
					if err != nil {
						result = err.Error()
					}
					update(current, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": result}})
					response(id, map[string]string{"stopReason": "end_turn"})
					return
				}
				decision := ""
				if strings.Contains(text, "wait") {
					update(current, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "waiting"}})
					<-stop
					response(id, map[string]string{"stopReason": "cancelled"})
					return
				}
				if strings.Contains(text, "crash") {
					os.Exit(2)
				}
				if strings.Contains(text, "permission") {
					tool := map[string]any{"toolCallId": "tool-1", "title": "Test tool", "status": "pending", "content": []any{}, "rawInput": map[string]string{"command": "fake"}}
					switch text {
					case "permission fetch":
						tool["kind"] = "fetch"
						tool["rawInput"] = map[string]string{"url": "https://example.com/"}
					case "permission execute":
						tool["kind"] = "execute"
					}
					update(current, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tool-1", "title": "Test tool", "status": "pending", "content": []any{}})
					ch := make(chan json.RawMessage, 1)
					mu.Lock()
					waiters[`"permission-1"`] = ch
					mu.Unlock()
					send(map[string]any{"jsonrpc": "2.0", "id": "permission-1", "method": "session/request_permission", "params": map[string]any{"sessionId": current, "toolCall": tool, "options": []any{map[string]string{"optionId": "allow", "name": "Allow once", "kind": "allow_once"}, map[string]string{"optionId": "session-allow", "name": "Allow for session", "kind": "allow_always"}, map[string]string{"optionId": "deny", "name": "Deny once", "kind": "reject_once"}}}})
					var result json.RawMessage
					select {
					case result = <-ch:
					case <-stop:
						response(id, map[string]string{"stopReason": "cancelled"})
						return
					}
					mu.Lock()
					delete(waiters, `"permission-1"`)
					mu.Unlock()
					var selected struct {
						Outcome struct {
							OptionID string `json:"optionId"`
						} `json:"outcome"`
					}
					_ = json.Unmarshal(result, &selected)
					decision = " selected:" + selected.Outcome.OptionID
					update(current, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tool-1", "status": "completed", "content": []any{map[string]any{"type": "content", "content": map[string]string{"type": "text", "text": "selected:" + selected.Outcome.OptionID}}}})
				}
				reply := "reply:" + text + " model:" + currentModel + decision
				update(current, map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]string{"type": "text", "text": "thinking"}})
				for _, chunk := range []string{"reply:", strings.TrimPrefix(reply, "reply:")} {
					update(current, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": chunk}})
				}
				if usageEvents && strings.Contains(text, "usage") {
					event := func(id, kind, agent string, data any) {
						send(map[string]any{"jsonrpc": "2.0", "method": "github.com/copilot/sessionEvent", "params": map[string]any{
							"sessionId": current, "id": id, "type": kind, "agentId": agent, "data": data,
						}})
					}
					usage := map[string]any{"model": currentModel, "inputTokens": 100, "outputTokens": 10, "cacheReadTokens": 60, "accounting": map[string]any{"sourceSessionId": current, "usageId": "root-1"}}
					event("root-1", "assistant.usage", "", usage)
					event("root-1-replayed", "assistant.usage", "", usage)
					event("child-1", "assistant.usage", "child", map[string]any{"model": "child-model", "inputTokens": 30, "outputTokens": 4})
					event("root-2", "assistant.usage", "", map[string]any{"model": currentModel, "inputTokens": 120, "outputTokens": 20, "cacheReadTokens": 80})
					event("context", "session.usage_info", "", map[string]any{"currentTokens": 275, "tokenLimit": 1000})
					event("child-context", "session.usage_info", "child", map[string]any{"currentTokens": 999, "tokenLimit": 2000})
				}
				mu.Lock()
				history = append(history, entry{Text: text, Reply: reply, Prompt: blocks})
				if store != "" {
					data, _ := json.Marshal(history)
					_ = os.WriteFile(store+"-"+current, data, 0600)
				}
				mu.Unlock()
				response(id, map[string]string{"stopReason": "end_turn"})
			}()
		case "session/cancel":
			mu.Lock()
			if cancel != nil {
				close(cancel)
				cancel = nil
			}
			mu.Unlock()
		default:
			send(map[string]any{"jsonrpc": "2.0", "id": f.ID, "error": map[string]any{"code": -32601, "message": fmt.Sprintf("Unknown method %s", f.Method)}})
		}
	}
}
