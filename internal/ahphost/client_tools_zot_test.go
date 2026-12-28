package ahphost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

// Opt-in smoke test with the installed Zot binary, a real continuous worker,
// and a scripted local provider (no credentials or remote model calls).
func TestRealZotCallsClientTool(t *testing.T) {
	binary := os.Getenv("ZOT_AHP_TEST_ZOT")
	if binary == "" {
		t.Skip("set ZOT_AHP_TEST_ZOT to a Zot executable")
	}
	helper := filepath.Join(t.TempDir(), "zot-ahp")
	if out, err := exec.Command("go", "build", "-o", helper, "../../cmd/zot-ahp").CombinedOutput(); err != nil {
		t.Fatalf("build helper: %v %s", err, out)
	}
	h, c, session, chat := toolTestHost(t)
	h.opts.ClientToolsExecutable = helper
	var extension string
	h.Do(func() {
		var err error
		extension, err = h.ClientToolsExtensionLocked(session)
		if err != nil {
			t.Fatal(err)
		}
	})
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"gpt-4o-mini"}]}`))
			return
		}
		var body map[string]any
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("bad provider request")
		}
		n := calls.Add(1)
		delta := map[string]any{"content": "weather was sunny"}
		finish := "stop"
		if n == 1 {
			raw, _ := json.Marshal(body["tools"])
			if !strings.Contains(string(raw), "ahp_call_client_tool") {
				t.Error("Zot did not advertise extension tools")
			}
			args, _ := json.Marshal(map[string]any{"name": toolAlias(c.clientID, "weather"), "arguments": map[string]string{"city": "Berlin"}})
			delta = map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0, "id": "provider-call", "type": "function", "function": map[string]any{"name": "ahp_call_client_tool", "arguments": string(args)}}}}
			finish = "tool_calls"
		} else {
			raw, _ := json.Marshal(body["messages"])
			if !strings.Contains(string(raw), "sunny") {
				t.Error("client result did not enter Zot model context")
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range []map[string]any{delta, {}} {
			raw, _ := json.Marshal(map[string]any{"object": "chat.completion.chunk", "model": "gpt-4o-mini", "choices": []any{map[string]any{"index": 0, "delta": chunk, "finish_reason": func() any {
				if len(chunk) == 0 {
					return finish
				}
				return nil
			}()}}})
			_, _ = w.Write(append(append([]byte("data: "), raw...), []byte("\n\n")...))
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer provider.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	agent, err := zotcontinuous.Open(ctx, zotcontinuous.Options{Zot: zotrpc.Options{Binary: binary, CWD: t.TempDir(), Env: []string{"ZOT_HOME=" + t.TempDir()}, Args: []string{"--provider", "openai", "--model", "gpt-4o-mini", "--base-url", provider.URL, "--api-key", "test", "--no-ext", "--no-mcp", "--no-context-files", "--ext", extension}}})
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Close()
	if err = agent.Prompt(ctx, "get the client weather", nil); err != nil {
		t.Fatal(err)
	}
	id := waitClientCall(t, h)
	completeClientCall(h, c, chat, id)
	for {
		select {
		case ev := <-agent.Events():
			if ev.Type == "done" {
				if calls.Load() < 2 {
					t.Fatal("missing follow-up model call")
				}
				return
			}
		case <-ctx.Done():
			t.Fatal("Zot did not finish client tool turn")
		}
	}
}
