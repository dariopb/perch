package bridge_test

// Integration test against a real zot binary. Opt in with ZOT_BIN=/path/to/zot.
// zot talks to fakeopenai, a local scripted chat-completions endpoint, the
// same way zot's own tests do, so no API key or network is needed.

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/perch/internal/ahphost"
	"github.com/dariopb/perch/internal/bridge"
	"github.com/dariopb/perch/internal/fakeopenai"
	"github.com/dariopb/perch/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestRealZot(t *testing.T) {
	bin := os.Getenv("ZOT_BIN")
	if bin == "" {
		t.Skip("set ZOT_BIN to run against a real zot binary")
	}
	helper := filepath.Join(t.TempDir(), "perch")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", helper, "../../cmd/perch").CombinedOutput(); err != nil {
		t.Fatalf("build perch client tools helper: %v\n%s", err, out)
	}
	llm := &fakeopenai.Server{}
	srv := httptest.NewServer(llm)
	defer srv.Close()

	work := t.TempDir()
	os.WriteFile(filepath.Join(work, "README.md"), []byte("# hello\n"), 0o644)
	if err := os.WriteFile(filepath.Join(work, "notes.txt"), []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	zopts := zotrpc.Options{
		Binary: bin, CWD: work, Stderr: os.Stderr,
		Args: []string{"--provider", "openai", "--model", "gpt-4o-mini", "--base-url", srv.URL, "--no-ext", "--no-skills"},
		Env:  []string{"ZOT_HOME=" + t.TempDir(), "OPENAI_API_KEY=synthetic-key"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, models, err := bridge.Probe(ctx, zopts, "rpc-secret")
	if err != nil {
		t.Fatalf("probe real zot: %v", err)
	}
	t.Logf("real zot: provider=%s model=%s models=%d", st.Provider, st.Model, len(models))
	info := bridge.AgentInfo(st, models)
	if len(info.Models) == 0 || info.Models[0].Id != "gpt-4o-mini" {
		t.Fatalf("agent models: %+v", info.Models)
	}

	logf := testLog(t)
	h := ahphost.New(ahphost.Options{
		ServerName: "perch", Resources: &ahphost.LocalFiles{}, Logf: logf, ClientToolsExecutable: helper,
	}, []ahptypes.AgentInfo{info})
	b := bridge.New(h, bridge.Options{LegacyRPC: true, Zot: zopts, RPCToken: "rpc-secret", DefaultCWD: work, DefaultModel: st.Model, Logf: logf})
	ws := &ahphost.WebSocketServer{Host: h, Token: token}
	ln, err := ws.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Shutdown(); ln.Close() })
	e := &env{t: t, url: "ws://" + ln.Addr().String() + "/ahp-bridge?tkn=" + token, workdir: work}

	c := e.connect("real-client", true)
	_, chat, sub, mirror := c.newSession("real1", work)

	// 1. A tool round trip: zot reads the file through its own read tool.
	startTurn(t, c, chat, "t1", "what is in the readme?", nil)
	end := waitAction(t, sub, turnEnded, mirror)
	if !isType[*ahptypes.ChatTurnCompleteAction](end) {
		t.Fatalf("turn 1 ended with %s", canonical(t, end.Action))
	}
	reqs := llm.Requests()
	if len(reqs) == 0 {
		t.Fatal("zot did not make a model request")
	}
	tools, _ := reqs[0]["tools"].([]any)
	advertised := make(map[string]bool)
	for _, entry := range tools {
		tool, _ := entry.(map[string]any)
		function, _ := tool["function"].(map[string]any)
		if name, ok := function["name"].(string); ok {
			advertised[name] = true
		}
	}
	for _, name := range []string{"ahp_list_client_tools", "ahp_call_client_tool"} {
		if !advertised[name] {
			t.Errorf("zot did not advertise %s: the ahp-client-tools extension did not load", name)
		}
	}
	var sawTool bool
	var answer strings.Builder
	for _, p := range mirror.Turns[0].ResponseParts {
		switch v := p.Value.(type) {
		case *ahptypes.ToolCallResponsePart:
			done, ok := v.ToolCall.Value.(*ahptypes.ToolCallCompletedState)
			if !ok || !done.Success || done.ToolName != "read" {
				t.Fatalf("tool call: %s", canonical(t, v))
			}
			if !strings.Contains(canonical(t, done.Content), "# hello") {
				t.Fatalf("read result missing file contents: %s", canonical(t, done.Content))
			}
			sawTool = true
		case *ahptypes.MarkdownResponsePart:
			answer.WriteString(v.Content)
		}
	}
	if !sawTool || answer.String() != "Done. # hello" {
		t.Fatalf("tool=%v answer=%q\n%s", sawTool, answer.String(), canonical(t, mirror.Turns[0]))
	}

	// 2. A follow-up keeps zot's conversation context.
	startTurn(t, c, chat, "t2", "thanks", nil)
	end = waitAction(t, sub, turnEnded, mirror)
	if !isType[*ahptypes.ChatTurnCompleteAction](end) {
		t.Fatalf("turn 2 ended with %s", canonical(t, end.Action))
	}
	reqs = llm.Requests()
	lastReq := reqs[len(reqs)-1]
	if n := len(lastReq["messages"].([]any)); n < 5 {
		t.Fatalf("follow-up sent only %d messages; history lost", n)
	}

	// 3. Cancel a streaming turn, then continue.
	startTurn(t, c, chat, "t3", "go slow", nil)
	waitAction(t, sub, isType[*ahptypes.ChatDeltaAction], mirror)
	cancelA := &ahptypes.ChatTurnCancelledAction{Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: "t3"}
	if _, err := c.Dispatch(ctxT(), chat, ahptypes.StateAction{Value: cancelA}); err != nil {
		t.Fatal(err)
	}
	waitAction(t, sub, func(e ahptypes.ActionEnvelope) bool { return endedTurnID(e) == "t3" }, mirror)
	startTurn(t, c, chat, "t4", "hello again", nil)
	end = waitAction(t, sub, func(e ahptypes.ActionEnvelope) bool { return endedTurnID(e) == "t4" }, mirror)
	if !isType[*ahptypes.ChatTurnCompleteAction](end) {
		t.Fatalf("turn 4 ended with %s", canonical(t, end.Action))
	}
	for _, p := range mirror.Turns[3].ResponseParts {
		if m, ok := p.Value.(*ahptypes.MarkdownResponsePart); ok && strings.Contains(m.Content, "tick") {
			t.Fatalf("cancelled stream leaked into the next turn: %q", m.Content)
		}
	}
	// 4. Actual bash edits appear as read-only changesets, without Git.
	csSub, changes := subscribeChangeset(t, c, "real1")
	if changes.Status != ahptypes.ChangesetStatusReady {
		waitChangeset(t, csSub, changes, changesetReady)
	}
	startTurn(t, c, chat, "t5", "run printf 'changed\\n' > notes.txt", nil)
	end = waitAction(t, sub, turnEnded, mirror)
	if !isType[*ahptypes.ChatTurnCompleteAction](end) {
		t.Fatalf("bash turn ended with %s", canonical(t, end.Action))
	}
	waitChangeset(t, csSub, changes, changesetReady)
	if len(changes.Files) != 1 {
		t.Fatalf("bash changes: %+v", changes.Files)
	}
	edit := changes.Files[0].Edit
	if edit.Before == nil || edit.After == nil || readSaved(t, c, edit.Before.Content.Uri) != "original\n" || readSaved(t, c, edit.After.Content.Uri) != "changed\n" {
		t.Fatalf("bash diff: %+v", edit)
	}
	assertConverged(t, c, chat, mirror)
	t.Logf("final answer: %q", answer.String())
}
