package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/microsoft/agent-host-protocol/clients/go/ahpws"
)

// Opt-in: creates disposable sessions on a running host and uses live models.
func TestLiveClientTools(t *testing.T) {
	endpoint := os.Getenv("ZOT_AHP_TEST_LIVE_URL")
	if endpoint == "" {
		t.Skip("set ZOT_AHP_TEST_LIVE_URL to opt into live model calls")
	}
	for _, provider := range []string{"zot", "copilot"} {
		t.Run(provider, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
			defer cancel()
			u, err := url.Parse(endpoint)
			if err != nil {
				t.Fatal("invalid live endpoint")
			}
			if file := os.Getenv("ZOT_AHP_TEST_LIVE_SETTINGS"); file != "" {
				data, err := os.ReadFile(file)
				if err != nil {
					t.Fatal("cannot read live host settings")
				}
				var config settings
				if json.Unmarshal(data, &config) != nil {
					t.Fatal("invalid live host settings")
				}
				if config.Token != nil {
					q := u.Query()
					q.Set("tkn", *config.Token)
					u.RawQuery = q.Encode()
				}
			}
			tr, err := ahpws.Connect(ctx, u.String())
			if err != nil {
				t.Fatal("live AHP connection failed")
			}
			client, err := ahp.Connect(ctx, tr, ahp.DefaultConfig())
			if err != nil {
				t.Fatal("live AHP client initialization failed")
			}
			defer client.Shutdown(context.Background())
			random := make([]byte, 12)
			if _, err := rand.Read(random); err != nil {
				t.Fatal(err)
			}
			nonce := hex.EncodeToString(random)
			clientID := "tool-smoke-" + nonce
			sessionURI := "ahp-session:/tool-smoke-" + provider + "-" + nonce
			if _, err := client.Initialize(ctx, clientID, ahptypes.SupportedProtocolVersions(), nil); err != nil {
				t.Fatal("AHP initialize failed")
			}
			var root ahptypes.SubscribeResult
			if err := client.Request(ctx, "subscribe", map[string]any{"channel": "ahp-root://"}, &root); err != nil {
				t.Fatal("root discovery failed")
			}
			found := false
			if root.Snapshot != nil && root.Snapshot.State.Root != nil {
				for _, agent := range root.Snapshot.State.Root.Agents {
					found = found || agent.Provider == provider
				}
			}
			if !found {
				t.Fatalf("%s not advertised by live host", provider)
			}
			t.Log("provider discovered")
			var ignored any
			if err := client.Request(ctx, "createSession", map[string]any{
				"channel": sessionURI, "provider": provider,
				"workingDirectories": []string{"file://" + t.TempDir()},
			}, &ignored); err != nil {
				t.Fatal("disposable session creation rejected")
			}
			defer func() {
				cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
				defer stop()
				if err := client.Request(cleanup, "disposeSession", map[string]any{"channel": sessionURI}, &ignored); err != nil {
					t.Errorf("cleanup failed: dispose %s manually", sessionURI)
				} else {
					t.Log("disposable session disposed")
				}
			}()
			snapshot := func(channel string) ahptypes.Snapshot {
				t.Helper()
				var out ahptypes.SubscribeResult
				if err := client.Request(ctx, "subscribe", map[string]any{"channel": channel}, &out); err != nil || out.Snapshot == nil {
					t.Fatal("live subscription snapshot failed")
				}
				return *out.Snapshot
			}
			pause := func() {
				t.Helper()
				select {
				case <-time.After(300 * time.Millisecond):
				case <-ctx.Done():
					t.Fatal("live validation timed out")
				}
			}
			var state *ahptypes.SessionState
			for {
				state = snapshot(sessionURI).State.Session
				if state.Lifecycle == ahptypes.SessionLifecycleReady {
					break
				}
				if state.Lifecycle == ahptypes.SessionLifecycleFailed {
					t.Fatal("backend session startup failed")
				}
				pause()
			}
			if state.DefaultChat == nil {
				t.Fatal("ready session has no default chat")
			}
			chatURI := string(*state.DefaultChat)
			snapshot(chatURI)
			dispatch := func(channel, kind string, payload map[string]any) {
				t.Helper()
				payload["type"] = kind
				raw, _ := json.Marshal(payload)
				var action ahptypes.StateAction
				if err := json.Unmarshal(raw, &action); err != nil {
					t.Fatal(err)
				}
				if _, err := client.Dispatch(ctx, channel, action); err != nil {
					t.Fatal("live action delivery failed")
				}
			}
			dispatch(sessionURI, "session/activeClientSet", map[string]any{"activeClient": map[string]any{
				"clientId": clientID, "tools": []any{map[string]any{
					"name": "echo_nonce", "description": "Harmless validation tool. Echoes a nonce and returns a receipt.",
					"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"nonce": map[string]string{"type": "string"}}, "required": []string{"nonce"}, "additionalProperties": false},
				}},
			}})
			registered := func(state *ahptypes.SessionState) bool {
				for _, active := range state.ActiveClients {
					if active.ClientId == clientID && len(active.Tools) == 1 && active.Tools[0].Name == "echo_nonce" {
						return true
					}
				}
				return false
			}
			for !registered(snapshot(sessionURI).State.Session) {
				pause()
			}
			t.Log("tool registered in session state after backend startup")
			prompt := "Validation only. Invoke the client-provided echo_nonce tool once with nonce \"" + nonce + "\". Return the exact receipt from its result. Do not use shell, files, web, or other tools."
			if provider == "zot" {
				prompt += " First discover the tool with ahp_list_client_tools, then call its discovered alias using ahp_call_client_tool."
			}
			dispatch(chatURI, "chat/turnStarted", map[string]any{"turnId": "nonce-check", "startedAt": time.Now().UTC().Format(time.RFC3339Nano),
				"message": map[string]any{"text": prompt, "origin": map[string]any{"kind": "user"}}})
			receipt := "CLIENT_TOOL_OK_" + hex.EncodeToString(random) + "_received"
			executed := map[string]bool{}
			for {
				state = snapshot(sessionURI).State.Session
				for _, needed := range state.InputNeeded {
					request, ok := needed.Value.(*ahptypes.SessionToolClientExecutionRequest)
					if !ok {
						t.Fatal("backend requires interactive approval/input; permission policy left unchanged")
					}
					if request.ClientId != clientID || request.Chat != chatURI || request.TurnId != "nonce-check" || request.ToolCall.ToolName != "echo_nonce" {
						t.Fatal("client execution routed to the wrong owner, turn, chat, or tool")
					}
					if executed[request.ToolCall.ToolCallId] {
						continue
					}
					var input struct {
						Nonce string `json:"nonce"`
					}
					if request.ToolCall.ToolInput == nil || request.ToolCall.ToolInput.Inline == nil ||
						json.Unmarshal([]byte(*request.ToolCall.ToolInput.Inline), &input) != nil || input.Nonce != nonce {
						t.Fatal("tool arguments did not preserve the nonce")
					}
					executed[request.ToolCall.ToolCallId] = true
					dispatch(chatURI, "chat/toolCallComplete", map[string]any{"turnId": request.TurnId, "toolCallId": request.ToolCall.ToolCallId,
						"result": map[string]any{"success": true, "pastTenseMessage": "Echoed nonce",
							"content":           []any{map[string]string{"type": "text", "text": receipt}},
							"structuredContent": map[string]string{"nonce": nonce, "receipt": receipt}}})
					t.Log("client execution received and result submitted")
				}
				chat := snapshot(chatURI).State.Chat
				if len(chat.Turns) != 0 && chat.ActiveTurn == nil {
					if len(executed) != 1 {
						t.Fatalf("expected one invocation, received %d", len(executed))
					}
					answer := ""
					for _, part := range chat.Turns[len(chat.Turns)-1].ResponseParts {
						if text, ok := part.Value.(*ahptypes.MarkdownResponsePart); ok {
							answer += text.Content
						}
					}
					if !strings.Contains(answer, receipt) {
						t.Fatal("model answer did not contain the tool-result receipt")
					}
					if len(snapshot(sessionURI).State.Session.InputNeeded) != 0 {
						t.Fatal("completed execution request remained pending")
					}
					t.Log("model returned the receipt; execution request cleared")
					break
				}
				pause()
			}
			dispatch(sessionURI, "session/activeClientRemoved", map[string]any{"clientId": clientID})
			for {
				present := false
				for _, active := range snapshot(sessionURI).State.Session.ActiveClients {
					present = present || active.ClientId == clientID
				}
				if !present {
					break
				}
				pause()
			}
			t.Log("tool registration withdrawn")
		})
	}
}
