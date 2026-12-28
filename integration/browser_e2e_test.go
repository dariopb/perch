package integration

// Opt-in headless browser validation:
// AHP_CLIENT_BROWSER_E2E=1 go test ./integration -run TestBrowser -count=1 -v -timeout 4m
// Requires Firefox and geckodriver on PATH; no Selenium/Playwright or live AHP
// host. Ordinary tests skip. Uses a fresh headless WebDriver-owned profile and
// deletes only its own session/process. LAN HTTP deliberately exercises the
// getRandomValues UUID fallback; localhost fallback is explicitly logged.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/httpserver"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/service"
	"github.com/labstack/echo/v4"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// The complete WebDriver client uses only standard HTTP/JSON REST commands.
type browserDriver struct {
	base, session string
	client        *http.Client
	ctx           context.Context
	t             *testing.T
}

func (d *browserDriver) request(ctx context.Context, method, path string, body any, out any) error {
	var data []byte
	var err error
	if body != nil {
		data, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, d.base+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var envelope struct {
		Value json.RawMessage `json:"value"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&envelope); err != nil {
		return err
	}
	var problem struct{ Error, Message string }
	_ = json.Unmarshal(envelope.Value, &problem)
	if res.StatusCode >= 400 || problem.Error != "" {
		return fmt.Errorf("WebDriver %s %s: HTTP %d %s: %s", method, path, res.StatusCode, problem.Error, problem.Message)
	}
	if out != nil {
		return json.Unmarshal(envelope.Value, out)
	}
	return nil
}
func (d *browserDriver) command(method, path string, body, out any) {
	d.t.Helper()
	if err := d.request(d.ctx, method, "/session/"+d.session+path, body, out); err != nil {
		d.t.Fatal(err)
	}
}
func (d *browserDriver) script(script string, args ...any) any {
	d.t.Helper()
	if args == nil {
		args = []any{}
	}
	var result any
	d.command("POST", "/execute/sync", map[string]any{"script": script, "args": args}, &result)
	return result
}
func (d *browserDriver) wait(label, predicate string, args ...any) {
	d.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if result := d.script("return !!("+predicate+");", args...); result == true {
			return
		}
		if time.Now().After(deadline) || d.ctx.Err() != nil {
			d.t.Fatalf("timed out waiting for %s; DOM: %v", label, d.script("return document.body.innerText;"))
		}
		time.Sleep(100 * time.Millisecond)
	}
}
func (d *browserDriver) click(selector string) {
	d.t.Helper()
	var element map[string]string
	d.command("POST", "/element", map[string]string{"using": "css selector", "value": selector}, &element)
	id := element["element-6066-11e4-a52e-4f735466cecf"]
	if id == "" {
		d.t.Fatalf("missing WebDriver element: %s", selector)
	}
	d.command("POST", "/element/"+id+"/click", map[string]any{}, nil)
}

// Screenshots are optional and fixture-only, never taken against a live host.
func (d *browserDriver) screenshot(name string) {
	d.t.Helper()
	dir := os.Getenv("AHP_CLIENT_BROWSER_ARTIFACTS")
	if dir == "" {
		return
	}
	var encoded string
	d.command("GET", "/screenshot", nil, &encoded)
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		d.t.Fatal("invalid WebDriver screenshot")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		d.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".png"), data, 0600); err != nil {
		d.t.Fatal(err)
	}
	d.t.Logf("fixture screenshot: %s", filepath.Join(dir, name+".png"))
}

func startBrowser(t *testing.T, ctx context.Context) *browserDriver {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	driverPath, err := exec.LookPath("geckodriver")
	if err != nil {
		t.Fatal("geckodriver is required for the opt-in browser test")
	}
	var logs safeBuffer
	cmd := exec.Command(driverPath, "--host", "127.0.0.1", "--port", fmt.Sprint(port), "--log", "error")
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	d := &browserDriver{base: fmt.Sprintf("http://127.0.0.1:%d", port), ctx: ctx, client: &http.Client{Timeout: 3 * time.Minute}, t: t}
	t.Cleanup(func() {
		if d.session != "" {
			cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			if err := d.request(cleanup, "DELETE", "/session/"+d.session, nil, nil); err != nil {
				t.Errorf("delete owned browser session: %v", err)
			}
			cancel()
		}
		// No pkill, shared profile, or user browser processes are touched.
		_ = cmd.Process.Kill()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("owned geckodriver did not exit")
		}
		if t.Failed() {
			t.Logf("geckodriver diagnostics: %s", logs.String())
		}
	})
	for {
		readyCtx, cancel := context.WithTimeout(ctx, time.Second)
		var status struct {
			Ready bool `json:"ready"`
		}
		err := d.request(readyCtx, "GET", "/status", nil, &status)
		cancel()
		if err == nil && status.Ready {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("geckodriver exited: %v; %s", err, logs.String())
		case <-ctx.Done():
			t.Fatalf("geckodriver startup: %v; %s", ctx.Err(), logs.String())
		case <-time.After(100 * time.Millisecond):
		}
	}
	var created struct {
		SessionID    string `json:"sessionId"`
		Capabilities struct {
			BrowserName, BrowserVersion string
			PlatformName                string
		} `json:"capabilities"`
	}
	if err := d.request(ctx, "POST", "/session", map[string]any{"capabilities": map[string]any{"alwaysMatch": map[string]any{
		"browserName": "firefox", "moz:firefoxOptions": map[string]any{
			"args": []string{"-headless"}, "prefs": map[string]any{
				"network.proxy.type": 0, "browser.shell.checkDefaultBrowser": false,
				"datareporting.healthreport.uploadEnabled": false, "datareporting.policy.dataSubmissionEnabled": false,
				"toolkit.telemetry.enabled": false, "toolkit.telemetry.unified": false,
				"app.update.auto": false, "browser.newtabpage.enabled": false,
				"network.captive-portal-service.enabled": false, "network.connectivity-service.enabled": false,
			},
		},
	}}}, &created); err != nil {
		t.Fatal(err)
	}
	d.session = created.SessionID
	if d.session == "" {
		t.Fatal("WebDriver did not return a session ID")
	}
	t.Logf("browser: %s %s (%s), headless, isolated WebDriver profile", created.Capabilities.BrowserName, created.Capabilities.BrowserVersion, created.Capabilities.PlatformName)
	d.command("POST", "/timeouts", map[string]int{"script": 30000, "pageLoad": 90000, "implicit": 0}, nil)
	return d
}

func browserLANAddress(t *testing.T) (string, bool) {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range interfaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			addresses, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, address := range addresses {
				ip, _, err := net.ParseCIDR(address.String())
				if err == nil && ip.To4() != nil && ip.IsGlobalUnicast() && !ip.IsLoopback() {
					t.Logf("LAN interface: %s", iface.Name)
					return ip.String(), true
				}
			}
		}
	}
	t.Log("LIMITATION: no non-loopback IPv4 interface; using localhost, insecure-context UUID fallback is not exercised")
	return "127.0.0.1", false
}

type browserHTTPObservation struct {
	method, path, origin, idempotency, csp    string
	csrf, cookie, authorization, privateDraft bool
	status                                    int
}
type browserHTTPTrace struct {
	mu       sync.Mutex
	requests []browserHTTPObservation
}

func (trace *browserHTTPTrace) middleware(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		r := c.Request()
		observation := browserHTTPObservation{method: r.Method, path: r.URL.Path, origin: r.Header.Get("Origin"), idempotency: r.Header.Get("Idempotency-Key"), csrf: r.Header.Get("X-CSRF-Token") != "", cookie: r.Header.Get("Cookie") != "", authorization: r.Header.Get("Authorization") != ""}
		if r.Body != nil && r.Method != "GET" {
			body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			if err != nil {
				return err
			}
			_ = r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(body))
			observation.privateDraft = bytes.Contains(body, []byte(browserDraft))
		}
		err := next(c)
		observation.status = c.Response().Status
		observation.csp = c.Response().Header().Get("Content-Security-Policy")
		trace.mu.Lock()
		trace.requests = append(trace.requests, observation)
		trace.mu.Unlock()
		return err
	}
}

func TestBrowserActivityTree(t *testing.T) {
	if os.Getenv("AHP_CLIENT_BROWSER_E2E") != "1" {
		t.Skip("requires AHP_CLIENT_BROWSER_E2E=1, Firefox and /snap/bin/geckodriver; no live AHP host")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	started := time.Now().Add(-65 * time.Second).UTC().Format(time.RFC3339)
	chat := func(uri, child string) *ahptypes.ChatState {
		t.Helper()
		extra := ""
		if child != "" {
			extra = `,{"kind":"toolCall","toolCall":{"toolCallId":"spawn","toolName":"task","status":"running","content":[{"type":"subagent","resource":"` + child + `","title":"Reviewer"}]}}`
		}
		var out ahptypes.ChatState
		data := `{"resource":"` + uri + `","activeTurn":{"id":"active","startedAt":"` + started + `","message":{"text":"Tree fixture"},"responseParts":[{"kind":"markdown","id":"answer","content":"Agent reply"},{"kind":"toolCall","toolCall":{"toolCallId":"bash","toolName":"bash","displayName":"Bash","status":"running","toolInput":"{\"command\":\"go test ./...\"}"}}` + extra + `]}}`
		if err := json.Unmarshal([]byte(data), &out); err != nil {
			t.Fatal(err)
		}
		return &out
	}
	backend := &browserBackend{state: browserModelState(), workers: map[string]*ahptypes.ChatState{
		"ahp-chat:/worker": chat("ahp-chat:/worker", "ahp-chat:/nested"),
		"ahp-chat:/nested": chat("ahp-chat:/nested", ""),
	}}
	backend.state.Chat = chat(browserChatURI, "ahp-chat:/worker")
	svc, err := service.New(service.Options{Backend: backend, AllowInsecureUpstream: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := svc.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	if _, err := svc.Register(ctx, model.HostInput{ID: "webtest", Endpoint: "ws://example.invalid/ahp"}); err != nil {
		t.Fatal(err)
	}
	e := echo.New()
	if err := httpserver.Register(e.Group(""), svc, httpserver.Options{AllowUnauthenticated: true}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(e)
	t.Cleanup(server.Close)
	d := startBrowser(t, ctx)
	d.command("POST", "/url", map[string]string{"url": server.URL + "/"}, nil)
	d.wait("fixture session", `document.querySelector('#sessions button')`)
	d.click("#sessions button")
	root := `document.querySelector('#turns > .turn-group')`
	d.wait("recursive subagent snapshots", `document.querySelectorAll('#turns .subagent-node').length === 2 && Array.from(document.querySelectorAll('#turns .subagent-node > p')).every(p => p.hidden)`)
	if d.script(`const select=document.getElementById('mode').getBoundingClientRect(),button=document.getElementById('send').getBoundingClientRect(),summary=document.querySelector('#turns > .turn-group > .agent-node > summary').getBoundingClientRect();return Math.abs(select.bottom-button.bottom)<1 && Math.abs(select.height-button.height)<1 && select.height===30 && summary.height<=27;`) != true {
		t.Fatal("desktop composer alignment or compact tree geometry regressed")
	}
	if d.script(`const root = `+root+`;
			const agent = root.querySelector(':scope > .agent-node');
			const subagent = root.querySelector(':scope > .subagent-list > .subagent-node');
			const action = agent.querySelector('.tool-call-card summary');
			return !agent.open && !subagent.open && !action.checkVisibility() &&
			  agent.querySelector('summary').textContent.includes('running') &&
			  subagent.querySelector('summary').textContent.includes('running') &&
			  root.innerText.includes('Agent reply');`) != true {
		t.Fatalf("activity tree default state: %v", d.script(`const root = `+root+`; return {html:root.outerHTML,text:root.innerText};`))
	}
	d.click("#turns > .turn-group > .agent-node > summary")
	d.click("#turns > .turn-group > .agent-node .tool-call-card summary")
	if d.script(`const action = document.querySelector('#turns > .turn-group > .agent-node .tool-call-card');
			return action.innerText.includes('Run: go test ./...') && action.querySelector('details').open && action.querySelector('pre').getClientRects().length > 0;`) != true {
		t.Fatal("command line did not expand its action details")
	}
	d.click("#turns > .turn-group > .subagent-list > .subagent-node > summary")
	if d.script(`const worker = document.querySelector('#turns > .turn-group > .subagent-list > .subagent-node');
			return worker.open && worker.querySelector('.tool-call-card summary').getClientRects().length > 0 &&
			  !worker.querySelector('.tool-call-card details').open && !worker.querySelector('.subagent-node').open;`) != true {
		t.Fatal("subagent did not expose its independently collapsed action tree")
	}
	d.script(`window.__initialClock = document.querySelector('#turns > .turn-group > .agent-node > summary').textContent;`)
	d.wait("elapsed clock without an upstream update", `document.querySelector('#turns > .turn-group > .agent-node > summary').textContent !== window.__initialClock`)
	d.screenshot("activity-tree")
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.unexpected) != 0 {
		t.Fatalf("unexpected backend mutations: %v", backend.unexpected)
	}
}

func TestBrowserFixtureReconnect(t *testing.T) {
	if os.Getenv("AHP_CLIENT_BROWSER_E2E") != "1" {
		t.Skip("requires AHP_CLIENT_BROWSER_E2E=1, Firefox and geckodriver; no live AHP host")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	backend := &browserBackend{state: browserModelState()}
	original := browserClone(backend.state)
	svc, err := service.New(service.Options{Backend: backend, AllowInsecureUpstream: true, RequestTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := svc.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	e := echo.New()
	trace := &browserHTTPTrace{}
	e.Use(trace.middleware)
	token := model.NewID() // runtime-random HTTP credential, never a checked-in token
	if err := httpserver.Register(e.Group("/client"), svc, httpserver.Options{Token: token, Heartbeat: time.Second}); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(e)
	_ = server.Listener.Close()
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	address, lan := browserLANAddress(t)
	origin := "http://" + net.JoinHostPort(address, fmt.Sprint(listener.Addr().(*net.TCPAddr).Port))
	t.Logf("tested application origin: %s/client/", origin)
	d := startBrowser(t, ctx)
	d.command("POST", "/url", map[string]string{"url": origin + "/client/"}, nil)
	// Install before any interaction; also retain transient notices and CSP
	// violations. WebDriver cannot portably preload a script before module load.
	d.script(`window.__browserE2E = {errors:[], notices:[], csp:[]};
	window.addEventListener('error', e => window.__browserE2E.errors.push(String(e.message || e.type)));
	window.addEventListener('unhandledrejection', e => window.__browserE2E.errors.push(String(e.reason)));
	document.addEventListener('securitypolicyviolation', e => window.__browserE2E.csp.push(e.violatedDirective));
	const notice = document.getElementById('notice');
	window.__browserE2E.notices.push(notice.textContent);
	new MutationObserver(() => window.__browserE2E.notices.push(notice.textContent)).observe(notice, {subtree:true, childList:true, characterData:true});`)
	environment := d.script(`return {origin:location.origin, secure:window.isSecureContext, randomUUID:typeof crypto.randomUUID, getRandomValues:typeof crypto.getRandomValues, modules:Array.from(document.scripts).filter(s => s.type === 'module').map(s => s.src)};`)
	t.Logf("browser environment: %v", environment)
	if lan && d.script(`return !isSecureContext && typeof crypto.randomUUID === 'undefined' && typeof crypto.getRandomValues === 'function';`) != true {
		t.Fatal("LAN HTTP did not exercise the actual insecure-context crypto fallback")
	}
	d.wait("real sign-in form", `!document.getElementById('login').hidden`)
	d.script(`const input = document.getElementById('login-token'); input.value = arguments[0]; input.dispatchEvent(new Event('input', {bubbles:true}));`, token)
	d.click("#login-form button")
	d.wait("authenticated workspace", `!document.getElementById('workspace').hidden && document.getElementById('login').hidden`)
	d.click("#add-host")
	d.wait("native host dialog", `document.getElementById('dialog').open && document.getElementById('dialog-title').textContent === 'Register host'`)
	d.script(`const inputs = document.querySelectorAll('#dialog-fields input');
	[arguments[0], 'Browser fixture host', 'ws://example.invalid/ahp'].forEach((value,i) => { inputs[i].value = value; inputs[i].dispatchEvent(new Event('input', {bubbles:true})); });`, "webtest")
	d.click("#dialog-submit") // native button submission, not requestSubmit or API bypass
	d.wait("registration connected with authoritative catalog", `!document.getElementById('dialog').open && document.getElementById('hosts').value === 'webtest' && document.getElementById('host-status').textContent === 'connected — session_count: 1 — catalog fresh' && document.getElementById('notice').textContent === document.getElementById('host-status').textContent`)
	d.wait("fixture session in catalog", `document.querySelector('#sessions button')?.textContent === arguments[0]`, browserTitle)
	d.click("#sessions button")
	selectedReady := `document.getElementById('session-title').textContent === arguments[0] && document.getElementById('session-status').textContent.startsWith('ready — status ') && !document.getElementById('session-status').textContent.includes('stale') && document.querySelector('#sessions button[aria-pressed="true"]') && document.getElementById('chats').value && !document.getElementById('patch-session').disabled && !document.getElementById('completions').disabled && document.getElementById('timeline').innerText.includes(arguments[1]) && document.getElementById('timeline').innerText.includes(arguments[2])`
	d.wait("real session/chat snapshot and selected controls", selectedReady, browserTitle, browserQuestion, browserAnswer)
	selectedChat := d.script(`return document.getElementById('chats').value;`)
	d.script(`const input = document.getElementById('draft'); input.value = arguments[0]; input.dispatchEvent(new Event('input', {bubbles:true}));`, browserDraft)
	d.wait("private draft actionable without submitting", `document.getElementById('draft').value === arguments[0] && !document.getElementById('send').disabled`, browserDraft)
	d.click("#host-advanced > summary")
	d.click("#disconnect")
	d.wait("actual disconnected status and disabled selected controls", `document.getElementById('host-status').textContent === 'disconnected — session_count: 1 — catalog stale' && document.getElementById('notice').textContent === document.getElementById('host-status').textContent && document.getElementById('send').disabled && document.getElementById('patch-session').disabled && document.getElementById('completions').disabled && document.getElementById('session-status').textContent.includes('stale')`)
	if d.script(`const panel=document.getElementById('status-panel'),root=document.documentElement,previous=root.dataset.theme; root.dataset.theme='dark';const dark=getComputedStyle(panel).backgroundColor;root.dataset.theme='light';const light=getComputedStyle(panel).backgroundColor;if(previous===undefined)delete root.dataset.theme;else root.dataset.theme=previous;return panel.dataset.disconnected==='true' && dark==='rgb(58, 23, 35)' && light==='rgb(255, 240, 242)';`) != true {
		t.Fatal("disconnected status needs burgundy/dark and pale-red/light backgrounds")
	}
	if d.script(`return document.getElementById('draft').value === arguments[0] && document.getElementById('chats').value === arguments[1] && document.querySelector('#sessions button[aria-pressed="true"]') !== null;`, browserDraft, selectedChat) != true {
		t.Fatal("disconnect lost private draft or selection")
	}
	d.click("#connect")
	d.wait("connect 204 reconciled to fresh authoritative state", `document.getElementById('host-status').textContent === 'connected — session_count: 1 — catalog fresh' && document.getElementById('notice').textContent === document.getElementById('host-status').textContent && !document.getElementById('connect').disabled`)
	d.wait("selected session/chat controls recovered", selectedReady, browserTitle, browserQuestion, browserAnswer)
	d.wait("disconnected styling cleared", `document.getElementById('status-panel').dataset.disconnected==='false'`)
	d.wait("draft and chat scope survived reconnect", `document.getElementById('draft').value === arguments[0] && document.getElementById('chats').value === arguments[1] && !document.getElementById('send').disabled`, browserDraft, selectedChat)
	if d.script(`return window.__browserE2E.errors.length === 0 && window.__browserE2E.csp.length === 0 && !window.__browserE2E.notices.some(n => n.includes('Request accepted; awaiting authoritative state.'));`) != true {
		t.Fatalf("runtime/CSP/generic pending notice regression: %v", d.script(`return window.__browserE2E;`))
	}
	backend.mu.Lock()
	if backend.connects != 2 || backend.disconnects != 1 || backend.generation != 2 || backend.sessions < 2 || backend.chats < 2 || len(backend.unexpected) != 0 || !reflect.DeepEqual(original, backend.state) {
		t.Errorf("backend contract: connects=%d disconnects=%d generation=%d session reads=%d chat reads=%d unexpected=%v immutable=%v", backend.connects, backend.disconnects, backend.generation, backend.sessions, backend.chats, backend.unexpected, reflect.DeepEqual(original, backend.state))
	}
	backend.mu.Unlock()
	trace.mu.Lock()
	observations := append([]browserHTTPObservation(nil), trace.requests...)
	trace.mu.Unlock()
	seen := map[string]bool{}
	uuid := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	for _, request := range observations {
		if request.privateDraft {
			t.Error("private draft reached HTTP server")
		}
		if request.method == "GET" {
			if request.path == "/client/" && request.status == 200 && strings.Contains(request.csp, "script-src 'self'") && !strings.Contains(request.csp, "unsafe-inline") {
				seen["CSP shell"] = true
			}
			if strings.HasSuffix(request.path, ".js") && request.status == 200 {
				seen[request.path] = true
			}
			continue
		}
		expected := map[string]int{"/client/api/v1/login": 200, "/client/api/v1/hosts": 201, "/client/api/v1/hosts/webtest/disconnect": 204, "/client/api/v1/hosts/webtest/connect": 204}
		status, allowed := expected[request.path]
		if !allowed || request.method != "POST" {
			t.Errorf("unexpected browser mutation %s %s", request.method, request.path)
			continue
		}
		if request.status != status {
			t.Errorf("%s status %d, want %d", request.path, request.status, status)
		}
		if request.origin != origin || request.authorization {
			t.Errorf("browser origin/cookie authentication violated on %s", request.path)
		}
		if !strings.HasSuffix(request.path, "/login") && (!request.csrf || !request.cookie || !uuid.MatchString(request.idempotency)) {
			t.Errorf("missing real CSRF/cookie/UUID on %s", request.path)
		}
		seen[request.path] = true
	}
	for _, required := range []string{"CSP shell", "/client/assets/js/app.js", "/client/assets/js/core.js", "/client/assets/js/timeline.js", "/client/api/v1/login", "/client/api/v1/hosts", "/client/api/v1/hosts/webtest/disconnect", "/client/api/v1/hosts/webtest/connect"} {
		if !seen[required] {
			t.Errorf("missing real browser HTTP observation: %s", required)
		}
	}
	t.Log("verified DOM login, CSP/ES modules, cookie/CSRF writes, native host dialog, authoritative host feedback, immutable snapshots, disconnect/connect 204, selected controls, private draft retention, and no runtime exceptions after instrumentation")
}
