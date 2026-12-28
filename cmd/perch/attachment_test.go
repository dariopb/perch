package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/perch/internal/ahphost"
	"github.com/dariopb/perch/internal/bridge"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/microsoft/agent-host-protocol/clients/go/ahpws"
)

// Exercise the actual CLI, not a bridge with a test-specific logger. Attachment
// instructions must reach the terminal without --debug and identify each chat.
func TestCLIPrintsAttachmentCommand(t *testing.T) {
	testCLIPrintsAttachmentCommand(t, "")
}

func TestCLIPrintsAttachmentCommandWithRealZot(t *testing.T) {
	bin := os.Getenv("ZOT_BIN")
	if bin == "" {
		t.Skip("set ZOT_BIN to test CLI terminal output with the installed zot")
	}
	testCLIPrintsAttachmentCommand(t, bin)
}

func testCLIPrintsAttachmentCommand(t *testing.T, realZot string) {
	t.Helper()
	dir := t.TempDir()
	bin, fake := filepath.Join(dir, "perch"), filepath.Join(dir, "zot")
	for _, build := range []struct{ output, pkg string }{{bin, "."}, {fake, "../../internal/testdata/fakezot"}} {
		if output, err := exec.Command("go", "build", "-o", build.output, build.pkg).CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", build.pkg, err, output)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	zot := fake
	if realZot != "" {
		zot = realZot
	}
	args := []string{"--no-token", "--cwd", dir, "--zot", zot}
	if realZot != "" {
		args = append(args, "--", "--provider", "openai", "--model", "gpt-4o-mini", "--no-ext", "--no-mcp", "--no-skill", "--no-context-files")
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(os.Environ(), "PERCH_DIR="+filepath.Join(dir, "settings"), "ZOT_HOME="+filepath.Join(dir, "zot-home"), "OPENAI_API_KEY=synthetic-key")
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		_ = cmd.Wait()
	})
	lines := make(chan string, 100)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
	}()
	waitLine := func(match func(string) bool) string {
		t.Helper()
		for {
			select {
			case line, ok := <-lines:
				if !ok {
					t.Fatal("CLI exited before printing attachment instructions")
				}
				t.Log(line)
				if match(line) {
					return line
				}
			case <-ctx.Done():
				t.Fatal("timed out waiting for CLI output")
			}
		}
	}
	const prefix = "perch listening on "
	url := strings.TrimPrefix(waitLine(func(s string) bool { return strings.HasPrefix(s, prefix) }), prefix)
	// No client has connected yet: startup must already provide a live TUI
	// endpoint, not the temporary (and now closed) model-probe socket.
	commandPattern := regexp.MustCompile(`^'([^']+)' --continuous '([^']+)' --continuous-conversation '([^']+)' --cwd '([^']+)'$`)
	waitLine(func(s string) bool { return strings.Contains(s, "session ahp-session:/initial: attach a TUI:") })
	initialLine := waitLine(func(s string) bool { return strings.HasPrefix(s, fmt.Sprintf("'%s' --continuous '", zot)) })
	initial := commandPattern.FindStringSubmatch(initialLine)
	if len(initial) != 5 || initial[1] != zot || initial[3] == "" || initial[4] != dir {
		t.Fatalf("invalid startup attachment command: %s", initialLine)
	}
	if _, err := os.Stat(initial[2]); err != nil {
		t.Fatalf("startup socket is unavailable: %v", err)
	}
	if realZot == "" && initial[3] != "conv-ahp-initial" {
		t.Fatalf("wrong initial conversation: %s", initialLine)
	}
	tr, err := ahpws.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	client, err := ahp.Connect(ctx, tr, ahp.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown(context.Background())
	if _, err := client.Initialize(ctx, "cli-test", ahptypes.SupportedProtocolVersions(), nil); err != nil {
		t.Fatal(err)
	}
	var catalogue ahptypes.ListSessionsResult
	if err := client.Request(ctx, "listSessions", ahptypes.ListSessionsParams{}, &catalogue); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, summary := range catalogue.Items {
		if summary.Resource == ahphost.SessionURI("initial") {
			found = true
		}
	}
	if !found {
		t.Fatalf("initial session is not discoverable: %+v", catalogue)
	}
	seen := map[string]bool{initial[2]: true}
	for _, id := range []string{"first", "second"} {
		if err := client.Request(ctx, "createSession", ahptypes.CreateSessionParams{Channel: ahphost.SessionURI(id), WorkingDirectories: []ahptypes.URI{ahphost.PathToFileURI(dir)}}, nil); err != nil {
			t.Fatal(err)
		}
		waitLine(func(s string) bool {
			return strings.Contains(s, "session "+string(ahphost.SessionURI(id))+": attach a TUI:")
		})
		want := fmt.Sprintf("'%s' --continuous '", zot)
		line := waitLine(func(s string) bool { return strings.HasPrefix(s, want) })
		match := commandPattern.FindStringSubmatch(line)
		if len(match) != 5 || match[1] != zot || match[3] == "" || match[4] != dir {
			t.Fatalf("invalid attachment command: %s", line)
		}
		if realZot == "" && match[3] != "conv-ahp-"+id {
			t.Fatalf("wrong session attachment command: %s", line)
		}
		if seen[match[2]] {
			t.Fatalf("sessions share an attachment endpoint: %s", line)
		}
		seen[match[2]] = true
		if _, err := os.Stat(match[2]); err != nil {
			t.Fatalf("printed socket is unavailable: %v", err)
		}
	}

	// The real CLI serves management and AHP on the same port. A connection
	// subscribed to both a session and its chat is counted only once.
	for _, channel := range []ahphost.URI{ahphost.SessionURI("second"), ahphost.ChatURI("second")} {
		if err := client.Request(ctx, "subscribe", ahptypes.SubscribeParams{Channel: channel}, nil); err != nil {
			t.Fatal(err)
		}
	}
	api := strings.TrimSuffix(strings.Replace(url, "ws://", "http://", 1), "/ahp-bridge") + "/api"
	uiRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(api, "/api")+"/ui/", nil)
	if err != nil {
		t.Fatal(err)
	}
	uiResponse, err := http.DefaultClient.Do(uiRequest)
	if err != nil {
		t.Fatal(err)
	}
	uiResponse.Body.Close()
	if uiResponse.StatusCode != http.StatusNotFound {
		t.Fatalf("disabled UI route: got %s, want 404", uiResponse.Status)
	}
	getJSON := func(path string, into any) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, api+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %s", path, resp.Status)
		}
		if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
			t.Fatal(err)
		}
	}
	var list struct {
		Sessions []bridge.ManagedSession `json:"sessions"`
	}
	getJSON("/sessions", &list)
	if len(list.Sessions) != 3 {
		t.Fatalf("management catalogue: %+v", list)
	}
	var second bridge.ManagedSession
	getJSON("/sessions/second", &second)
	if second.ID != "second" || !second.Managed || !second.Connected || second.CWD != dir || second.AttachCommand == "" || second.ConversationID == "" || second.Connections.AHP != 1 || second.Connections.TUI != nil {
		t.Fatalf("management session: %+v", second)
	}
	var status struct {
		Sessions    int                       `json:"sessions"`
		Connections bridge.ManagedConnections `json:"connections"`
	}
	getJSON("", &status)
	if status.Sessions != 3 || status.Connections.AHP != 1 || status.Connections.TUI != nil {
		t.Fatalf("management status: %+v", status)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, api+"/sessions/second/stop", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("stop: %s", resp.Status)
	}
	getJSON("/sessions", &list)
	if len(list.Sessions) != 2 {
		t.Fatalf("stopped session still listed: %+v", list)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Dir(second.Endpoint)); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stop did not remove owned host store")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
