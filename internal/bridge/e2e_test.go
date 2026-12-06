package bridge_test

// End-to-end tests: the official AHP Go client talks to a real zot-ahp host
// over WebSocket, and the host drives fakezot, which speaks zot's RPC wire
// format. Client-side state is rebuilt with the official reducers and must
// converge with the host's snapshot.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/microsoft/agent-host-protocol/clients/go/ahpws"
)

var fakeZot string

func TestMain(m *testing.M) {
	if os.Getenv("ZOT_AHP_DEATH_HELPER") == "1" {
		fakeZot = os.Getenv("ZOT_AHP_HELPER_BIN")
		os.Exit(m.Run())
	}
	dir, err := os.MkdirTemp("", "fakezot")
	if err != nil {
		panic(err)
	}
	fakeZot = filepath.Join(dir, "zot")
	cmd := exec.Command("go", "build", "-o", fakeZot, "../testdata/fakezot")
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		panic(err)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

const token = "test-token"

type env struct {
	t       *testing.T
	url     string
	workdir string
	argsLog string
	bridge  *bridge.Bridge
}

// testLog logs through t until the test ends; later output (from goroutines
// winding down) goes nowhere instead of panicking the test binary.
func testLog(t *testing.T) func(string, ...any) {
	var done atomic.Bool
	t.Cleanup(func() { done.Store(true) })
	return func(format string, args ...any) {
		if !done.Load() {
			t.Logf(format, args...)
		}
	}
}

func startHost(t *testing.T) *env {
	t.Helper()
	return startHostWithLog(t, testLog(t))
}

func startHostWithLog(t *testing.T, logf func(string, ...any)) *env {
	t.Helper()
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("# hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	argsLog := filepath.Join(t.TempDir(), "args.log")
	zopts := zotrpc.Options{Binary: fakeZot, CWD: work, Args: []string{"--provider", "fakeprov"},
		Env: []string{"FAKEZOT_ARGS_LOG=" + argsLog}, Stderr: os.Stderr}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, models, err := bridge.Probe(ctx, zopts, "rpc-secret")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	h := ahphost.New(ahphost.Options{ServerName: "zot-ahp", ServerVersion: "test",
		DefaultDirectory: ahphost.PathToFileURI(work), Resources: &ahphost.LocalFiles{},
		Logf: logf}, []ahptypes.AgentInfo{bridge.AgentInfo(st, models)})
	b := bridge.New(h, bridge.Options{LegacyRPC: true, Zot: zopts, RPCToken: "rpc-secret", DefaultCWD: work,
		DefaultModel: st.Model, DefaultReasoning: "off", Logf: logf})
	srv := &ahphost.WebSocketServer{Host: h, Token: token}
	ln, err := srv.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Shutdown(); ln.Close() })
	return &env{t: t, url: "ws://" + ln.Addr().String() + "/ahp-bridge?tkn=" + token, workdir: work, argsLog: argsLog, bridge: b}
}

type client struct {
	*ahp.Client
	t    *testing.T
	root *ahp.Subscription
}

func (e *env) connect(clientID string, initialize bool) *client {
	e.t.Helper()
	ctx := context.Background()
	tr, err := ahpws.Connect(ctx, e.url)
	if err != nil {
		e.t.Fatalf("dial: %v", err)
	}
	cfg := ahp.DefaultConfig()
	cfg.SubscriptionBuffer = 100000
	c, err := ahp.Connect(ctx, tr, cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
	cl := &client{Client: c, t: e.t}
	if initialize {
		res, err := c.Initialize(ctx, clientID, ahptypes.SupportedProtocolVersions(), nil)
		if err != nil {
			e.t.Fatalf("initialize: %v", err)
		}
		if res.ProtocolVersion != "1.0.0" {
			e.t.Fatalf("negotiated %q", res.ProtocolVersion)
		}
		snap, sub, err := c.Subscribe(ctx, ahphost.RootURI)
		if err != nil {
			e.t.Fatalf("subscribe root: %v", err)
		}
		if snap.Snapshot.State.Root == nil || len(snap.Snapshot.State.Root.Agents) != 1 {
			e.t.Fatalf("root snapshot: %+v", snap.Snapshot.State)
		}
		cl.root = sub
	}
	return cl
}

// ctxT bounds a single request.
func ctxT() context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	time.AfterFunc(21*time.Second, cancel)
	return ctx
}

// newSession creates a session and waits until it is ready. It returns the
// chat subscription and the client-side mirror of the chat state.
func (c *client) newSession(id, cwd string) (sess, chat ahphost.URI, sub *ahp.Subscription, mirror *ahptypes.ChatState) {
	c.t.Helper()
	sess = ahphost.SessionURI(id)
	chat = ahphost.ChatURI(id)
	err := c.Request(ctxT(), "createSession", ahptypes.CreateSessionParams{Channel: sess,
		WorkingDirectories: []ahptypes.URI{ahphost.PathToFileURI(cwd)}}, nil)
	if err != nil {
		c.t.Fatalf("createSession: %v", err)
	}
	snap, ssub, err := c.Subscribe(ctxT(), sess)
	if err != nil {
		c.t.Fatalf("subscribe session: %v", err)
	}
	st := snap.Snapshot.State.Session
	if st == nil || len(st.Chats) != 1 || st.Chats[0].Resource != chat {
		c.t.Fatalf("session snapshot: %+v", snap.Snapshot.State)
	}
	if st.Lifecycle != ahptypes.SessionLifecycleReady {
		waitAction(c.t, ssub, func(e ahptypes.ActionEnvelope) bool {
			_, ok := e.Action.Value.(*ahptypes.SessionReadyAction)
			return ok
		}, nil)
	}
	csnap, csub, err := c.Subscribe(ctxT(), chat)
	if err != nil {
		c.t.Fatalf("subscribe chat: %v", err)
	}
	m := *csnap.Snapshot.State.Chat
	return sess, chat, csub, &m
}

// waitAction consumes envelopes until match returns true, applying each to
// mirror (when non-nil) with the official reducer.
func waitAction(t *testing.T, sub *ahp.Subscription, match func(ahptypes.ActionEnvelope) bool, mirror *ahptypes.ChatState) ahptypes.ActionEnvelope {
	t.Helper()
	timeout := time.After(15 * time.Second)
	for {
		select {
		case ev, ok := <-sub.Events():
			if !ok {
				t.Fatal("subscription closed")
			}
			a, ok := ev.(ahp.SubscriptionEventAction)
			if !ok {
				continue
			}
			if mirror != nil && a.Envelope.RejectionReason == nil {
				ahp.ApplyActionToChat(mirror, a.Envelope.Action)
			}
			if match(a.Envelope) {
				return a.Envelope
			}
		case <-timeout:
			t.Fatal("timed out waiting for action")
		}
	}
}

func isType[T any](e ahptypes.ActionEnvelope) bool {
	_, ok := e.Action.Value.(T)
	return ok
}

func turnEnded(e ahptypes.ActionEnvelope) bool {
	return isType[*ahptypes.ChatTurnCompleteAction](e) || isType[*ahptypes.ChatTurnCancelledAction](e) || isType[*ahptypes.ChatErrorAction](e)
}

func endedTurnID(e ahptypes.ActionEnvelope) string {
	switch a := e.Action.Value.(type) {
	case *ahptypes.ChatTurnCompleteAction:
		return a.TurnId
	case *ahptypes.ChatTurnCancelledAction:
		return a.TurnId
	case *ahptypes.ChatErrorAction:
		return a.TurnId
	}
	return ""
}

func startTurn(t *testing.T, c *client, chat ahphost.URI, turnID, text string, model *ahptypes.ModelSelection) {
	t.Helper()
	a := &ahptypes.ChatTurnStartedAction{Type: ahptypes.ActionTypeChatTurnStarted, TurnId: turnID,
		StartedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Message:   ahptypes.Message{Text: text, Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}, Model: model}}
	if _, err := c.Dispatch(ctxT(), chat, ahptypes.StateAction{Value: a}); err != nil {
		t.Fatal(err)
	}
}

func canonical(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var x any
	_ = json.Unmarshal(b, &x)
	b, _ = json.MarshalIndent(x, "", " ")
	return string(b)
}

func assertConverged(t *testing.T, c *client, chat ahphost.URI, mirror *ahptypes.ChatState) {
	t.Helper()
	// A second subscribe returns a fresh host snapshot of the same channel.
	snap, _, err := c.Subscribe(ctxT(), chat)
	if err != nil {
		t.Fatal(err)
	}
	host, mine := canonical(t, snap.Snapshot.State.Chat), canonical(t, mirror)
	if host != mine {
		t.Fatalf("client mirror diverged from host state\nhost:\n%s\nmirror:\n%s", host, mine)
	}
}

func TestTurnRoundTrip(t *testing.T) {
	e := startHost(t)
	c := e.connect("client-a", true)
	_, chat, sub, mirror := c.newSession("s1", e.workdir)

	if mirror.Draft == nil || mirror.Draft.Model == nil || mirror.Draft.Model.Id != "fake-large" {
		t.Fatalf("draft should seed the default model: %+v", mirror.Draft)
	}

	startTurn(t, c, chat, "t1", "hi there", &ahptypes.ModelSelection{Id: "fake-small"})
	end := waitAction(t, sub, turnEnded, mirror)
	if !isType[*ahptypes.ChatTurnCompleteAction](end) {
		t.Fatalf("turn ended with %s", ahphost.ActionType(end.Action))
	}

	if len(mirror.Turns) != 1 {
		t.Fatalf("turns: %d", len(mirror.Turns))
	}
	turn := mirror.Turns[0]
	if turn.State != ahptypes.TurnStateComplete {
		t.Fatalf("turn state %v", turn.State)
	}
	var kinds []string
	var text []string
	for _, p := range turn.ResponseParts {
		switch v := p.Value.(type) {
		case *ahptypes.MarkdownResponsePart:
			kinds = append(kinds, "markdown")
			text = append(text, v.Content)
		case *ahptypes.ReasoningResponsePart:
			kinds = append(kinds, "reasoning")
		case *ahptypes.ToolCallResponsePart:
			kinds = append(kinds, "tool")
			done, ok := v.ToolCall.Value.(*ahptypes.ToolCallCompletedState)
			if !ok {
				t.Fatalf("tool call not completed: %T", v.ToolCall.Value)
			}
			if !done.Success || done.ToolName != "bash" {
				t.Fatalf("tool call: %+v", done)
			}
		}
	}
	if got := strings.Join(kinds, ","); got != "reasoning,markdown,tool,markdown" {
		t.Fatalf("parts: %s", got)
	}
	if text[0] != "Hello, I'll check the repo." || text[1] != "Done: there is a README." {
		t.Fatalf("text: %q", text)
	}
	if turn.Usage == nil || turn.Usage.InputTokens == nil || *turn.Usage.InputTokens != 150 {
		t.Fatalf("usage: %+v", turn.Usage)
	}
	var totals []struct {
		Input  int64 `json:"inputTokens"`
		Output int64 `json:"outputTokens"`
	}
	if err := json.Unmarshal(turn.Usage.Meta["turnTokenTotals"], &totals); err != nil || len(totals) != 1 || totals[0].Input != 255 || totals[0].Output != 30 {
		t.Fatalf("whole-turn usage: %s (%v)", turn.Usage.Meta["turnTokenTotals"], err)
	}
	assertConverged(t, c, chat, mirror)

	// The model selection reached zot, and zot ran in the session's directory.
	logged, _ := os.ReadFile(e.argsLog)
	if !strings.Contains(string(logged), "--cwd "+e.workdir) || !strings.Contains(string(logged), "--provider fakeprov") {
		t.Fatalf("zot args: %s", logged)
	}

	var list ahptypes.ListSessionsResult
	if err := c.Request(ctxT(), "listSessions", map[string]any{"channel": ahphost.RootURI}, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].Title != "hi there" || list.Items[0].Provider != "zot" {
		t.Fatalf("listSessions: %+v", list.Items)
	}
	// The session's chat catalogue keeps the session title after later syncs.
	ssnap, _, err := c.Subscribe(ctxT(), ahphost.SessionURI("s1"))
	if err != nil {
		t.Fatal(err)
	}
	if got := ssnap.Snapshot.State.Session.Chats[0].Title; got != "hi there" {
		t.Fatalf("chat catalogue title reverted to %q", got)
	}
	if cs := list.Items[0].Chats; len(cs) != 1 || cs[0].Title != "hi there" || cs[0].Status == nil {
		t.Fatalf("summary chats: %+v", cs)
	}
}

func TestModelChangeLogged(t *testing.T) {
	logs := make(chan string, 10)
	logf := testLog(t)
	e := startHostWithLog(t, func(format string, args ...any) {
		logf(format, args...)
		line := fmt.Sprintf(format, args...)
		if strings.Contains(line, "model changed:") || strings.Contains(line, "model selected:") {
			logs <- line
		}
	})
	c := e.connect("client-model", true)
	_, chat, sub, mirror := c.newSession("model-log", e.workdir)
	for _, text := range []string{"what", "what "} {
		draft := &ahptypes.ChatDraftChangedAction{Type: ahptypes.ActionTypeChatDraftChanged,
			Draft: &ahptypes.Message{Text: text, Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser},
				Model: &ahptypes.ModelSelection{Id: "fake-small"}}}
		if _, err := c.Dispatch(ctxT(), chat, ahptypes.StateAction{Value: draft}); err != nil {
			t.Fatal(err)
		}
		waitAction(t, sub, isType[*ahptypes.ChatDraftChangedAction], mirror)
	}
	// A request barrier ensures the post-dispatch logging has finished.
	if err := c.Request(ctxT(), "ping", nil, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case line := <-logs:
		if line != "session ahp-session:/model-log: model selected: fake-large -> fake-small (draft; not yet applied)" {
			t.Fatalf("unexpected selection log: %s", line)
		}
	default:
		t.Fatal("draft model selection was not logged")
	}
	select {
	case line := <-logs:
		t.Fatalf("typing should not log another selection or apply a model: %s", line)
	default:
	}
	startTurn(t, c, chat, "t1", "hi", &ahptypes.ModelSelection{Id: "fake-small"})
	waitAction(t, sub, turnEnded, mirror)
	select {
	case line := <-logs:
		if line != "session ahp-session:/model-log: model changed: fake-large -> fake-small" {
			t.Fatalf("unexpected model log: %s", line)
		}
	default:
		t.Fatal("model change was not logged")
	}

	// Selecting the already active model should not produce another trace.
	startTurn(t, c, chat, "t2", "hi again", &ahptypes.ModelSelection{Id: "fake-small"})
	waitAction(t, sub, turnEnded, mirror)
	select {
	case line := <-logs:
		t.Fatalf("unchanged model logged: %s", line)
	default:
	}
}

func TestCancelThenContinue(t *testing.T) {
	e := startHost(t)
	c := e.connect("client-a", true)
	_, chat, sub, mirror := c.newSession("s2", e.workdir)

	startTurn(t, c, chat, "t1", "be slow", nil)
	waitAction(t, sub, isType[*ahptypes.ChatDeltaAction], mirror)
	cancel := &ahptypes.ChatTurnCancelledAction{Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: "t1"}
	if _, err := c.Dispatch(ctxT(), chat, ahptypes.StateAction{Value: cancel}); err != nil {
		t.Fatal(err)
	}
	end := waitAction(t, sub, turnEnded, mirror)
	if !isType[*ahptypes.ChatTurnCancelledAction](end) || end.Origin == nil {
		t.Fatalf("expected the client's cancellation echoed, got %s", ahphost.ActionType(end.Action))
	}
	// Send again straight away, while zot may still be unwinding.
	startTurn(t, c, chat, "t2", "hi again", nil)
	end = waitAction(t, sub, func(e ahptypes.ActionEnvelope) bool {
		return turnEnded(e) && endedTurnID(e) == "t2"
	}, mirror)
	if !isType[*ahptypes.ChatTurnCompleteAction](end) {
		t.Fatalf("second turn ended with %s", ahphost.ActionType(end.Action))
	}
	if len(mirror.Turns) != 2 {
		t.Fatalf("turns: %d", len(mirror.Turns))
	}
	second := mirror.Turns[1]
	for _, p := range second.ResponseParts {
		if m, ok := p.Value.(*ahptypes.MarkdownResponsePart); ok && strings.Contains(m.Content, "tick") {
			t.Fatalf("cancelled turn leaked into the next: %q", m.Content)
		}
	}
	assertConverged(t, c, chat, mirror)
}

func TestQueuedMessageRunsAfterTurn(t *testing.T) {
	e := startHost(t)
	c := e.connect("client-a", true)
	_, chat, sub, mirror := c.newSession("s3", e.workdir)

	startTurn(t, c, chat, "t1", "slow please", nil)
	waitAction(t, sub, isType[*ahptypes.ChatDeltaAction], mirror)
	set := &ahptypes.ChatPendingMessageSetAction{Type: ahptypes.ActionTypeChatPendingMessageSet, Kind: ahptypes.PendingMessageKindQueued,
		Id: "q1", Message: ahptypes.Message{Text: "and then this", Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}}}
	if _, err := c.Dispatch(ctxT(), chat, ahptypes.StateAction{Value: set}); err != nil {
		t.Fatal(err)
	}
	waitAction(t, sub, isType[*ahptypes.ChatTurnCompleteAction], mirror)
	started := waitAction(t, sub, isType[*ahptypes.ChatTurnStartedAction], mirror)
	ts := started.Action.Value.(*ahptypes.ChatTurnStartedAction)
	if ts.QueuedMessageId == nil || *ts.QueuedMessageId != "q1" || ts.Message.Text != "and then this" {
		t.Fatalf("queued turn: %+v", ts)
	}
	waitAction(t, sub, isType[*ahptypes.ChatTurnCompleteAction], mirror)
	if len(mirror.QueuedMessages) != 0 || len(mirror.Turns) != 2 {
		t.Fatalf("queue %d turns %d", len(mirror.QueuedMessages), len(mirror.Turns))
	}
	assertConverged(t, c, chat, mirror)
}

func TestErrorsAndCrashRecovery(t *testing.T) {
	e := startHost(t)
	c := e.connect("client-a", true)
	_, chat, sub, mirror := c.newSession("s4", e.workdir)

	startTurn(t, c, chat, "t1", "please fail", nil)
	end := waitAction(t, sub, turnEnded, mirror)
	ce, ok := end.Action.Value.(*ahptypes.ChatErrorAction)
	if !ok || ce.Part.Error.Message != "provider exploded" {
		t.Fatalf("expected chat/error, got %s", canonical(t, end.Action))
	}

	startTurn(t, c, chat, "t2", "now crash", nil)
	end = waitAction(t, sub, turnEnded, mirror)
	ce, ok = end.Action.Value.(*ahptypes.ChatErrorAction)
	if !ok || !strings.Contains(ce.Part.Error.Message, "zot exited") {
		t.Fatalf("expected crash error, got %s", canonical(t, end.Action))
	}

	// The next turn starts a fresh zot.
	startTurn(t, c, chat, "t3", "hello", nil)
	end = waitAction(t, sub, turnEnded, mirror)
	if !isType[*ahptypes.ChatTurnCompleteAction](end) {
		t.Fatalf("recovery turn ended with %s", ahphost.ActionType(end.Action))
	}
	assertConverged(t, c, chat, mirror)
}

func TestRejectsInvalidActions(t *testing.T) {
	e := startHost(t)
	c := e.connect("client-a", true)
	_, chat, sub, mirror := c.newSession("s5", e.workdir)

	// No active turn to cancel.
	cancel := &ahptypes.ChatTurnCancelledAction{Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: "nope"}
	if _, err := c.Dispatch(ctxT(), chat, ahptypes.StateAction{Value: cancel}); err != nil {
		t.Fatal(err)
	}
	env := waitAction(t, sub, isType[*ahptypes.ChatTurnCancelledAction], mirror)
	if env.RejectionReason == nil {
		t.Fatal("cancel without a turn should be rejected")
	}
	// Server-only action.
	delta := &ahptypes.ChatDeltaAction{Type: ahptypes.ActionTypeChatDelta, TurnId: "x", PartId: "y", Content: "z"}
	if _, err := c.Dispatch(ctxT(), chat, ahptypes.StateAction{Value: delta}); err != nil {
		t.Fatal(err)
	}
	env = waitAction(t, sub, isType[*ahptypes.ChatDeltaAction], mirror)
	if env.RejectionReason == nil {
		t.Fatal("chat/delta from a client should be rejected")
	}
}

func TestRootConfigAndNetworkDiagnostics(t *testing.T) {
	e := startHost(t)
	c := e.connect("client-config", true)

	// VS Code sends multiple settings updates on connection. No root
	// configuration is advertised, so these are acknowledged no-ops.
	for i := 0; i < 4; i++ {
		replace := i == 3
		a := &ahptypes.RootConfigChangedAction{Type: ahptypes.ActionTypeRootConfigChanged,
			Config:  map[string]json.RawMessage{"http.proxy": json.RawMessage(`"http://example.invalid"`)},
			Replace: &replace}
		seq, err := c.Dispatch(ctxT(), ahphost.RootURI, ahptypes.StateAction{Value: a})
		if err != nil {
			t.Fatal(err)
		}
		env := waitAction(t, c.root, isType[*ahptypes.RootConfigChangedAction], nil)
		if env.RejectionReason != nil || env.Origin == nil || env.Origin.ClientId != "client-config" || env.Origin.ClientSeq != seq.ClientSeq {
			t.Fatalf("config update not acknowledged: %+v", env)
		}
	}
	snap, _, err := c.Subscribe(ctxT(), ahphost.RootURI)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Snapshot.State.Root.Config != nil || len(snap.Snapshot.State.Root.Agents) != 1 {
		t.Fatalf("config update changed root state: %+v", snap.Snapshot.State.Root)
	}

	// Other root actions remain server-only.
	a := &ahptypes.RootAgentsChangedAction{Type: ahptypes.ActionTypeRootAgentsChanged, Agents: []ahptypes.AgentInfo{}}
	if _, err := c.Dispatch(ctxT(), ahphost.RootURI, ahptypes.StateAction{Value: a}); err != nil {
		t.Fatal(err)
	}
	if env := waitAction(t, c.root, isType[*ahptypes.RootAgentsChangedAction], nil); env.RejectionReason == nil {
		t.Fatal("client root/agentsChanged should be rejected")
	}

	// The VS Code diagnostics extension expects non-null maps and an array,
	// not an empty result or a method-not-found response.
	t.Setenv("HTTPS_PROXY", "http://user:secret@example.invalid")
	var info struct {
		Version       string            `json:"version"`
		OS            string            `json:"os"`
		Arch          string            `json:"arch"`
		ProxySettings map[string]string `json:"proxySettings"`
		ProxyEnv      map[string]string `json:"proxyEnv"`
		Endpoints     []json.RawMessage `json:"endpoints"`
	}
	if err := c.Request(ctxT(), "getNetworkDiagnosticsInfo", nil, &info); err != nil {
		t.Fatal(err)
	}
	if info.Version != "test" || info.OS == "" || info.Arch == "" || info.ProxySettings == nil || info.ProxyEnv == nil || info.Endpoints == nil {
		t.Fatalf("incomplete diagnostics: %+v", info)
	}
	if len(info.ProxySettings) != 0 || len(info.ProxyEnv) != 0 || len(info.Endpoints) != 0 {
		t.Fatalf("diagnostics should not expose zot networking configuration: %+v", info)
	}
}

func TestReconnectReplaysMissedActions(t *testing.T) {
	e := startHost(t)
	a := e.connect("client-a", true)
	_, chat, _, mirror := a.newSession("s6", e.workdir)
	snap, _, err := a.Subscribe(ctxT(), chat)
	if err != nil {
		t.Fatal(err)
	}
	lastSeen := snap.Snapshot.FromSeq
	*mirror = *snap.Snapshot.State.Chat
	_ = a.Shutdown(context.Background())

	// Another client drives the session while client-a is away.
	b := e.connect("client-b", true)
	_, bsub, err := b.Subscribe(ctxT(), chat)
	if err != nil {
		t.Fatal(err)
	}
	startTurn(t, b, chat, "t1", "hi", nil)
	waitAction(t, bsub, turnEnded, nil)

	a2 := e.connect("client-a", false)
	res, err := a2.Reconnect(ctxT(), "client-a", lastSeen, []string{ahphost.RootURI, chat, "ahp-session:/gone"})
	if err != nil {
		t.Fatal(err)
	}
	replay, ok := res.Value.(*ahptypes.ReconnectReplayResult)
	if !ok {
		t.Fatalf("expected replay, got %T", res.Value)
	}
	if len(replay.Missing) != 1 || replay.Missing[0] != "ahp-session:/gone" {
		t.Fatalf("missing: %v", replay.Missing)
	}
	last := lastSeen
	for _, env := range replay.Actions {
		if env.ServerSeq <= last {
			t.Fatalf("replay out of order: %d after %d", env.ServerSeq, last)
		}
		last = env.ServerSeq
		if env.Channel == chat && env.RejectionReason == nil {
			ahp.ApplyActionToChat(mirror, env.Action)
		}
	}
	if len(mirror.Turns) != 1 || mirror.ActiveTurn != nil {
		t.Fatalf("replayed mirror: turns=%d active=%v", len(mirror.Turns), mirror.ActiveTurn != nil)
	}
	assertConverged(t, a2, chat, mirror)

	// A client the host has never seen gets snapshots instead.
	c := e.connect("", false)
	res, err = c.Reconnect(ctxT(), "stranger", lastSeen, []string{chat})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := res.Value.(*ahptypes.ReconnectSnapshotResult); !ok {
		t.Fatalf("expected snapshot result, got %T", res.Value)
	}
}

func TestVSCodeWorkarounds(t *testing.T) {
	e := startHost(t)
	c := e.connect("", false)
	var init ahptypes.InitializeResult
	err := c.Request(ctxT(), "initialize", ahptypes.InitializeParams{Channel: ahphost.RootURI, ClientId: "vscode-1",
		ProtocolVersions: []string{"1.0.0", "0.9.0"}, ClientInfo: &ahptypes.Implementation{Name: "vscode-agents-window"},
		InitialSubscriptions: []string{ahphost.RootURI}}, &init)
	if err != nil {
		t.Fatal(err)
	}
	if len(init.Snapshots) != 1 || init.DefaultDirectory == nil {
		t.Fatalf("initialize: %+v", init)
	}
	sess, chat, sub, mirror := c.newSession("s7", e.workdir)

	// VS Code renames the default chat with session/titleChanged on the chat.
	title := &ahptypes.SessionTitleChangedAction{Type: ahptypes.ActionTypeSessionTitleChanged, Title: "Renamed"}
	if _, err := c.Dispatch(ctxT(), chat, ahptypes.StateAction{Value: title}); err != nil {
		t.Fatal(err)
	}
	snap, _, err := c.Subscribe(ctxT(), sess)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for snap.Snapshot.State.Session.Title != "Renamed" && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		snap, _, _ = c.Subscribe(ctxT(), sess)
	}
	if snap.Snapshot.State.Session.Title != "Renamed" {
		t.Fatalf("title: %q", snap.Snapshot.State.Session.Title)
	}

	// VS Code asks for completions on the session channel.
	var comp ahptypes.CompletionsResult
	if err := c.Request(ctxT(), "completions", map[string]any{"channel": sess, "kind": "userMessage", "text": "@", "offset": 1}, &comp); err != nil {
		t.Fatalf("completions: %v", err)
	}

	// A session with history is protected from VS Code's accidental disposal.
	startTurn(t, c, chat, "t1", "hi", nil)
	waitAction(t, sub, turnEnded, mirror)
	err = c.Request(ctxT(), "disposeSession", map[string]any{"channel": sess}, nil)
	var rpcErr *ahp.RPCError
	if !errors.As(err, &rpcErr) {
		t.Fatalf("dispose with history should fail, got %v", err)
	}
	// An unused draft session may be disposed.
	empty, _, _, _ := c.newSession("s8", e.workdir)
	if err := c.Request(ctxT(), "disposeSession", map[string]any{"channel": empty}, nil); err != nil {
		t.Fatalf("dispose empty: %v", err)
	}
}

func TestBrowseAndSelectWorkingDirectory(t *testing.T) {
	e := startHost(t)
	project := filepath.Join(e.workdir, "project #1 % café")
	if err := os.MkdirAll(filepath.Join(project, "src", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := e.connect("client-browser", true)
	list, err := c.ResourceList(ctxT(), ahptypes.ResourceListParams{Uri: ahphost.PathToFileURI(e.workdir)})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range list.Entries {
		if entry.Name == filepath.Base(project) && entry.Type == "directory" {
			found = true
		}
	}
	if !found {
		t.Fatalf("project missing from browser: %+v", list.Entries)
	}
	resolved, err := c.ResourceResolve(ctxT(), ahptypes.ResourceResolveParams{Uri: ahphost.PathToFileURI(project)})
	if err != nil || resolved.Type != ahptypes.ResourceTypeDirectory {
		t.Fatalf("selected folder: %+v, %v", resolved, err)
	}
	list, err = c.ResourceList(ctxT(), ahptypes.ResourceListParams{Uri: resolved.Uri})
	if err != nil || len(list.Entries) != 1 || list.Entries[0].Name != "src" || list.Entries[0].Type != "directory" {
		t.Fatalf("project contents: %+v, %v", list, err)
	}
	selectedPath, err := ahphost.FileURIToPath(resolved.Uri)
	if err != nil {
		t.Fatal(err)
	}
	sess, _, _, _ := c.newSession("selected-folder", selectedPath)
	snap, _, err := c.Subscribe(ctxT(), sess)
	if err != nil {
		t.Fatal(err)
	}
	dirs := snap.Snapshot.State.Session.WorkingDirectories
	if len(dirs) != 1 || dirs[0] != resolved.Uri {
		t.Fatalf("session has wrong directory: %v", dirs)
	}
	logged, err := os.ReadFile(e.argsLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logged), "--cwd "+selectedPath) || !strings.Contains(string(logged), "cwd: "+selectedPath+"\n") {
		t.Fatalf("selected folder not applied to zot process: %s", logged)
	}

	for i, dirs := range [][]string{
		{ahphost.PathToFileURI(filepath.Join(project, "missing"))},
		{ahphost.PathToFileURI(filepath.Join(e.workdir, "README.md"))},
		{"https://example.com/project"},
		{resolved.Uri, ahphost.PathToFileURI(e.workdir)},
	} {
		err := c.Request(ctxT(), "createSession", ahptypes.CreateSessionParams{
			Channel: ahphost.SessionURI(fmt.Sprintf("invalid-folder-%d", i)), WorkingDirectories: dirs}, nil)
		var rpcErr *ahp.RPCError
		if !errors.As(err, &rpcErr) || rpcErr.Code != ahptypes.ErrorCodeInvalidParams {
			t.Fatalf("invalid folder selection %v: %v", dirs, err)
		}
	}
}

func TestResourcesAndHandshakeErrors(t *testing.T) {
	e := startHost(t)
	c := e.connect("client-a", true)
	dir := ahphost.PathToFileURI(e.workdir)
	list, err := c.ResourceList(ctxT(), ahptypes.ResourceListParams{Uri: dir})
	if err != nil || len(list.Entries) != 1 || list.Entries[0].Name != "README.md" {
		t.Fatalf("resourceList: %+v %v", list, err)
	}
	read, err := c.ResourceRead(ctxT(), ahptypes.ResourceReadParams{Uri: dir + "/README.md"})
	if err != nil || read.Data != "# hello\n" {
		t.Fatalf("resourceRead: %+v %v", read, err)
	}
	res, err := c.ResourceResolve(ctxT(), ahptypes.ResourceResolveParams{Uri: dir})
	if err != nil || res.Type != ahptypes.ResourceTypeDirectory {
		t.Fatalf("resourceResolve: %+v %v", res, err)
	}

	// Wrong token: the upgrade is refused.
	bad := strings.Replace(e.url, token, "wrong", 1)
	if _, err := ahpws.Connect(ctxT(), bad); err == nil {
		t.Fatal("connecting with a wrong token should fail")
	}

	// Unsupported protocol version.
	c2 := e.connect("", false)
	_, err = c2.Initialize(ctxT(), "client-z", []string{"9.0.0"}, nil)
	var rpcErr *ahp.RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != ahptypes.ErrorCodeUnsupportedProtocolVersion {
		t.Fatalf("expected UnsupportedProtocolVersion, got %v", err)
	}
}
