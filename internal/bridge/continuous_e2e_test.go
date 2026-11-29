package bridge_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func continuousEnv(t *testing.T, opts bridge.Options) (*env, <-chan string) {
	t.Helper()
	if opts.DefaultCWD == "" {
		opts.DefaultCWD = t.TempDir()
	}
	for name, text := range map[string]string{"README.md": "# hello\n", "deleted.txt": "gone\n"} {
		if err := os.WriteFile(filepath.Join(opts.DefaultCWD, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if opts.Zot.Binary == "" {
		opts.Zot.Binary = fakeZot
	}
	opts.DefaultModel = "fake-large"
	logf := testLog(t)
	commands := make(chan string, 16)
	opts.Logf = func(format string, args ...any) {
		logf(format, args...)
		if strings.Contains(format, "attach a TUI:") {
			commands <- fmt.Sprintf(format, args...)
		}
	}
	info := bridge.AgentInfo(zotrpc.State{Provider: "fakeprov", Model: opts.DefaultModel}, []zotrpc.Model{{ID: opts.DefaultModel, Provider: "fakeprov"}})
	h := ahphost.New(ahphost.Options{ServerName: "zot-ahp", Resources: &ahphost.LocalFiles{}, Logf: logf}, []ahptypes.AgentInfo{info})
	b := bridge.New(h, opts)
	srv := &ahphost.WebSocketServer{Host: h, Token: token}
	ln, err := srv.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Shutdown(); ln.Close() })
	return &env{t: t, url: "ws://" + ln.Addr().String() + "/ahp-bridge?tkn=" + token, workdir: opts.DefaultCWD, bridge: b}, commands
}
func attachment(t *testing.T, commands <-chan string) (string, string) {
	t.Helper()
	select {
	case line := <-commands:
		match := regexp.MustCompile(`--continuous '([^']+)' --continuous-conversation '([^']+)'`).FindStringSubmatch(line)
		if len(match) != 3 {
			t.Fatalf("missing copyable TUI command: %s", line)
		}
		return match[1], match[2]
	case <-time.After(10 * time.Second):
		t.Fatal("TUI attachment command not printed")
		return "", ""
	}
}
func waitContinuousDone(t *testing.T, c *zotcontinuous.Client) {
	t.Helper()
	timeout := time.After(15 * time.Second)
	for {
		select {
		case ev, ok := <-c.Events():
			if !ok {
				t.Fatalf("continuous disconnected: %v", c.Err())
			}
			if ev.Type == "done" {
				return
			}
		case <-timeout:
			t.Fatal("continuous turn did not finish")
		}
	}
}

func TestManagedContinuousAndTUI(t *testing.T) {
	e, commands := continuousEnv(t, bridge.Options{})
	c := e.connect("managed", true)
	_, chat, sub, mirror := c.newSession("managed", e.workdir)
	csSub, state := subscribeChangeset(t, c, "managed")
	endpoint, conversation := attachment(t, commands)
	tui, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Endpoint: endpoint, Conversation: conversation})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tui.Close)
	// A second client submits while AHP is idle; its prompt and output must
	// arrive in AHP without an AHP client sending a turnStarted action.
	if err := tui.Prompt(ctxT(), "change-files", nil); err != nil {
		t.Fatal(err)
	}
	waitAction(t, sub, turnEnded, mirror)
	waitChangeset(t, csSub, state, changesetReady)
	if len(mirror.Turns) != 1 || len(state.Files) != 3 {
		t.Fatalf("remote turn/files: turns=%d files=%d", len(mirror.Turns), len(state.Files))
	}
	if err := c.Request(ctxT(), "invokeChangesetOperation", ahptypes.InvokeChangesetOperationParams{Channel: ahphost.ChangesetURI("managed"), OperationId: "reject"}, nil); err != nil {
		t.Fatal(err)
	}
	waitChangeset(t, csSub, state, changesetReady)
	if len(state.Files) != 0 {
		t.Fatal("managed reject failed")
	}
	// An AHP-originated prompt must not be duplicated by its watched user entry.
	startTurn(t, c, chat, "ahp-1", "hello", nil)
	waitAction(t, sub, turnEnded, mirror)
	waitChangeset(t, csSub, state, changesetReady)
	if len(mirror.Turns) != 2 {
		t.Fatalf("own admission duplicated: %d turns", len(mirror.Turns))
	}
	e.bridge.Shutdown()
	select {
	case <-tui.Done():
	case <-time.After(6 * time.Second):
		t.Fatal("managed agent outlived bridge shutdown")
	}
	if _, err := os.Stat(filepath.Dir(endpoint)); !os.IsNotExist(err) {
		t.Fatalf("managed store not cleaned up: %v", err)
	}
}

func TestExternalContinuousSurvivesBridge(t *testing.T) {
	work := t.TempDir()
	owner, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Zot: zotrpc.Options{Binary: fakeZot, CWD: work}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { owner.Close(); <-owner.Done() })
	if err := owner.Prompt(ctxT(), "seed history", nil); err != nil {
		t.Fatal(err)
	}
	waitContinuousDone(t, owner)
	e, commands := continuousEnv(t, bridge.Options{DefaultCWD: work, Endpoint: owner.Endpoint(), Conversation: owner.ConversationID(), Zot: zotrpc.Options{Binary: "must-not-launch"}})
	c := e.connect("external", true)
	_, chat, sub, mirror := c.newSession("external", work)
	endpoint, conversation := attachment(t, commands)
	if endpoint != owner.Endpoint() || conversation != owner.ConversationID() {
		t.Fatal("attached to wrong host/conversation")
	}
	if len(mirror.Turns) != 1 {
		t.Fatalf("external history not loaded: %d turns", len(mirror.Turns))
	}
	startTurn(t, c, chat, "external-turn", "hello", nil)
	waitAction(t, sub, turnEnded, mirror)
	waitContinuousDone(t, owner)
	// Submit through the other view and detach AHP while that run is active.
	if err := owner.Prompt(ctxT(), "slow external", nil); err != nil {
		t.Fatal(err)
	}
	waitAction(t, sub, func(e ahptypes.ActionEnvelope) bool { return isType[*ahptypes.ChatTurnStartedAction](e) }, mirror)
	e.bridge.Shutdown()
	st, err := owner.GetState(ctxT())
	if err != nil || !st.Busy {
		t.Fatalf("bridge shutdown stopped or aborted external run: %+v %v", st, err)
	}
	if err := owner.Abort(ctxT()); err != nil {
		t.Fatal(err)
	}
	waitContinuousDone(t, owner)
	// The server remains usable after the bridge is gone.
	if err := owner.Prompt(ctxT(), "after detach", nil); err != nil {
		t.Fatal(err)
	}
	waitContinuousDone(t, owner)
}

func TestExternalProbeDoesNotCreateOrStopConversation(t *testing.T) {
	owner, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Zot: zotrpc.Options{Binary: fakeZot, CWD: t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { owner.Close(); <-owner.Done() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, models, err := zotcontinuous.Probe(ctx, zotcontinuous.Options{Endpoint: owner.Endpoint()})
	if err != nil || len(models) != 2 {
		t.Fatalf("external probe: %+v %v", models, err)
	}
	if _, err := owner.GetState(ctx); err != nil {
		t.Fatal("probe stopped external host")
	}
}
