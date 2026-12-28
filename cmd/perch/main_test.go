package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCommandParsing(t *testing.T) {
	args, forwarded := splitArgs([]string{"perch", "--cwd", "/project", "--listen", "192.168.1.166:8765", "--no-token", "--", "--provider", "openai", "--model", "gpt-4o-mini"})
	var got config
	cmd := command(forwarded, func(_ context.Context, c config) error { got = c; return nil })
	if err := cmd.Run(context.Background(), args); err != nil {
		t.Fatal(err)
	}
	if got.cwd != "/project" || got.listen != "192.168.1.166:8765" || !got.noToken || !reflect.DeepEqual(got.zotArgs, forwarded) {
		t.Fatalf("parsed: %+v", got)
	}
	for _, args := range [][]string{
		{"--unknown"}, {"positional"}, {"-host", "127.0.0.1"}, {"-port", "8765"},
		{"--conversation", "abc"}, {"--workspace", "main"}, {"--endpoint-token-file", "secret"},
		{"--web-ui"}, {"--web-ui", "--web-ui-token-file", "secret"}, {"--web-ui", "--auth-token-file", "secret", "--no-token"},
		{"--web-ui", "--auth-token", ""}, {"--web-ui", "--auth-token", "secret", "--auth-token-file", "other"},
		{"--listen", ""}, {"--listen", "127.0.0.1:65536"}, {"--listen", "server:9000"}, {"--log-level", "verbose"},
		{"--endpoint", "/host.sock", "--conversation", "abc", "--workspace", "main"},
		{"--endpoint", "/host.sock", "--", "--model", "test"},
		{"--", "--store=/tmp/unowned"}, {"--", "--cwd", "/elsewhere"},
	} {
		full := append([]string{"perch"}, args...)
		bridgeArgs, zotArgs := splitArgs(full)
		called := false
		cmd := command(zotArgs, func(context.Context, config) error { called = true; return nil })
		cmd.Writer = io.Discard
		cmd.ErrWriter = io.Discard
		if err := cmd.Run(context.Background(), bridgeArgs); err == nil || called {
			t.Errorf("accepted invalid args: %v", args)
		}
	}
}
func TestExternalCommandParsing(t *testing.T) {
	var got config
	cmd := command(nil, func(_ context.Context, c config) error { got = c; return nil })
	if err := cmd.Run(context.Background(), []string{"perch", "--endpoint", "/host.sock", "--conversation", "existing", "--endpoint-token-file", "/token", "--endpoint-tls-ca", "/ca.pem"}); err != nil {
		t.Fatal(err)
	}
	if got.endpoint != "/host.sock" || got.conversation != "existing" || got.tokenFile != "/token" || got.tlsCA != "/ca.pem" {
		t.Fatalf("parsed: %+v", got)
	}
}

func TestSettingsListenAddress(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	fresh, err := loadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]json.RawMessage
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved) != 2 || saved["listen"] == nil || saved["token"] == nil || fresh.Token == nil || fresh.Listen == "" {
		t.Fatal("new settings did not save a listen address and token")
	}
	reloaded, err := loadSettings(path)
	if err != nil || !reflect.DeepEqual(reloaded, fresh) {
		t.Fatal("saved settings did not preserve the address and token")
	}
	if err := os.WriteFile(path, []byte(`{"host":"::1","port":8765,"token":"old-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	old, err := loadSettings(path)
	if err != nil || old.Listen != "[::1]:8765" || old.Token == nil || *old.Token != "old-token" {
		t.Fatal("old settings did not preserve the address and token")
	}
}

func TestSettingsDirectoryAfterRename(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "zot-ahp", "settings.json")
	current := filepath.Join(dir, "perch", "settings.json")
	for _, path := range []string{legacy, current} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := existingSettingsPath(dir); err != nil || got != path {
			t.Fatalf("got %q, want %q: %v", got, path, err)
		}
	}
	t.Setenv("ZOT_AHP_DIR", filepath.Dir(legacy))
	t.Setenv("PERCH_DIR", filepath.Dir(current))
	if got, err := settingsPath(); err != nil || got != current {
		t.Fatalf("PERCH_DIR did not override ZOT_AHP_DIR: %q, %v", got, err)
	}
}

func TestHelpAndVersionDoNotStartHost(t *testing.T) {
	for _, arg := range []string{"--help", "--version"} {
		called := false
		cmd := command(nil, func(context.Context, config) error { called = true; return nil })
		cmd.Writer = io.Discard
		if err := cmd.Run(context.Background(), []string{"perch", arg}); err != nil || called {
			t.Fatalf("%s: started=%v err=%v", arg, called, err)
		}
	}
}
func TestEndpointTokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	for _, contents := range []string{"", "secret admin", "one\ntwo"} {
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readEndpointToken(path); err == nil {
			t.Fatalf("accepted %q", contents)
		}
	}
	if err := os.WriteFile(path, []byte("one-secret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if token, err := readEndpointToken(path); err != nil || token != "one-secret-token" {
		t.Fatalf("token: %q %v", token, err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readEndpointToken(path); err == nil {
		t.Fatal("world-readable token accepted")
	}
}
