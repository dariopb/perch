package main

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/perch/internal/ahphost"
	"github.com/dariopb/perch/internal/bridge"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/microsoft/agent-host-protocol/clients/go/ahpws"
)

type cliPersistenceRecord struct {
	ID             string `json:"id"`
	CWD            string `json:"cwd"`
	Title          string `json:"title"`
	CreatedAt      string `json:"createdAt"`
	ConversationID string `json:"conversationId"`
	StorageID      string `json:"storageId"`
}

// Use the real CLI's default registry wiring, not bridge.Options.SessionsDir.
// Deleting initial before the final restart also catches an unconditional
// startup initial session that would otherwise be hidden by its restored ID.
func TestCLIDefaultSessionPersistence(t *testing.T) {
	dir := t.TempDir()
	bin, fake := filepath.Join(dir, "perch"), filepath.Join(dir, "zot")
	buildCtx, buildCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer buildCancel()
	for _, build := range []struct{ output, pkg string }{{bin, "."}, {fake, "../../internal/testdata/fakezot"}} {
		if output, err := exec.CommandContext(buildCtx, "go", "build", "-o", build.output, build.pkg).CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", build.pkg, err, output)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	settingsDir := filepath.Join(dir, "settings")
	sessionsDir := filepath.Join(settingsDir, "sessions")
	registryPath := filepath.Join(sessionsDir, "sessions.json")
	readRegistry := func() map[string]cliPersistenceRecord {
		t.Helper()
		data, err := os.ReadFile(registryPath)
		if err != nil {
			t.Fatal(err)
		}
		var registry struct {
			Version  int                    `json:"version"`
			Sessions []cliPersistenceRecord `json:"sessions"`
		}
		if err := json.Unmarshal(data, &registry); err != nil {
			t.Fatal(err)
		}
		if registry.Version != 1 {
			t.Fatalf("unexpected registry version: %s", data)
		}
		records := make(map[string]cliPersistenceRecord)
		for _, record := range registry.Sessions {
			if _, exists := records[record.ID]; exists {
				t.Fatalf("duplicate registry ID: %s", data)
			}
			records[record.ID] = record
		}
		return records
	}
	assertStores := func(records map[string]cliPersistenceRecord) {
		t.Helper()
		seen := make(map[string]bool)
		for id, record := range records {
			decoded, err := hex.DecodeString(record.StorageID)
			if err != nil || len(decoded) != 16 || hex.EncodeToString(decoded) != record.StorageID || seen[record.StorageID] {
				t.Fatalf("invalid or shared random storage ID: %+v", record)
			}
			seen[record.StorageID] = true
			if record.ID != id || record.CWD != dir || record.CreatedAt == "" || record.ConversationID == "" {
				t.Fatalf("incomplete persisted identity: %+v", record)
			}
			data, err := os.ReadFile(filepath.Join(sessionsDir, "stores", record.StorageID, "fake-continuous.json"))
			if err != nil {
				t.Fatalf("durable store for %s: %v", id, err)
			}
			var saved struct {
				Conversations map[string]json.RawMessage `json:"conversations"`
			}
			if err := json.Unmarshal(data, &saved); err != nil || saved.Conversations[record.ConversationID] == nil {
				t.Fatalf("store lost conversation %s: %s (%v)", record.ConversationID, data, err)
			}
		}
	}

	first := startPersistenceCLI(t, ctx, bin, fake, dir, settingsDir)
	initial := first.sessions("initial")
	if records := readRegistry(); len(records) != 1 || records["initial"].ConversationID != initial["initial"].ConversationID {
		t.Fatalf("default initial session not persisted: %+v", records)
	}
	tr, err := ahpws.Connect(ctx, first.url)
	if err != nil {
		t.Fatal(err)
	}
	client, err := ahp.Connect(ctx, tr, ahp.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })
	if _, err := client.Initialize(ctx, "cli-persistence-test", ahptypes.SupportedProtocolVersions(), nil); err != nil {
		t.Fatal(err)
	}
	if err := client.Request(ctx, "createSession", ahptypes.CreateSessionParams{Channel: ahphost.SessionURI("extra"), WorkingDirectories: []ahptypes.URI{ahphost.PathToFileURI(dir)}}, nil); err != nil {
		t.Fatal(err)
	}
	before := first.sessions("initial", "extra")
	records := readRegistry()
	if len(records) != 2 {
		t.Fatalf("initial and extra not persisted: %+v", records)
	}
	assertStores(records)
	for id, session := range before {
		if records[id].ConversationID != session.ConversationID {
			t.Fatalf("registry and live conversation differ for %s: %+v / %+v", id, records[id], session)
		}
		if filepath.Dir(session.Endpoint) == filepath.Join(sessionsDir, "stores", records[id].StorageID) {
			t.Fatalf("runtime socket lives in durable store: %s", session.Endpoint)
		}
	}
	_ = client.Shutdown(ctx)
	first.stop()
	if got := readRegistry(); !reflect.DeepEqual(got, records) {
		t.Fatalf("graceful shutdown changed registry: %+v; want %+v", got, records)
	}
	assertStores(records)
	for _, session := range before {
		if _, err := os.Lstat(filepath.Dir(session.Endpoint)); !os.IsNotExist(err) {
			t.Fatalf("graceful shutdown kept runtime directory: %s (%v)", session.Endpoint, err)
		}
	}

	second := startPersistenceCLI(t, ctx, bin, fake, dir, settingsDir)
	after := second.sessions("initial", "extra")
	for id, old := range before {
		if after[id].Endpoint == old.Endpoint || after[id].ConversationID != old.ConversationID || after[id].CreatedAt != old.CreatedAt {
			t.Fatalf("restart did not rotate endpoint and preserve identity: before=%+v after=%+v", old, after[id])
		}
	}
	if got := readRegistry(); !reflect.DeepEqual(got, records) {
		t.Fatalf("restart changed registry: %+v; want %+v", got, records)
	}

	// Explicit management deletion is different from graceful shutdown: it
	// removes the registry entry AND the random-ID store, not just the socket dir.
	second.request(http.MethodPost, "/sessions/initial/stop", http.StatusNoContent, nil)
	second.sessions("extra")
	deletedStore := filepath.Join(sessionsDir, "stores", records["initial"].StorageID)
	for {
		if _, err := os.Lstat(deletedStore); os.IsNotExist(err) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("management deletion did not remove durable store")
		case <-time.After(10 * time.Millisecond):
		}
	}
	delete(records, "initial")
	if got := readRegistry(); !reflect.DeepEqual(got, records) {
		t.Fatalf("deletion did not remove registry entry: %+v", got)
	}
	second.stop()
	assertStores(records)

	third := startPersistenceCLI(t, ctx, bin, fake, dir, settingsDir)
	final := third.sessions("extra") // No new initial when registry sessions exist.
	third.request(http.MethodGet, "/sessions/initial", http.StatusNotFound, nil)
	if final["extra"].Endpoint == after["extra"].Endpoint || final["extra"].ConversationID != after["extra"].ConversationID {
		t.Fatalf("surviving session lost identity: %+v", final)
	}
	third.stop()
	if got := readRegistry(); !reflect.DeepEqual(got, records) {
		t.Fatalf("deleted session restored or extra initial created: %+v", got)
	}
	if _, err := os.Lstat(deletedStore); !os.IsNotExist(err) {
		t.Fatalf("restart recreated deleted store: %v", err)
	}
	assertStores(records)
}

type persistenceCLI struct {
	t       *testing.T
	ctx     context.Context
	url     string
	api     string
	cmd     *exec.Cmd
	done    <-chan error
	stopped bool
}

func startPersistenceCLI(t *testing.T, ctx context.Context, bin, fake, cwd, settingsDir string) *persistenceCLI {
	t.Helper()
	return startPersistenceCLIWithArgs(t, ctx, bin, cwd, settingsDir, "--zot", fake)
}

func startPersistenceCLIWithArgs(t *testing.T, ctx context.Context, bin, cwd, settingsDir string, args ...string) *persistenceCLI {
	t.Helper()
	cmd := exec.CommandContext(ctx, bin, append([]string{"--no-token", "--cwd", cwd}, args...)...)
	cmd.Env = append(os.Environ(), "PERCH_DIR="+settingsDir, "ZOT_HOME="+filepath.Join(cwd, "zot-home"))
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := make(chan string, 100)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
	}()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	p := &persistenceCLI{t: t, ctx: ctx, cmd: cmd, done: done}
	t.Cleanup(func() {
		if !p.stopped {
			_ = cmd.Process.Signal(os.Interrupt)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				_ = cmd.Process.Kill()
				<-done
			}
		}
	})
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatal("CLI exited before session startup completed")
			}
			t.Log(line)
			if strings.HasPrefix(line, "perch listening on ") {
				p.url = strings.TrimPrefix(line, "perch listening on ")
				p.api = strings.TrimSuffix(strings.Replace(p.url, "ws://", "http://", 1), "/ahp-bridge") + "/api"
			}
			if p.url != "" && (strings.Contains(line, "initial session: open it") || strings.Contains(line, " sessions; open them")) {
				return p
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for CLI startup")
		}
	}
}

func (p *persistenceCLI) request(method, path string, status int, into any) {
	p.t.Helper()
	req, err := http.NewRequestWithContext(p.ctx, method, p.api+path, nil)
	if err != nil {
		p.t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != status {
		p.t.Fatalf("%s %s: %s", method, path, resp.Status)
	}
	if into != nil {
		if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
			p.t.Fatal(err)
		}
	}
}

func (p *persistenceCLI) sessions(ids ...string) map[string]bridge.ManagedSession {
	p.t.Helper()
	for {
		var list struct {
			Sessions []bridge.ManagedSession `json:"sessions"`
		}
		p.request(http.MethodGet, "/sessions", http.StatusOK, &list)
		if len(list.Sessions) != len(ids) {
			p.t.Fatalf("unexpected CLI session catalogue (want %v): %+v", ids, list)
		}
		result := make(map[string]bridge.ManagedSession)
		for _, session := range list.Sessions {
			result[session.ID] = session
		}
		ready := true
		endpoints := make(map[string]bool)
		for _, id := range ids {
			s, exists := result[id]
			if !exists {
				p.t.Fatalf("missing session %s: %+v", id, list)
			}
			if !s.Connected || s.Starting || s.Endpoint == "" || s.ConversationID == "" {
				ready = false
				continue
			}
			if !s.Managed || s.AttachCommand == "" || endpoints[s.Endpoint] {
				p.t.Fatalf("invalid managed attachment: %+v", s)
			}
			endpoints[s.Endpoint] = true
			if _, err := os.Stat(s.Endpoint); err != nil {
				p.t.Fatalf("attachment socket unavailable: %v", err)
			}
		}
		if ready {
			return result
		}
		select {
		case <-p.ctx.Done():
			p.t.Fatalf("timed out waiting for live sessions: %+v", list)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (p *persistenceCLI) stop() {
	p.t.Helper()
	if err := p.cmd.Process.Signal(os.Interrupt); err != nil {
		p.t.Fatal(err)
	}
	select {
	case err := <-p.done:
		p.stopped = true
		if err != nil {
			p.t.Fatalf("CLI graceful shutdown: %v", err)
		}
	case <-p.ctx.Done():
		p.t.Fatal("timed out waiting for graceful CLI shutdown")
	}
}
