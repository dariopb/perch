package main

import (
	"encoding/json"
	"fmt"
	"os/exec"
)

type mcpServer struct {
	Name, Command string
	Args          []string
}

// Invoke the bridge-supplied MCP stdio adapter, just as an ACP agent would.
func callClientTool(servers []mcpServer) (string, error) {
	if len(servers) != 1 || servers[0].Name != "ahp-client-tools" {
		return "", fmt.Errorf("missing MCP adapter")
	}
	cmd := exec.Command(servers[0].Command, servers[0].Args...)
	in, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err = cmd.Start(); err != nil {
		return "", err
	}
	defer func() { in.Close(); cmd.Process.Kill(); cmd.Wait() }()
	enc, dec := json.NewEncoder(in), json.NewDecoder(out)
	call := func(method string, params any) (json.RawMessage, error) {
		if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": "fake-mcp", "method": method, "params": params}); err != nil {
			return nil, err
		}
		for {
			var frame struct {
				ID     string          `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			if err := dec.Decode(&frame); err != nil {
				return nil, err
			}
			if frame.ID != "fake-mcp" {
				continue
			}
			if len(frame.Error) > 0 {
				return nil, fmt.Errorf("MCP error: %s", frame.Error)
			}
			return frame.Result, nil
		}
	}
	if _, err = call("initialize", map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "fake-copilot", "version": "1"}}); err != nil {
		return "", err
	}
	_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	raw, err := call("tools/list", nil)
	if err != nil {
		return "", err
	}
	var list struct {
		Tools []struct {
			Name string `json:"name"`
		}
	}
	if err = json.Unmarshal(raw, &list); err != nil || len(list.Tools) != 1 {
		return "", fmt.Errorf("expected one client tool: %s", raw)
	}
	result, err := call("tools/call", map[string]any{"name": list.Tools[0].Name, "arguments": map[string]string{"city": "Berlin"}})
	return string(result), err
}
