package copilotbridge

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/copilotacp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestCopilotInvokesAHPClientToolThroughMCP(t *testing.T) {
	helper := filepath.Join(t.TempDir(), "zot-ahp")
	if out, err := exec.Command("go", "build", "-o", helper, "../../cmd/zot-ahp").CombinedOutput(); err != nil {
		t.Fatalf("build helper: %v %s", err, out)
	}
	cwd := t.TempDir()
	b, h, c := setupWithHostOptions(t, Options{ACP: copilotacp.Options{Binary: fake(t)}, DefaultCWD: cwd, SessionsDir: t.TempDir()}, ahphost.Options{ClientToolsExecutable: helper})
	create(t, b, h, c, "tools", cwd)
	_, sub, err := c.Subscribe(context.Background(), ahphost.SessionURI("tools"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Dispatch(context.Background(), ahphost.SessionURI("tools"), action("session/activeClientSet", map[string]any{"activeClient": map[string]any{"clientId": "test-client", "tools": []any{map[string]any{"name": "weather", "description": "Get weather", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]string{"type": "string"}}, "required": []string{"city"}}}}}}))
	if err != nil {
		t.Fatal(err)
	}
	wait(t, h, func() bool { return len(h.SessionLocked(ahphost.SessionURI("tools")).ActiveClients) == 1 })
	start(t, c, "tools", "turn", "client-tool", nil)
	deadline := time.After(8 * time.Second)
	for {
		select {
		case event := <-sub.Events():
			a, ok := event.(ahp.SubscriptionEventAction)
			if !ok {
				continue
			}
			request, ok := a.Envelope.Action.Value.(*ahptypes.SessionInputNeededSetAction)
			if !ok {
				continue
			}
			p, ok := request.Request.Value.(*ahptypes.SessionToolClientExecutionRequest)
			if !ok {
				continue
			}
			if p.ClientId != "test-client" || p.TurnId != "turn" || p.Chat != ahphost.ChatURI("tools") {
				t.Fatalf("wrong executor: %+v", p)
			}
			dispatch(t, c, "tools", action("chat/toolCallComplete", map[string]any{"turnId": p.TurnId, "toolCallId": p.ToolCall.ToolCallId, "result": map[string]any{"success": true, "pastTenseMessage": "Fetched weather", "content": []any{map[string]string{"type": "text", "text": "sunny"}}}}))
			wait(t, h, func() bool { return len(h.ChatLocked(ahphost.ChatURI("tools")).Turns) == 1 })
			settled(t, b, h, "tools")
			h.Do(func() {
				received := false
				for _, part := range h.ChatLocked(ahphost.ChatURI("tools")).Turns[0].ResponseParts {
					if text, ok := part.Value.(*ahptypes.MarkdownResponsePart); ok && strings.Contains(text.Content, "sunny") {
						received = true
					}
				}
				if !received {
					t.Error("Copilot did not receive the tool result")
				}
			})
			h.Do(func() {
				if len(h.SessionLocked(ahphost.SessionURI("tools")).InputNeeded) != 0 {
					t.Error("execution request not removed")
				}
			})
			return
		case <-deadline:
			t.Fatalf("Copilot did not invoke MCP client tool: %s", chatJSON(h, "tools"))
		}
	}
}
