package observability

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestInjectedTelemetryAndNoGlobals(t *testing.T) {
	global := otel.GetTracerProvider()
	var logs bytes.Buffer
	exporter := tracetest.NewInMemoryExporter()
	tp := trace.NewTracerProvider(trace.WithSyncer(exporter))
	defer tp.Shutdown(context.Background())
	o := New(slog.New(slog.NewJSONHandler(&logs, nil)), tp)
	ctx, span := o.Start(context.Background(), "host.connect", "host-a")
	o.Event(ctx, "connection.added", "host_id", "host-a", "status", "connected")
	span.End()
	spans := exporter.GetSpans()
	if len(spans) != 1 || spans[0].Name != "host.connect" {
		t.Fatal("missing injected span")
	}
	if !strings.Contains(logs.String(), spans[0].SpanContext.TraceID().String()) || !strings.Contains(logs.String(), "connection.added") {
		t.Fatal("structured transition lacks trace correlation")
	}
	if otel.GetTracerProvider() != global {
		t.Fatal("library changed global tracer")
	}
	noop := New(nil, nil)
	ctx, noSpan := noop.Start(context.Background(), "quiet", "")
	noop.Event(ctx, "quiet")
	noSpan.End()
}
