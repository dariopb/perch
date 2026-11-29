package bridge_test

import (
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/fakeopenai"
	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

func TestRealContinuousHost(t *testing.T) {
	testRealContinuousHost(t, false)
}

func TestRealContinuousPersistentStore(t *testing.T) {
	testRealContinuousHost(t, true)
}

func testRealContinuousHost(t *testing.T, durable bool) {
	t.Helper()
	bin := os.Getenv("ZOT_BIN")
	if bin == "" {
		t.Skip("set ZOT_BIN to test the installed continuous host protocol")
	}
	llm := httptest.NewServer(&fakeopenai.Server{})
	defer llm.Close()
	work := t.TempDir()
	if err := os.WriteFile(work+"/README.md", []byte("# hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	opts := zotcontinuous.Options{Zot: zotrpc.Options{Binary: bin, CWD: work, Args: []string{"--provider", "openai", "--model", "gpt-4o-mini", "--base-url", llm.URL, "--no-ext", "--no-mcp", "--no-skill", "--no-context-files"}, Env: []string{"ZOT_HOME=" + t.TempDir(), "OPENAI_API_KEY=synthetic-key"}}}
	if durable {
		opts.Store = t.TempDir()
	}
	owner, err := zotcontinuous.Open(ctxT(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { owner.Close(); <-owner.Done() })
	models, err := owner.GetModels(ctxT())
	if err != nil || len(models) == 0 {
		t.Fatalf("models: %v %v", models, err)
	}
	run := func(prompt string) {
		t.Helper()
		if err := owner.Prompt(ctxT(), prompt, nil); err != nil {
			t.Fatal(err)
		}
		var text strings.Builder
		tool := false
		timeout := time.After(20 * time.Second)
		for {
			select {
			case ev, ok := <-owner.Events():
				if !ok {
					t.Fatalf("host closed: %v", owner.Err())
				}
				if ev.Type == "text_delta" {
					text.WriteString(ev.Delta)
				}
				if ev.Type == "tool_result" {
					tool = true
				}
				if ev.Type == "error" || (ev.Type == "turn_end" && ev.Stop == "error") {
					t.Fatalf("host error: %+v", ev)
				}
				if ev.Type == "done" {
					if !tool || !strings.Contains(text.String(), "hello") {
						t.Fatalf("projected result: tool=%v text=%q", tool, text.String())
					}
					return
				}
			case <-timeout:
				t.Fatal("real continuous turn timed out")
			}
		}
	}
	run("read README.md")
	attached, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Endpoint: owner.Endpoint(), Conversation: owner.ConversationID()})
	if err != nil {
		t.Fatal(err)
	}
	if len(attached.Initial().Entries) < 3 {
		t.Fatal("existing history missing")
	}
	historyCount := len(attached.Initial().Entries)
	attached.Close()
	<-attached.Done()
	if durable {
		opts.Conversation = owner.ConversationID()
		oldEndpoint := owner.Endpoint()
		owner.Close()
		<-owner.Done()
		if _, err := os.Stat(opts.Store); err != nil {
			t.Fatalf("durable store removed on close: %v", err)
		}
		reopened, err := zotcontinuous.Open(ctxT(), opts)
		if err != nil {
			t.Fatal(err)
		}
		owner = reopened
		if owner.Endpoint() == oldEndpoint || owner.ConversationID() != opts.Conversation || len(owner.Initial().Entries) != historyCount {
			t.Fatalf("reopened identity/history: endpoint=%s conversation=%s entries=%d", owner.Endpoint(), owner.ConversationID(), len(owner.Initial().Entries))
		}
	}
	// Both an external detach and a managed restart must allow continuation.
	run("read README.md")
}
