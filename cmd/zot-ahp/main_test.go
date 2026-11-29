package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCommandParsing(t *testing.T) {
	args, forwarded := splitArgs([]string{"zot-ahp", "--cwd", "/project", "--port", "1234", "--no-token", "--", "--provider", "openai", "--model", "gpt-4o-mini"})
	var got config
	cmd := command(forwarded, func(_ context.Context, c config) error { got = c; return nil })
	if err := cmd.Run(context.Background(), args); err != nil {
		t.Fatal(err)
	}
	if got.cwd != "/project" || got.port != 1234 || !got.noToken || !reflect.DeepEqual(got.zotArgs, forwarded) {
		t.Fatalf("parsed: %+v", got)
	}
	for _, args := range [][]string{
		{"--unknown"}, {"positional"}, {"--port", "-1"}, {"--port", "65536"},
		{"--conversation", "abc"}, {"--workspace", "main"}, {"--endpoint-token-file", "secret"},
		{"--endpoint", "/host.sock", "--conversation", "abc", "--workspace", "main"},
		{"--endpoint", "/host.sock", "--", "--model", "test"},
		{"--", "--store=/tmp/unowned"}, {"--", "--cwd", "/elsewhere"},
	} {
		full := append([]string{"zot-ahp"}, args...)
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
	if err := cmd.Run(context.Background(), []string{"zot-ahp", "--endpoint", "/host.sock", "--conversation", "existing", "--endpoint-token-file", "/token", "--endpoint-tls-ca", "/ca.pem"}); err != nil {
		t.Fatal(err)
	}
	if got.endpoint != "/host.sock" || got.conversation != "existing" || got.tokenFile != "/token" || got.tlsCA != "/ca.pem" {
		t.Fatalf("parsed: %+v", got)
	}
}
func TestHelpAndVersionDoNotStartHost(t *testing.T) {
	for _, arg := range []string{"--help", "--version"} {
		called := false
		cmd := command(nil, func(context.Context, config) error { called = true; return nil })
		cmd.Writer = io.Discard
		if err := cmd.Run(context.Background(), []string{"zot-ahp", arg}); err != nil || called {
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
