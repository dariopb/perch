// Package clienttools implements the private subprocess adapters used by agents.
package clienttools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

func request(ctx context.Context, url string, frame any) (map[string]json.RawMessage, error) {
	raw, err := json.Marshal(frame)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("client tool broker unavailable")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("client tool broker rejected request")
	}
	var out map[string]json.RawMessage
	err = json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&out)
	return out, err
}
func rpc(method string, params any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": "helper", "method": method, "params": params}
}

// Run serves either MCP stdio or Zot extension wire protocol. stdout carries
// protocol frames only. Each invocation is bound to one private capability URL.
func Run(ctx context.Context, mode, url string, in io.Reader, out io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	send := func(v any) { mu.Lock(); defer mu.Unlock(); _ = json.NewEncoder(out).Encode(v) }
	if mode == "zot" {
		send(map[string]any{"type": "hello", "name": "ahp-client-tools", "version": "1", "capabilities": []string{"tools"}})
	} else if mode != "mcp" {
		return fmt.Errorf("unknown adapter mode")
	}
	var pendingMu sync.Mutex
	pending := map[string]context.CancelFunc{}
	initialized := make(chan struct{})
	var initializedOnce sync.Once
	if mode == "mcp" {
		go func() {
			select {
			case <-ctx.Done():
				return
			case <-initialized:
			}
			tick := time.NewTicker(time.Second)
			defer tick.Stop()
			var previous string
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
					poll, c := context.WithTimeout(ctx, 5*time.Second)
					res, err := request(poll, url, rpc("perch/tools/poll", nil))
					c()
					if err != nil {
						continue
					}
					current := string(res["result"])
					if previous != current {
						send(map[string]any{"jsonrpc": "2.0", "method": "notifications/tools/list_changed"})
					}
					previous = current
				}
			}
		}()
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	scan := bufio.NewScanner(in)
	scan.Buffer(make([]byte, 4096), 4<<20)
	for scan.Scan() {
		var frame map[string]json.RawMessage
		if json.Unmarshal(scan.Bytes(), &frame) != nil {
			continue
		}
		var typ, method, id, name string
		_ = json.Unmarshal(frame["type"], &typ)
		_ = json.Unmarshal(frame["method"], &method)
		_ = json.Unmarshal(frame["id"], &id)
		_ = json.Unmarshal(frame["name"], &name)
		if mode == "zot" {
			switch typ {
			case "hello_ack":
				send(map[string]any{"type": "register_tool", "name": "ahp_list_client_tools", "description": "List client-provided tools with their names, descriptions and input schemas. Discover before calling.", "schema": map[string]any{"type": "object", "properties": map[string]any{}}})
				send(map[string]any{"type": "register_tool", "name": "ahp_call_client_tool", "description": "Execute a client-provided tool discovered with ahp_list_client_tools. Use its exact name and conform arguments to its input schema.", "schema": json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"},"arguments":{"type":"object"}},"required":["name","arguments"]}`)})
				send(map[string]any{"type": "ready"})
				continue
			case "shutdown":
				cancel()
				send(map[string]any{"type": "shutdown_ack"})
				return nil
			case "tool_call":
				method = "tools/call"
				frame["params"] = frame["args"]
				if name == "ahp_list_client_tools" {
					method = "tools/list"
				} else if name != "ahp_call_client_tool" {
					send(map[string]any{"type": "tool_result", "id": id, "is_error": true, "content": []any{map[string]any{"type": "text", "text": "Unknown client tool adapter"}}})
					continue
				}
			default:
				continue
			}
		} else if len(frame["id"]) == 0 || string(frame["id"]) == "null" {
			if method == "notifications/initialized" {
				initializedOnce.Do(func() { close(initialized) })
			}
			if method == "notifications/cancelled" {
				var p struct {
					ID json.RawMessage `json:"requestId"`
				}
				_ = json.Unmarshal(frame["params"], &p)
				pendingMu.Lock()
				if cancel := pending[string(p.ID)]; cancel != nil {
					cancel()
				}
				pendingMu.Unlock()
			}
			continue
		}
		if method == "perch/tools/poll" {
			send(map[string]any{"jsonrpc": "2.0", "id": frame["id"], "error": map[string]any{"code": -32601, "message": "Unsupported MCP method"}})
			continue
		}
		call, callCancel := context.WithTimeout(ctx, 58*time.Second)
		key := string(frame["id"])
		pendingMu.Lock()
		pending[key] = callCancel
		pendingMu.Unlock()
		wg.Add(1)
		go func(frame map[string]json.RawMessage, method, id string) {
			defer wg.Done()
			defer callCancel()
			defer func() { pendingMu.Lock(); delete(pending, key); pendingMu.Unlock() }()
			res, err := request(call, url, rpc(method, frame["params"]))
			if mode == "mcp" {
				if err != nil {
					send(map[string]any{"jsonrpc": "2.0", "id": frame["id"], "error": map[string]any{"code": -32603, "message": err.Error()}})
				} else {
					res["id"] = frame["id"]
					send(res)
				}
				return
			}
			content := []any{}
			isError := false
			if err != nil {
				isError = true
				content = append(content, map[string]any{"type": "text", "text": err.Error()})
			} else if res["error"] != nil {
				isError = true
				content = append(content, map[string]any{"type": "text", "text": string(res["error"])})
			} else if method == "tools/list" {
				content = append(content, map[string]any{"type": "text", "text": string(res["result"])})
			} else {
				var result struct {
					Content    []map[string]any `json:"content"`
					IsError    bool             `json:"isError"`
					Structured json.RawMessage  `json:"structuredContent"`
				}
				_ = json.Unmarshal(res["result"], &result)
				isError = result.IsError
				for _, block := range result.Content {
					if block["type"] == "image" {
						block["mime_type"] = block["mimeType"]
						delete(block, "mimeType")
					}
					if block["type"] != "text" && block["type"] != "image" {
						raw, _ := json.Marshal(block)
						block = map[string]any{"type": "text", "text": string(raw)}
					}
					content = append(content, block)
				}
				if len(result.Structured) > 0 && string(result.Structured) != "null" {
					content = append(content, map[string]any{"type": "text", "text": string(result.Structured)})
				}
			}
			send(map[string]any{"type": "tool_result", "id": id, "is_error": isError, "content": content})
		}(frame, method, id)
	}
	cancel()
	return scan.Err()
}
