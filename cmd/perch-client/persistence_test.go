package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/config"
	"github.com/dariopb/perch/pkg/model"
)

// Every upstream in these tests is explicitly disabled, including after reload.
const persistenceDisabledYAML = `settings:
  theme: dark
hosts:
  - id: offline
    label: Offline host
    endpoint: wss://never-connect.invalid/ahp
    enabled: false
    token: INLINE-UPSTREAM-SECRET
`

func persistenceWrite(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func persistenceAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("expected %s not to exist; stat error: %v", path, err)
	}
}

func persistenceEnv(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) { value, ok := values[key]; return value, ok }
}

func persistenceDisabledHost(t *testing.T, o config.Options) {
	t.Helper()
	if len(o.Hosts) != 1 {
		t.Fatal("expected exactly one disabled host")
	}
	h := o.Hosts[0]
	if h.ID != "offline" || h.Label != "Offline host" || h.Endpoint != "wss://never-connect.invalid/ahp" || h.Enabled == nil || *h.Enabled || h.Token != "INLINE-UPSTREAM-SECRET" {
		t.Fatal("disabled host fields or inline credential were lost")
	}
}

func TestPersistenceCommandDefaultPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	path := filepath.Join(dir, "config.yaml")
	var got config.Options
	calls := 0
	fakeRun := func(_ context.Context, o config.Options, _, _ io.Writer) error {
		calls++
		got = o
		return nil
	}
	run := func() {
		t.Helper()
		if err := newCommand(io.Discard, io.Discard, nil, fakeRun).Run(context.Background(), []string{"client", "serve"}); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if calls != 1 || got.ConfigPath != path || !filepath.IsAbs(got.ConfigPath) {
		t.Fatal("missing default configuration did not resolve to absolute cwd/config.yaml")
	}
	want := config.Defaults()
	want.ConfigPath = path
	if !reflect.DeepEqual(got, want) {
		t.Fatal("missing implicit configuration did not use defaults")
	}
	persistenceAbsent(t, path) // Parsing alone must never create the file.

	persistenceWrite(t, path, persistenceDisabledYAML)
	run()
	if calls != 2 || got.ConfigPath != path || got.Settings.Theme != "dark" {
		t.Fatal("existing default YAML was not loaded")
	}
	persistenceDisabledHost(t, got)
	data, err := os.ReadFile(path)
	if err != nil || string(data) != persistenceDisabledYAML {
		t.Fatal("command parsing modified existing YAML")
	}
}

func TestPersistenceCommandExplicitPathsAndPrecedence(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	persistenceWrite(t, filepath.Join(dir, "config.yaml"), "requestTimeout: 11s\n"+persistenceDisabledYAML)
	persistenceWrite(t, filepath.Join(dir, "env.yaml"), "requestTimeout: 12s\n"+persistenceDisabledYAML)
	persistenceWrite(t, filepath.Join(dir, "flag.yaml"), "requestTimeout: 13s\n"+persistenceDisabledYAML)
	const secret = "PRIVATE-PATH-SENTINEL"
	for _, tc := range []struct {
		name        string
		env         map[string]string
		flags       []string
		wantPath    string
		wantTimeout time.Duration
	}{
		{name: "missing flag", flags: []string{"--config", secret + ".yaml"}},
		{name: "missing env", env: map[string]string{"AHP_CLIENT_CONFIG": secret + ".yaml"}},
		{name: "empty flag", flags: []string{"--config="}},
		{name: "empty env", env: map[string]string{"AHP_CLIENT_CONFIG": ""}},
		{name: "empty flag beats valid env", env: map[string]string{"AHP_CLIENT_CONFIG": "env.yaml"}, flags: []string{"--config="}},
		{name: "env beats default", env: map[string]string{"AHP_CLIENT_CONFIG": "env.yaml"}, wantPath: "env.yaml", wantTimeout: 12 * time.Second},
		{name: "env option beats YAML", env: map[string]string{"AHP_CLIENT_CONFIG": "env.yaml", "AHP_CLIENT_REQUEST_TIMEOUT": "14s"}, wantPath: "env.yaml", wantTimeout: 14 * time.Second},
		{name: "flag beats env", env: map[string]string{"AHP_CLIENT_CONFIG": "env.yaml", "AHP_CLIENT_REQUEST_TIMEOUT": "14s"}, flags: []string{"--config", "flag.yaml", "--request-timeout", "15s"}, wantPath: "flag.yaml", wantTimeout: 15 * time.Second},
		{name: "valid flag beats missing env", env: map[string]string{"AHP_CLIENT_CONFIG": secret + ".yaml"}, flags: []string{"--config", "flag.yaml"}, wantPath: "flag.yaml", wantTimeout: 13 * time.Second},
		{name: "valid flag beats empty env", env: map[string]string{"AHP_CLIENT_CONFIG": ""}, flags: []string{"--config", "flag.yaml"}, wantPath: "flag.yaml", wantTimeout: 13 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			calls := 0
			var got config.Options
			fakeRun := func(_ context.Context, o config.Options, _, _ io.Writer) error { calls++; got = o; return nil }
			args := append([]string{"client", "serve"}, tc.flags...)
			err := newCommand(&out, &stderr, persistenceEnv(tc.env), fakeRun).Run(context.Background(), args)
			if tc.wantPath == "" {
				if err == nil || calls != 0 {
					t.Fatal("invalid explicit path must fail without invoking serve")
				}
				text := err.Error() + publicError(err) + out.String() + stderr.String()
				if strings.Contains(text, secret) || strings.Contains(text, dir) || !strings.HasPrefix(publicError(err), "config:") {
					t.Fatal("configuration path error was not sanitized")
				}
				persistenceAbsent(t, filepath.Join(dir, secret+".yaml"))
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if calls != 1 || got.ConfigPath != filepath.Join(dir, tc.wantPath) || got.RequestTimeout != tc.wantTimeout || got.Settings.Theme != "dark" {
				t.Fatal("configuration path or option precedence incorrect")
			}
			persistenceDisabledHost(t, got)
		})
	}
}

// Capture the actual ephemeral listener address from structured startup logging,
// avoiding both port reservation races and unsynchronized buffer reads.
type persistenceStartupWriter struct {
	mu      sync.Mutex
	pending []byte
	started chan string
}

func (w *persistenceStartupWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pending = append(w.pending, p...)
	for {
		i := bytes.IndexByte(w.pending, '\n')
		if i < 0 {
			break
		}
		var entry struct {
			Message string `json:"msg"`
			Listen  string `json:"listen"`
		}
		if json.Unmarshal(w.pending[:i], &entry) == nil && entry.Message == "HTTP server started" {
			select {
			case w.started <- entry.Listen:
			default:
			}
		}
		w.pending = w.pending[i+1:]
	}
	return len(p), nil
}

func persistenceStart(t *testing.T, o config.Options) (string, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	writer := &persistenceStartupWriter{started: make(chan string, 1)}
	done := make(chan struct{})
	var result error
	go func() { result = serve(ctx, o, writer, io.Discard); close(done) }()
	var once sync.Once
	stop := func() {
		t.Helper()
		once.Do(func() {
			cancel()
			select {
			case <-done:
				if result != nil {
					t.Errorf("serve failed: %v", result)
				}
			case <-time.After(5 * time.Second):
				t.Error("serve failed to shut down")
			}
		})
	}
	t.Cleanup(stop)
	select {
	case addr := <-writer.started:
		if addr == "" {
			t.Fatal("startup log omitted listener address")
		}
		return "http://" + addr, stop
	case <-done:
		t.Fatalf("serve exited before startup: %v", result)
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not report startup")
	}
	return "", stop
}

func persistenceGet(t *testing.T, url, token string, want int) {
	t.Helper()
	// No proxy or redirects: these requests must stay on our loopback listener.
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("GET %s: got %d, want %d", req.URL.Path, resp.StatusCode, want)
	}
}

func TestPersistenceServeSavesEffectiveConfigurationAndAuth(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	path := filepath.Join(dir, "config.yaml")
	tokenPath := filepath.Join(t.TempDir(), "http-token")
	const httpToken = "HTTP-BOOTSTRAP-SECRET-NOT-IN-YAML"
	persistenceWrite(t, tokenPath, httpToken+"\n")
	persistenceWrite(t, path, "listen: '127.0.0.1:0'\nrequestTimeout: 11s\n"+persistenceDisabledYAML)
	var effective config.Options
	cmd := newCommand(io.Discard, io.Discard, persistenceEnv(map[string]string{"AHP_CLIENT_REQUEST_TIMEOUT": "12s", "AHP_CLIENT_DIAL_TIMEOUT": "3s"}), func(_ context.Context, o config.Options, _, _ io.Writer) error { effective = o; return nil })
	if err := cmd.Run(context.Background(), []string{"client", "serve", "--base-path", "/client", "--request-timeout", "13s", "--shutdown-timeout", "1s", "--auth-token-file", tokenPath}); err != nil {
		t.Fatal(err)
	}
	if effective.ConfigPath != path || effective.DialTimeout != 3*time.Second || effective.RequestTimeout != 13*time.Second || effective.HTTPToken != httpToken {
		t.Fatal("effective CLI options incorrect")
	}
	persistenceDisabledHost(t, effective)
	url, stop := persistenceStart(t, effective)
	persistenceGet(t, url+"/client/healthz", "", http.StatusOK)
	persistenceGet(t, url+"/client/api/v1/hosts", "", http.StatusUnauthorized)
	persistenceGet(t, url+"/client/api/v1/hosts", "incorrect-token", http.StatusUnauthorized)
	persistenceGet(t, url+"/client/api/v1/hosts", httpToken, http.StatusOK)
	stop()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("saved configuration mode = %o, want 600", info.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("token: INLINE-UPSTREAM-SECRET")) || !bytes.Contains(data, []byte("authTokenFile:")) || !bytes.Contains(data, []byte(tokenPath)) || bytes.Contains(data, []byte(httpToken)) {
		t.Fatal("YAML must contain inline upstream secret and HTTP token reference, not HTTP token bytes")
	}
	reloaded, err := config.Load(path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	persistenceDisabledHost(t, reloaded)
	if reloaded.Settings != (model.Settings{Theme: "dark"}) || reloaded.AuthTokenFile != tokenPath || reloaded.HTTPToken != httpToken {
		t.Fatal("settings or HTTP token reference did not survive reload")
	}
	// ConfigPath is CLI metadata, intentionally not serialized by config.Load.
	reloaded.ConfigPath = path
	if !reflect.DeepEqual(reloaded, effective) {
		t.Fatal("effective options changed after save/reload")
	}
	url, stopRestart := persistenceStart(t, reloaded)
	persistenceGet(t, url+"/client/api/v1/hosts", "", http.StatusUnauthorized)
	persistenceGet(t, url+"/client/api/v1/hosts", httpToken, http.StatusOK)
	stopRestart()
}

func TestRuntimeTokenOverridesFileAndIsNotPersisted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	persistenceWrite(t, path, "listen: '127.0.0.1:0'\nauthTokenFile: unused-token-path\n")
	const token = "SYNTHETIC-RUNTIME-ONLY-TOKEN"
	var effective config.Options
	cmd := newCommand(io.Discard, io.Discard, nil, func(_ context.Context, o config.Options, _, _ io.Writer) error {
		effective = o
		return nil
	})
	if err := cmd.Run(context.Background(), []string{"client", "serve", "--config", path, "--auth-token", token}); err != nil {
		t.Fatal(err)
	}
	url, stop := persistenceStart(t, effective)
	persistenceGet(t, url+"/api/v1/hosts", "", http.StatusUnauthorized)
	persistenceGet(t, url+"/api/v1/hosts", token, http.StatusOK)
	stop()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(token)) || bytes.Contains(data, []byte("authToken")) {
		t.Fatal("runtime authentication was persisted")
	}
}

func TestPersistenceServeCreatesMissingDefault(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	path := filepath.Join(dir, "config.yaml")
	var effective config.Options
	fakeRun := func(_ context.Context, o config.Options, _, _ io.Writer) error {
		effective = o
		return nil
	}
	if err := newCommand(io.Discard, io.Discard, nil, fakeRun).Run(context.Background(), []string{"client", "serve", "--listen", "127.0.0.1:0", "--shutdown-timeout", "1s"}); err != nil {
		t.Fatal(err)
	}
	persistenceAbsent(t, path)
	if effective.ConfigPath != path {
		t.Fatal("implicit default path was not resolved")
	}
	_, stop := persistenceStart(t, effective)
	// The initial save must be complete before startup is announced.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("new configuration mode = %o, want 600", info.Mode().Perm())
	}
	stop()
	loaded, err := config.Load(path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Listen != effective.Listen || loaded.ShutdownTimeout != time.Second || loaded.Settings.Theme != "system" || len(loaded.Hosts) != 0 {
		t.Fatal("new default configuration did not retain effective options")
	}
}

func TestPersistenceFailedBindDoesNotWrite(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	for _, exists := range []bool{false, true} {
		name := "missing"
		if exists {
			name = "existing"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			original := "# preserve these exact bytes\n" + persistenceDisabledYAML
			if exists {
				persistenceWrite(t, path, original)
			}
			o, err := config.Load("", nil, nil)
			if exists {
				o, err = config.Load(path, nil, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			o.ConfigPath, o.Listen = path, occupied.Addr().String()
			o.Settings.Theme = "light" // Would change existing bytes if Save ran.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err = serve(ctx, o, io.Discard, io.Discard)
			if err == nil || publicError(err) != "perch-client: listener setup failed" {
				t.Fatalf("expected sanitized bind failure, got %v", err)
			}
			if !exists {
				persistenceAbsent(t, path)
				return
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != original {
				t.Fatal("failed bind overwrote configuration")
			}
		})
	}
}

func TestPersistenceFailedTLSDoesNotWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	o := config.Defaults()
	o.ConfigPath, o.Listen = path, "127.0.0.1:0"
	// Simulate TLS files disappearing after config validation.
	o.TLSCert, o.TLSKey = filepath.Join(t.TempDir(), "missing-cert"), filepath.Join(t.TempDir(), "missing-key")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := serve(ctx, o, io.Discard, io.Discard); publicError(err) != "perch-client: TLS setup failed" {
		t.Fatalf("expected sanitized TLS setup failure, got %v", err)
	}
	persistenceAbsent(t, path)
}

// Exercise the actual service adapters and HTTP settings dependency, not just
// startup serialization. Every registered host remains disabled on both runs.
func TestPersistenceRuntimeHostAndSettingsRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	o := config.Defaults()
	o.ConfigPath, o.Listen, o.ShutdownTimeout = path, "127.0.0.1:0", time.Second
	url, stop := persistenceStart(t, o)
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
	request := func(method, url, body string, status int, dst any) {
		t.Helper()
		req, err := http.NewRequest(method, url, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != status {
			t.Fatalf("%s %s: got %d, want %d", method, req.URL.Path, resp.StatusCode, status)
		}
		if dst != nil {
			if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(dst); err != nil {
				t.Fatal(err)
			}
		}
	}
	var settings model.Settings
	request("GET", url+"/api/v1/settings", "", 200, &settings)
	if settings.Theme != "system" {
		t.Fatal("incorrect initial UI theme")
	}
	request("PUT", url+"/api/v1/settings", `{"theme":"light"}`, 200, &settings)
	request("POST", url+"/api/v1/hosts", `{"id":"offline","label":"Offline host","endpoint":"wss://never-connect.invalid/ahp","enabled":false,"token":"INLINE-UPSTREAM-SECRET"}`, 201, nil)
	loaded, err := config.Load(path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Settings.Theme != "light" {
		t.Fatal("HTTP settings change was not persisted before response")
	}
	persistenceDisabledHost(t, loaded)
	stop()
	loaded.ConfigPath = path
	url, stop = persistenceStart(t, loaded)
	request("GET", url+"/api/v1/settings", "", 200, &settings)
	if settings.Theme != "light" {
		t.Fatal("UI theme was not restored on restart")
	}
	var hosts []model.Host
	request("GET", url+"/api/v1/hosts", "", 200, &hosts)
	if len(hosts) != 1 || hosts[0].Enabled || !hosts[0].HasCredential {
		t.Fatal("disabled host/credential was not restored")
	}
	request("DELETE", url+"/api/v1/hosts/offline", "", 204, nil)
	loaded, err = config.Load(path, nil, nil)
	if err != nil || len(loaded.Hosts) != 0 {
		t.Fatal("host removal was not persisted")
	}
	stop()
}

func TestPersistenceEmptyConfigPathIsMemoryOnly(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", home)
	// Even an explicit CLI environment path must not affect programmatic serve.
	envPath := filepath.Join(home, "from-env.yaml")
	t.Setenv("AHP_CLIENT_CONFIG", envPath)
	o := config.Defaults()
	o.Listen, o.ShutdownTimeout = "127.0.0.1:0", time.Second
	o.Settings.Theme = "dark"
	off := false
	o.Hosts = []config.Host{{ID: "offline", Endpoint: "wss://never-connect.invalid/ahp", Enabled: &off, Token: "INLINE-UPSTREAM-SECRET"}}
	url, stop := persistenceStart(t, o)
	persistenceGet(t, url+"/api/v1/hosts", "", http.StatusOK)
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
	for _, resource := range []string{"settings", "hosts"} {
		resp, err := client.Get(url + "/api/v1/" + resource)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 {
			t.Fatal("memory state read failed")
		}
		if resource == "settings" {
			var settings model.Settings
			if json.Unmarshal(data, &settings) != nil || settings.Theme != "dark" {
				t.Fatal("memory theme did not honor startup options")
			}
		} else {
			var hosts []model.Host
			if json.Unmarshal(data, &hosts) != nil || len(hosts) != 1 || hosts[0].Enabled || !hosts[0].HasCredential {
				t.Fatal("memory host did not honor disabled/token startup options")
			}
		}
	}
	stop()
	for _, path := range []string{filepath.Join(dir, "config.yaml"), filepath.Join(home, "config.yaml"), envPath} {
		persistenceAbsent(t, path)
	}
	for _, path := range []string{dir, home} {
		entries, err := os.ReadDir(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatal("memory-only serve created filesystem state")
		}
	}
}
