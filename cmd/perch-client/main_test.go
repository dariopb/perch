package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/config"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func TestHelpAndVersion(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"client", "--help"}, "serve"},
		{[]string{"client", "serve", "--help"}, "--host-token-file"},
		{[]string{"client", "--version"}, version},
	} {
		var out, stderr bytes.Buffer
		run := func(context.Context, config.Options, io.Writer, io.Writer) error {
			t.Fatal("help/version must not start listener")
			return nil
		}
		cmd := newCommand(&out, &stderr, nil, run)
		if err := cmd.Run(context.Background(), tc.args); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), tc.want) {
			t.Fatalf("missing %q in %s", tc.want, out.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("unexpected stderr: %s", stderr.String())
		}
	}
}

func TestFlagEnvironmentConfigPrecedence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"listen":"127.0.0.1:8091","requestTimeout":"12s","logFormat":"text","hosts":[{"id":"file","endpoint":"wss://example.invalid"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	envs := map[string]string{
		"AHP_CLIENT_CONFIG": path, "AHP_CLIENT_LISTEN": "127.0.0.1:8092",
		"AHP_CLIENT_REQUEST_TIMEOUT": "13s", "AHP_CLIENT_HOST": `["env=wss://example.invalid"]`,
	}
	env := func(k string) (string, bool) { v, ok := envs[k]; return v, ok }
	var got config.Options
	cmd := newCommand(io.Discard, io.Discard, env, func(_ context.Context, o config.Options, _, _ io.Writer) error { got = o; return nil })
	err := cmd.Run(context.Background(), []string{"client", "serve", "--listen", "127.0.0.1:8093", "--request-timeout", "14s", "--host", "flag=wss://example.invalid/path?a=1,b=2", "--trace-sample-ratio", "0.25"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Listen != "127.0.0.1:8093" || got.RequestTimeout != 14*time.Second || got.LogFormat != "text" || got.DialTimeout != 10*time.Second || got.TraceSampleRatio != 0.25 {
		t.Fatalf("unexpected precedence: %#v", got)
	}
	if len(got.Hosts) != 1 || got.Hosts[0].ID != "flag" || !strings.Contains(got.Hosts[0].Endpoint, "a=1,b=2") {
		t.Fatalf("repeatable flag split or merge: %#v", got.Hosts)
	}
}

func TestCLIRejectsUnsafeArgumentsWithoutLeaking(t *testing.T) {
	secret := "SENTINEL-PRIVATE-CREDENTIAL"
	cases := [][]string{
		{"--host", "bad=wss://user:" + secret + "@example.invalid"},
		{"--host", "bad=wss://example.invalid?tkn=" + secret},
		{"--host", "same=wss://a.invalid", "--host", "same=wss://b.invalid"},
		{"--host", secret + "=not-a-url"},
		{"--listen", "0.0.0.0:8080", "--allow-unauthenticated"},
		{"--listen", "0.0.0.0:8080", "--auth-token", secret},
		{"--auth-token", secret, "--auth-token-file", "unused-path"},
		{"--auth-token", secret + "\nextra"},
		{"--auth-token", ""},
		{"--state-dir", secret},
		{"--request-timeout", secret},
		{"--unexpected-" + secret},
		{secret},
	}
	for _, args := range cases {
		var out, stderr bytes.Buffer
		cmd := newCommand(&out, &stderr, nil, func(context.Context, config.Options, io.Writer, io.Writer) error {
			t.Fatal("unsafe arguments started server")
			return nil
		})
		err := cmd.Run(context.Background(), append([]string{"client", "serve"}, args...))
		if err == nil {
			t.Fatalf("accepted %v", args)
		}
		if strings.Contains(out.String()+stderr.String()+publicError(err), secret) {
			t.Fatal("secret leaked")
		}
	}
	if strings.Contains(publicError(errors.New(secret)), secret) {
		t.Fatal("raw error leaked")
	}
}

func TestTelemetryIsInjectedAndDisabledByDefault(t *testing.T) {
	before := otel.GetTracerProvider()
	o := config.Defaults()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	tp, shutdown, err := newTelemetry(context.Background(), o, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	_, span := tp.Tracer("test").Start(context.Background(), "disabled")
	if span.IsRecording() {
		t.Fatal("none exporter records traces")
	}
	span.End()
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if otel.GetTracerProvider() != before {
		t.Fatal("global provider changed")
	}
	o.TraceExporter = "stdout"
	var out bytes.Buffer
	tp, shutdown, err = newTelemetry(context.Background(), o, &out)
	if err != nil {
		t.Fatal(err)
	}
	_, span = tp.Tracer("test").Start(context.Background(), "test-span")
	span.End()
	deadline, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := shutdown(deadline); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "test-span") {
		t.Fatal("stdout exporter did not flush")
	}
	if otel.GetTracerProvider() != before {
		t.Fatal("global provider changed")
	}
}

type failingExporter struct{}

func (failingExporter) ExportSpans(context.Context, []sdktrace.ReadOnlySpan) error {
	return errors.New("SENTINEL")
}
func (failingExporter) Shutdown(context.Context) error { return errors.New("SENTINEL") }
func TestExporterErrorsAreRedacted(t *testing.T) {
	e := redactedExporter{failingExporter{}}
	if err := e.ExportSpans(context.Background(), nil); err == nil || strings.Contains(err.Error(), "SENTINEL") {
		t.Fatal("export error not sanitized")
	}
	if err := e.Shutdown(context.Background()); err == nil || strings.Contains(err.Error(), "SENTINEL") {
		t.Fatal("shutdown error not sanitized")
	}
}

func TestServeGracefulShutdownWithoutHosts(t *testing.T) {
	// Never contact an AHP host: start only our own loopback HTTP listener.
	o := config.Defaults()
	o.Listen = "127.0.0.1:0"
	o.ShutdownTimeout = time.Second
	ctx, cancel := context.WithCancel(context.Background())
	output := &notifyWriter{started: make(chan struct{}, 1)}
	done := make(chan error, 1)
	go func() { done <- serve(ctx, o, output, io.Discard) }()
	select {
	case <-output.started:
		cancel()
	case err := <-done:
		cancel()
		t.Fatalf("serve exited early: %v", err)
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("server did not start")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server failed to stop")
	}
}

type notifyWriter struct{ started chan struct{} }

func (w *notifyWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("HTTP server started")) {
		select {
		case w.started <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}
