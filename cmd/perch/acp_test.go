package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestACPSubcommandBridgesPersistentCopilotSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	dir := t.TempDir()
	bin, fake := filepath.Join(dir, "perch"), filepath.Join(dir, "copilot")
	for _, build := range []struct{ output, pkg string }{{bin, "."}, {fake, "../../internal/testdata/fakecopilot"}} {
		if out, err := exec.CommandContext(ctx, "go", "build", "-o", build.output, build.pkg).CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", build.pkg, err, out)
		}
	}
	host := startPersistenceCLIWithArgs(t, ctx, bin, dir, filepath.Join(dir, "settings"), "--agents", "copilot", "--copilot", fake)
	defer host.stop()

	server := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	type request struct {
		City string `json:"city"`
	}
	mcp.AddTool(server, &mcp.Tool{Name: "weather"}, func(_ context.Context, _ *mcp.CallToolRequest, req request) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "sunny in " + req.City}}}, nil, nil
	})
	httpMCP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer httpMCP.Close()
	servers := []map[string]string{{"type": "http", "name": "fixture", "url": httpMCP.URL}}

	start := func() *acpTestClient {
		t.Helper()
		cmd := exec.CommandContext(ctx, bin, "acp", "--agent", "copilot", "--endpoint", host.url, "--workspace-root", dir, "--allow-model-probes")
		cmd.Stderr = io.Discard
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		c := &acpTestClient{t: t, in: in, enc: json.NewEncoder(in), dec: json.NewDecoder(out), cmd: cmd}
		t.Cleanup(c.close)
		c.call("initialize", map[string]any{"protocolVersion": 1}, nil)
		return c
	}
	adapter := start()
	var setup struct {
		SessionID     string
		ConfigOptions []struct{ ID, CurrentValue string }
	}
	adapter.call("session/new", map[string]any{"cwd": filepath.Dir(dir), "mcpServers": []any{}}, &setup)
	probe := setup.SessionID
	if !strings.HasPrefix(probe, "acp-probe-") || len(setup.ConfigOptions) == 0 {
		t.Fatalf("outside-workspace model probe did not discover options: %+v", setup)
	}
	adapter.wantError = "not a model probe"
	adapter.prompt(probe, "must not run", "")
	adapter.call("session/delete", map[string]any{"sessionId": probe}, nil)
	host.request(http.MethodGet, "/sessions/"+probe, http.StatusNotFound, nil)
	adapter.call("session/new", map[string]any{"cwd": dir, "mcpServers": servers}, &setup)
	id := setup.SessionID
	if id == "" || len(setup.ConfigOptions) < 2 {
		t.Fatalf("missing session or native options: %+v", setup)
	}
	set := func(id, option, value string) {
		t.Helper()
		adapter.call("session/set_config_option", map[string]any{"sessionId": id, "configId": option, "value": value}, &setup)
		for _, o := range setup.ConfigOptions {
			if o.ID == option && o.CurrentValue == value {
				return
			}
		}
		t.Fatalf("%s=%s was not reflected in ACP options: %+v", option, value, setup)
	}
	set(id, "reasoning", "high")
	set(id, "model", "other-model")
	text, stop := adapter.prompt(id, "client-tool", "")
	if stop != "end_turn" || !strings.Contains(text, "sunny in Berlin") {
		t.Fatalf("ACP -> AHP -> Copilot -> MCP round trip: %q (%s)", text, stop)
	}
	server.RemoveTools("weather")
	mcp.AddTool(server, &mcp.Tool{Name: "forecast"}, func(_ context.Context, _ *mcp.CallToolRequest, req request) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "rain in " + req.City}}}, nil, nil
	})
	text, _ = adapter.prompt(id, "client-tool", "")
	if !strings.Contains(text, "rain in Berlin") {
		t.Fatalf("same-size MCP catalog change was not applied: %q", text)
	}
	dynamicPrompt := func(id string, servers []map[string]string) string {
		t.Helper()
		adapter.text = ""
		adapter.call("session/prompt", map[string]any{
			"sessionId": id, "prompt": []map[string]string{{"type": "text", "text": "client-tool"}},
			"_meta": map[string]any{"perch.dev/turn-mcp": map[string]any{"mcpServers": servers}},
		}, nil)
		return adapter.text
	}
	var unrelated struct{ SessionID string }
	adapter.call("session/new", map[string]any{"cwd": dir, "mcpServers": []any{}}, &unrelated)
	if text := dynamicPrompt(id, []map[string]string{}); !strings.Contains(text, `"tools":[]`) {
		t.Fatalf("removed MCP tools were still exposed: %q", text)
	}
	if text := dynamicPrompt(id, servers); !strings.Contains(text, "rain in Berlin") {
		t.Fatalf("MCP tools were not added back on the same session: %q", text)
	}
	if text, _ := adapter.prompt(unrelated.SessionID, "client-tool", ""); !strings.Contains(text, `"tools":[]`) {
		t.Fatalf("MCP tools leaked to another session: %q", text)
	}
	adapter.call("session/delete", map[string]any{"sessionId": unrelated.SessionID}, nil)
	text, stop = adapter.prompt(id, "permission execute", "session-allow")
	if stop != "end_turn" || !strings.Contains(text, "selected:session-allow") || !strings.Contains(text, "model:other-model") {
		t.Fatalf("model or approval choice did not reach Copilot: %q (%s)", text, stop)
	}
	adapter.checkApproval("execute", "Allow shell execution?", "command", "fake")
	if _, stop := adapter.prompt(id, "permission fetch", "allow"); stop != "end_turn" {
		t.Fatalf("network approval did not reach Copilot: %s", stop)
	}
	adapter.checkApproval("fetch", "Allow network access?", "url", "https://example.com/")
	if _, stop := adapter.prompt(id, "show usage", ""); stop != "end_turn" {
		t.Fatalf("usage turn did not complete: %s", stop)
	}
	if got := adapter.usage; got["totalTokens"] != 284 || got["inputTokens"] != 250 || got["outputTokens"] != 34 {
		t.Fatalf("ACP result must report deduplicated whole-turn usage: %v", got)
	}
	if got := adapter.context; got.Used != 275 || got.Size != 1000 || len(got.Cost) != 0 {
		t.Fatalf("ACP context update must report root context without a Copilot USD cost: %+v", got)
	}
	if _, stop := adapter.prompt(id, "wait", ""); stop != "cancelled" {
		t.Fatalf("ACP cancel did not settle the original prompt: %s", stop)
	}
	adapter.close()

	adapter = start()
	defer adapter.close()
	adapter.call("session/resume", map[string]any{"sessionId": id, "cwd": dir, "mcpServers": servers}, &setup)
	if setup.SessionID != id || adapter.text != "" {
		t.Fatalf("resume changed identity or replayed history: %+v %q", setup, adapter.text)
	}
	adapter.call("session/load", map[string]any{"sessionId": id, "cwd": dir, "mcpServers": []any{}}, &setup)
	if setup.SessionID != id || !strings.Contains(adapter.text, "sunny in Berlin") {
		t.Fatalf("load did not restore identity or replay history: %+v %q", setup, adapter.text)
	}
	if text, _ := adapter.prompt(id, "client-tool", ""); !strings.Contains(text, `"tools":[]`) {
		t.Fatalf("load did not remove prior tools on the same session: %q", text)
	}
	adapter.call("session/delete", map[string]any{"sessionId": id}, nil)
	host.request(http.MethodGet, "/sessions/"+id, http.StatusNotFound, nil)
}

type acpTestClient struct {
	t         *testing.T
	in        io.WriteCloser
	enc       *json.Encoder
	dec       *json.Decoder
	cmd       *exec.Cmd
	next      int
	text      string
	pick      string
	approval  acpTestApproval
	usage     map[string]int64
	context   acpTestContextUsage
	wantError string
}

type acpTestContextUsage struct {
	Used, Size int64
	Cost       json.RawMessage
}

type acpTestApproval struct {
	Kind     string
	RawInput map[string]string
	Content  []struct{ Content struct{ Text string } }
}

func (c *acpTestClient) checkApproval(kind, label, field, value string) {
	c.t.Helper()
	a := c.approval
	if a.Kind != kind || a.RawInput[field] != value || len(a.Content) != 1 || a.Content[0].Content.Text != label {
		c.t.Fatalf("unexpected %s approval: %+v", kind, a)
	}
}

func (c *acpTestClient) close() {
	if c.cmd != nil {
		_ = c.in.Close()
		if err := c.cmd.Wait(); err != nil {
			c.t.Errorf("ACP process exit: %v", err)
		}
		c.cmd = nil
	}
}

func (c *acpTestClient) send(msg map[string]any) {
	c.t.Helper()
	msg["jsonrpc"] = "2.0"
	if err := c.enc.Encode(msg); err != nil {
		c.t.Fatal(err)
	}
}

func (c *acpTestClient) call(method string, params, result any) {
	c.t.Helper()
	c.next++
	c.send(map[string]any{"id": c.next, "method": method, "params": params})
	for {
		var frame struct {
			ID, Result, Error json.RawMessage
			Method            string
			Params            struct {
				SessionID string
				ToolCall  acpTestApproval
				Update    struct {
					acpTestContextUsage
					SessionUpdate string
					Content       json.RawMessage
				}
			}
		}
		if err := c.dec.Decode(&frame); err != nil {
			c.t.Fatalf("%s: %v", method, err)
		}
		switch frame.Method {
		case "session/update":
			if frame.Params.Update.SessionUpdate == "usage_update" {
				c.context = frame.Params.Update.acpTestContextUsage
			}
			if frame.Params.Update.SessionUpdate == "agent_message_chunk" {
				var content struct{ Text string }
				_ = json.Unmarshal(frame.Params.Update.Content, &content)
				c.text += content.Text
				if content.Text == "waiting" && method == "session/prompt" {
					c.send(map[string]any{"method": "session/cancel", "params": map[string]any{"sessionId": frame.Params.SessionID}})
				}
			}
		case "session/request_permission":
			if c.pick == "" {
				c.t.Fatal("unexpected permission request")
			}
			c.approval = frame.Params.ToolCall
			c.send(map[string]any{"id": frame.ID, "result": map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": c.pick}}})
		case "":
			if c.wantError != "" {
				if !strings.Contains(string(frame.Error), c.wantError) {
					c.t.Fatalf("%s: expected error containing %q, got %s", method, c.wantError, frame.Error)
				}
				c.wantError = ""
				return
			}
			if len(frame.Error) > 0 {
				c.t.Fatalf("%s: %s", method, frame.Error)
			}
			if result != nil && json.Unmarshal(frame.Result, result) != nil {
				c.t.Fatalf("%s: invalid result %s", method, frame.Result)
			}
			return
		}
	}
}

func (c *acpTestClient) prompt(id, text, permission string) (string, string) {
	c.t.Helper()
	c.text, c.pick, c.approval = "", permission, acpTestApproval{}
	var result struct {
		StopReason string
		Usage      map[string]int64
	}
	c.call("session/prompt", map[string]any{"sessionId": id, "prompt": []map[string]string{{"type": "text", "text": text}}}, &result)
	c.usage = result.Usage
	return c.text, result.StopReason
}
