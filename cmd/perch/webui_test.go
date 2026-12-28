package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/microsoft/agent-host-protocol/clients/go/ahpws"
)

func TestWebUIOnSharedListener(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PERCH_DIR", filepath.Join(dir, "settings"))
	binaries := make(map[string]string)
	for _, agent := range []string{"zot", "copilot"} {
		binaries[agent] = filepath.Join(dir, agent)
		if out, err := exec.Command("go", "build", "-o", binaries[agent], "../../internal/testdata/fake"+agent).CombinedOutput(); err != nil {
			t.Fatalf("build fake %s: %v\n%s", agent, err, out)
		}
	}
	const browserToken = "synthetic-browser-test-token"
	path, err := settingsPath()
	if err != nil {
		t.Fatal(err)
	}
	st, err := loadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(st.Listen)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	logPath := filepath.Join(dir, "stderr.log")
	logs, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logs.Close() })
	serve := func(ctx context.Context, cfg config) error { return runWithOutput(ctx, cfg, logs) }
	go func() {
		done <- command(nil, serve).Run(runCtx, []string{"perch", "--web-ui", "--auth-token", browserToken,
			"--listen", net.JoinHostPort("0.0.0.0", port), "--allow-insecure-listen", "--allow-insecure-upstream", "--log-level", "debug", "--log-format", "text",
			"--agents=zot,copilot", "--cwd", dir, "--zot", binaries["zot"], "--copilot", binaries["copilot"]})
	}()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("bridge failed: %v", err)
			}
		case <-time.After(8 * time.Second):
			t.Error("bridge did not shut down")
		}
	})

	origin := "http://" + st.Listen
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := &http.Client{Jar: jar, Timeout: 3 * time.Second}
	do := func(method, path, body string, headers map[string]string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, origin+path, strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		return browser.Do(req)
	}
	check := func(method, path, body string, headers map[string]string, status int) []byte {
		t.Helper()
		res, err := do(method, path, body, headers)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != status {
			t.Fatalf("%s %s: status %d, want %d, read error %v", method, path, res.StatusCode, status, err)
		}
		return data
	}
	var shell []byte
	for len(shell) == 0 {
		res, err := do("GET", "/ui/", "", nil)
		if err == nil {
			if res.StatusCode == http.StatusOK {
				shell, _ = io.ReadAll(res.Body)
			}
			res.Body.Close()
		}
		select {
		case <-ctx.Done():
			t.Fatal("UI failed to start")
		case <-time.After(20 * time.Millisecond):
		}
	}
	if !bytes.Contains(shell, []byte("/ui/assets/")) {
		t.Fatal("shell did not use prefixed assets")
	}
	check("GET", "/ui/assets/js/app.js", "", nil, http.StatusOK)
	if icon := check("GET", "/favicon.ico", "", nil, http.StatusOK); !bytes.Equal(icon, check("GET", "/ui/assets/perch.png", "", nil, http.StatusOK)) {
		t.Fatal("root favicon does not match the UI icon")
	}
	const api = "/ui/api/v1"
	check("GET", api+"/hosts", "", map[string]string{"Authorization": "Bearer " + *st.Token}, http.StatusUnauthorized)
	check("GET", "/api/sessions", "", map[string]string{"Authorization": "Bearer " + browserToken}, http.StatusUnauthorized)
	check("GET", "/api/sessions", "", map[string]string{"Authorization": "Bearer " + *st.Token}, http.StatusOK)
	check("GET", "/uix", "", nil, http.StatusNotFound)
	loginBody := `{"token":"` + browserToken + `"}`
	check("POST", api+"/login", loginBody, map[string]string{"Origin": "http://example.org"}, http.StatusForbidden)
	var login struct{ CSRFToken string }
	if err := json.Unmarshal(check("POST", api+"/login", loginBody, map[string]string{"Origin": origin}, http.StatusOK), &login); err != nil || login.CSRFToken == "" {
		t.Fatalf("browser login failed: %v", err)
	}
	headers := map[string]string{"Origin": origin, "X-CSRF-Token": login.CSRFToken}
	check("POST", api+"/hosts/local/disconnect", "{}", map[string]string{"Origin": origin}, http.StatusForbidden)
	check("POST", api+"/hosts", `{"id":"other","endpoint":"ws://127.0.0.1:1"}`, headers, http.StatusForbidden)
	check("PUT", api+"/hosts/local", `{"endpoint":"ws://127.0.0.1:1"}`, headers, http.StatusForbidden)
	check("DELETE", api+"/hosts/local", "", headers, http.StatusForbidden)

	for {
		var hosts []model.Host
		if err := json.Unmarshal(check("GET", api+"/hosts", "", nil, http.StatusOK), &hosts); err != nil {
			t.Fatal(err)
		}
		if len(hosts) == 1 && hosts[0].ID == "local" && hosts[0].Status == "connected" {
			if strings.Contains(hosts[0].Endpoint, *st.Token) {
				t.Fatal("UI projection exposed the AHP connection token")
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("web head did not connect to the existing WebSocket endpoint")
		case <-time.After(20 * time.Millisecond):
		}
	}
	tr, err := ahpws.Connect(ctx, "ws"+strings.TrimPrefix(origin, "http")+"/ahp-bridge?tkn="+*st.Token)
	if err != nil {
		t.Fatal("direct AHP connection failed")
	}
	client, err := ahp.Connect(ctx, tr, ahp.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown(ctx)
	if _, err := client.Initialize(ctx, "webhead-test", ahptypes.SupportedProtocolVersions(), nil); err != nil {
		t.Fatal(err)
	}
	var catalog model.Catalog
	if err := json.Unmarshal(check("GET", api+"/hosts/local/sessions", "", nil, http.StatusOK), &catalog); err != nil || catalog.Stale || len(catalog.Sessions) != 2 {
		t.Fatalf("catalog not ready with both providers: %v", err)
	}
	events, err := do("GET", api+"/events?host=local", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	first, err := bufio.NewReader(events.Body).ReadString('\n')
	events.Body.Close()
	if err != nil || events.StatusCode != http.StatusOK || !strings.HasPrefix(events.Header.Get("Content-Type"), "text/event-stream") || !strings.HasPrefix(first, ":") {
		t.Fatalf("UI event stream did not flush: status %d, error %v", events.StatusCode, err)
	}
	headers["Idempotency-Key"] = "webhead-create"
	var op model.Operation
	if err := json.Unmarshal(check("POST", api+"/hosts/local/sessions", `{"provider":"copilot"}`, headers, http.StatusAccepted), &op); err != nil {
		t.Fatal(err)
	}
	for op.State != "confirmed" {
		if op.State != "pending" {
			t.Fatalf("session creation failed: %s (%s)", op.State, op.ErrorCode)
		}
		if err := json.Unmarshal(check("GET", api+"/operations/"+op.ID, "", nil, http.StatusOK), &op); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	var sessions ahptypes.ListSessionsResult
	if err := client.Request(ctx, "listSessions", ahptypes.ListSessionsParams{}, &sessions); err != nil {
		t.Fatal(err)
	}
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(logged, []byte("level=DEBUG msg=http.request.received")) || !bytes.Contains(logged, []byte("host.connection")) {
		t.Fatal("debug logging did not include HTTP and AHP lifecycle diagnostics")
	}
	if bytes.Contains(logged, []byte(browserToken)) {
		t.Fatal("browser login token was logged")
	}
	for _, session := range sessions.Items {
		if model.Handle(session.Resource) == op.Session && session.Provider == "copilot" {
			return
		}
	}
	t.Fatal("session created by the browser is not visible to the direct AHP client")
}
