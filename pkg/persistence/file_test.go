//go:build unix

package persistence

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/config"
	"github.com/dariopb/perch/pkg/model"
	"go.yaml.in/yaml/v3"
)

var ctx = context.Background()

func newFile(t *testing.T, path string, opts config.Options) *File {
	t.Helper()
	f, err := New(path, opts)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	must(t, err)
	return b
}
func document(t *testing.T, path string) map[string]any {
	t.Helper()
	var d map[string]any
	must(t, yaml.Unmarshal(readFile(t, path), &d))
	return d
}
func firstHost(t *testing.T, f *File) model.Host {
	t.Helper()
	hosts, err := f.Registry().List(ctx)
	must(t, err)
	if len(hosts) != 1 {
		t.Fatalf("got %d hosts", len(hosts))
	}
	return hosts[0]
}
func configHost() config.Host {
	return config.Host{ID: "one", Label: "Original", Endpoint: "wss://example.test/agent"}
}
func initialOptions() config.Options {
	o := config.Defaults()
	o.Hosts = []config.Host{configHost()}
	return o
}
func load(t *testing.T, path string) config.Options {
	t.Helper()
	o, err := config.Load(path, nil, nil)
	must(t, err)
	return o
}

func TestNewDetachedAndLazy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	enabled := false
	o := initialOptions()
	o.Hosts[0].Enabled = &enabled
	o.Hosts[0].Token = "original-secret"
	o.Settings.Theme = "dark"
	f := newFile(t, path, o)
	o.Hosts[0].Label = "mutated"
	o.Hosts[0].Token = "mutated-secret"
	enabled = true
	o.Settings.Theme = "light"
	h := firstHost(t, f)
	if h.Label != "Original" || h.Enabled || !h.HasCredential {
		t.Fatalf("state aliased: %+v", h)
	}
	secret, err := f.Secrets().Get(ctx, "one")
	must(t, err)
	if secret != "original-secret" {
		t.Fatal("secret aliased")
	}
	entries, err := os.ReadDir(dir)
	must(t, err)
	if len(entries) != 0 {
		t.Fatal("constructor wrote files")
	}
	must(t, f.Save(ctx))
	got := load(t, path)
	if got.Hosts[0].Enabled == nil || *got.Hosts[0].Enabled || got.Hosts[0].Token != secret || got.Settings.Theme != "dark" {
		t.Fatal("initial state not saved")
	}
	for _, v := range []any{f, f.Registry(), f.Secrets(), got} {
		b, err := json.Marshal(v)
		must(t, err)
		if bytes.Contains(b, []byte(secret)) {
			t.Fatal("secret leaked in JSON")
		}
	}
}

func TestYAMLCompleteEffectiveConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	auth := filepath.Join(dir, "http-token")
	must(t, os.WriteFile(auth, []byte("http-auth-secret"), 0600))
	o := initialOptions()
	o.Listen = "127.0.0.1:9988"
	o.BasePath = "/client"
	o.AuthTokenFile = auth
	o.HTTPToken = "http-auth-secret"
	o.AllowInsecureUpstream = true
	o.AllowInsecureListen = true
	o.AllowUnauthenticated = true
	o.DialTimeout = 1500 * time.Millisecond
	o.RequestTimeout = 47 * time.Second
	o.ShutdownTimeout = 9 * time.Second
	o.LogLevel = "debug"
	o.LogFormat = "text"
	o.TraceExporter = "otlp"
	o.TraceSampleRatio = .25
	o.OTelEndpoint = "http://127.0.0.1:4318/v1/traces"
	o.Settings.Theme = "light"
	o.Hosts[0].Token = "upstream-secret"
	enabled := false
	o.Hosts[0].Enabled = &enabled
	f := newFile(t, path, o)
	must(t, f.Save(ctx))
	raw := readFile(t, path)
	if bytes.Contains(raw, []byte("http-auth-secret")) || bytes.Contains(raw, []byte("httpToken")) || bytes.Contains(raw, []byte("configPath")) || bytes.Contains(raw, []byte("<?xml")) {
		t.Fatal("unexpected serialized data")
	}
	d := document(t, path)
	if d["dialTimeout"] != "1.5s" || d["requestTimeout"] != "47s" || d["shutdownTimeout"] != "9s" {
		t.Fatal("durations are not human strings")
	}
	got := load(t, path)
	// Load records its source, which is intentionally not serialized.
	got.ConfigPath = o.ConfigPath
	if !reflect.DeepEqual(got, o) {
		t.Fatal("effective startup configuration did not round trip")
	}
	must(t, f.PutSettings(ctx, model.Settings{Theme: "dark"}))
	h := firstHost(t, f)
	h.Label = "changed"
	must(t, f.Registry().SaveHost(ctx, h, "replacement"))
	got = load(t, path)
	got.ConfigPath = o.ConfigPath
	o.Settings.Theme = "dark"
	o.Hosts[0].Label = "changed"
	o.Hosts[0].Token = "replacement"
	if !reflect.DeepEqual(got, o) {
		t.Fatal("host/settings edit changed startup options")
	}
	info, err := os.Stat(path)
	must(t, err)
	if info.Mode().Perm() != 0600 {
		t.Fatalf("permissions: %v", info.Mode())
	}
}

func TestCredentialSourcesAndRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	tokenFile := filepath.Join(dir, "token")
	must(t, os.WriteFile(tokenFile, []byte("file-secret\n"), 0600))
	o := initialOptions()
	o.Hosts[0].TokenFile = tokenFile
	o.Hosts[0].Token = "file-secret"
	f := newFile(t, path, o)
	must(t, f.Save(ctx))
	assertSource := func(wantFile, wantToken string) {
		t.Helper()
		d := document(t, path)
		h := d["hosts"].([]any)[0].(map[string]any)
		if h["tokenFile"] != nil && h["tokenFile"] != wantFile {
			t.Fatal("unexpected token file")
		}
		if wantFile != "" && h["tokenFile"] != wantFile {
			t.Fatal("lost token file")
		}
		if wantFile == "" && h["tokenFile"] != nil {
			t.Fatal("stale token file")
		}
		if wantToken != "" && h["token"] != wantToken {
			t.Fatal("missing inline token")
		}
		if wantToken == "" && h["token"] != nil {
			t.Fatal("unexpected inline token")
		}
	}
	assertSource(tokenFile, "")
	h := firstHost(t, f)
	h.Label = "metadata"
	h.Status = "connected"
	h.Protocol = "transient"
	h.Generation = 33
	h.ErrorCode = "secret-error"
	must(t, f.Registry().SaveHost(ctx, h, "file-secret"))
	assertSource(tokenFile, "")
	must(t, f.Registry().Put(ctx, h))
	assertSource(tokenFile, "")
	must(t, f.Secrets().Set(ctx, h.ID, "file-secret"))
	assertSource(tokenFile, "")
	for _, key := range []string{"status:", "hasCredential:", "generation:", "protocol:", "errorCode:"} {
		if bytes.Contains(readFile(t, path), []byte(key)) {
			t.Fatalf("persisted transient %s", key)
		}
	}
	must(t, f.Registry().SaveHost(ctx, h, "inline-secret"))
	assertSource("", "inline-secret")
	// No reload of the obsolete token file may occur after replacement.
	must(t, os.Remove(tokenFile))
	f = newFile(t, path, load(t, path))
	secret, err := f.Secrets().Get(ctx, "one")
	must(t, err)
	if secret != "inline-secret" {
		t.Fatal("replacement lost on restart")
	}
	must(t, f.Registry().SaveHost(ctx, firstHost(t, f), ""))
	assertSource("", "")
	f = newFile(t, path, load(t, path))
	if firstHost(t, f).HasCredential {
		t.Fatal("credential resurrected")
	}
	must(t, f.Secrets().Set(ctx, "one", "again"))
	must(t, f.Registry().RemoveHost(ctx, "one"))
	f = newFile(t, path, load(t, path))
	hosts, err := f.Registry().List(ctx)
	must(t, err)
	secret, err = f.Secrets().Get(ctx, "one")
	must(t, err)
	if len(hosts) != 0 || secret != "" {
		t.Fatal("delete did not survive restart")
	}
}

func TestConcurrentTransactionsNoLostUpdates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	f := newFile(t, path, config.Defaults())
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n+1)
	wg.Add(n + 1)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			h := model.Host{ID: fmt.Sprintf("host-%02d", i), Endpoint: "wss://example.test", Enabled: i%2 == 0}
			errs <- f.Registry().SaveHost(ctx, h, fmt.Sprintf("secret-%d", i))
		}(i)
	}
	go func() { defer wg.Done(); errs <- f.PutSettings(ctx, model.Settings{Theme: "dark"}) }()
	wg.Wait()
	close(errs)
	for err := range errs {
		must(t, err)
	}
	o := load(t, path)
	if len(o.Hosts) != n || o.Settings.Theme != "dark" {
		t.Fatal("lost update")
	}
	for i, h := range o.Hosts {
		if h.Token != fmt.Sprintf("secret-%d", i) || h.Enabled == nil || *h.Enabled != (i%2 == 0) {
			t.Fatal("host/secret mismatch")
		}
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	must(t, err)
	if len(entries) != 1 || entries[0].Name() != "config.yaml" {
		t.Fatal("temporary/sidecar files left behind")
	}
}

func TestWriteFailureDoesNotPublish(t *testing.T) {
	// The missing parent permits a fingerprint but fails at disk write time.
	path := filepath.Join(t.TempDir(), "missing", "config.yaml")
	o := initialOptions()
	o.Hosts[0].Token = "old-secret"
	f := newFile(t, path, o)
	before := firstHost(t, f)
	next := before
	next.Label = "new-label"
	err := f.Registry().SaveHost(ctx, next, "new-secret")
	assertFailure(t, err)
	if firstHost(t, f) != before {
		t.Fatal("host published before disk commit")
	}
	secret, err := f.Secrets().Get(ctx, "one")
	must(t, err)
	if secret != "old-secret" {
		t.Fatal("secret published before disk commit")
	}
	assertFailure(t, f.PutSettings(ctx, model.Settings{Theme: "dark"}))
	s, err := f.GetSettings(ctx)
	must(t, err)
	if s.Theme != "system" {
		t.Fatal("settings published before disk commit")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("unexpected file after failure")
	}
}

func assertFailure(t *testing.T, err error) {
	t.Helper()
	if err == nil || model.ErrorCode(err) != "persistence_failed" || err.Error() != "Could not save configuration" {
		t.Fatalf("unsafe or unexpected persistence error: %v", err)
	}
}

func TestExternalChangesFailClosed(t *testing.T) {
	for _, change := range []string{"corrupt", "delete", "replace", "chmod", "symlink"} {
		t.Run(change, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			f := newFile(t, path, initialOptions())
			must(t, f.Save(ctx))
			switch change {
			case "corrupt":
				must(t, os.WriteFile(path, []byte("not: [valid YAML secret-material"), 0600))
			case "delete":
				must(t, os.Remove(path))
			case "replace":
				b := readFile(t, path)
				must(t, os.Remove(path))
				must(t, os.WriteFile(path, b, 0600))
			case "chmod":
				must(t, os.Chmod(path, 0644))
			case "symlink":
				target := filepath.Join(dir, "target")
				must(t, os.WriteFile(target, []byte("do not overwrite"), 0600))
				must(t, os.Remove(path))
				must(t, os.Symlink(target, path))
			}
			before, _ := os.ReadFile(path)
			assertFailure(t, f.PutSettings(ctx, model.Settings{Theme: "dark"}))
			after, _ := os.ReadFile(path)
			if !bytes.Equal(before, after) {
				t.Fatal("external contents overwritten")
			}
			s, err := f.GetSettings(ctx)
			must(t, err)
			if s.Theme != "system" {
				t.Fatal("failed change published")
			}
		})
	}
}

func TestIndependentFilesConflict(t *testing.T) {
	for _, exists := range []bool{false, true} {
		t.Run(fmt.Sprint(exists), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			o := config.Defaults()
			if exists {
				must(t, newFile(t, path, o).Save(ctx))
			}
			a := newFile(t, path, o)
			b := newFile(t, path, o)
			must(t, a.PutSettings(ctx, model.Settings{Theme: "dark"}))
			before := readFile(t, path)
			assertFailure(t, b.PutSettings(ctx, model.Settings{Theme: "light"}))
			if !bytes.Equal(before, readFile(t, path)) {
				t.Fatal("stale instance overwrote file")
			}
		})
	}
}

func TestPermissionsAndPaths(t *testing.T) {
	for _, mode := range []os.FileMode{0000, 0200, 0644, 0640, 0660, 0700, 0600, 0400} {
		t.Run(mode.String(), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			must(t, os.WriteFile(path, []byte("{}"), 0600))
			must(t, os.Chmod(path, mode))
			_, err := New(path, config.Defaults())
			if mode == 0600 || mode == 0400 {
				must(t, err)
			} else {
				assertFailure(t, err)
			}
		})
	}
	for _, path := range []string{"", "config.yaml", "./config.yaml"} {
		_, err := New(path, config.Defaults())
		assertFailure(t, err)
	}
	dir := t.TempDir()
	_, err := New(dir, config.Defaults())
	assertFailure(t, err)
	path := filepath.Join(dir, "link")
	target := filepath.Join(dir, "target")
	must(t, os.WriteFile(target, []byte("{}"), 0600))
	must(t, os.Symlink(target, path))
	_, err = New(path, config.Defaults())
	assertFailure(t, err)
}

func TestConstructorDoesNotDecodeOrReloadTokens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	must(t, os.WriteFile(path, []byte("not even valid: [yaml"), 0600))
	o := initialOptions()
	o.Hosts[0].TokenFile = "/does/not/exist"
	o.Hosts[0].Token = "already-loaded"
	f := newFile(t, path, o)
	must(t, f.Save(ctx))
	if !strings.Contains(string(readFile(t, path)), "tokenFile:") {
		t.Fatal("original reference lost")
	}
}

func TestValidationCancellationAndSafeMarshalErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	f := newFile(t, path, config.Defaults())
	must(t, f.Save(ctx))
	before := readFile(t, path)
	for _, theme := range []string{"auto", "DARK", "secret-theme"} {
		if err := f.PutSettings(ctx, model.Settings{Theme: theme}); model.ErrorCode(err) != "invalid_request" {
			t.Fatal("accepted invalid settings")
		}
	}
	if err := f.Registry().SaveHost(ctx, model.Host{ID: "../bad", Endpoint: "wss://example.test"}, "secret"); model.ErrorCode(err) != "invalid_request" {
		t.Fatal("accepted invalid ID")
	}
	if err := f.Secrets().Set(ctx, "unknown", "secret"); model.ErrorCode(err) != "not_found" {
		t.Fatal("accepted orphan secret")
	}
	if err := f.Registry().SaveHost(ctx, model.Host{ID: "ok", Endpoint: "wss://example.test?token=secret"}, "secret"); model.ErrorCode(err) != "invalid_request" {
		t.Fatal("accepted URL credential")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := f.Save(canceled); err != context.Canceled {
		t.Fatalf("context error: %v", err)
	}
	if !bytes.Equal(before, readFile(t, path)) {
		t.Fatal("rejected operation wrote file")
	}
	// JSON marshal errors can include values. The persistence boundary must
	// never forward their text or the serialization of hosts/credentials.
	f.initial.TraceSampleRatio = math.NaN()
	assertFailure(t, f.PutSettings(ctx, model.Settings{Theme: "dark"}))
	if !bytes.Equal(before, readFile(t, path)) {
		t.Fatal("marshal failure changed file")
	}
	s, err := f.GetSettings(ctx)
	must(t, err)
	if s.Theme != "system" {
		t.Fatal("marshal failure published")
	}
}
