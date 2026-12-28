// Package observability supplies content-free instrumentation without globals.
package observability

import (
	"context"
	"io"
	"log/slog"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

type Observer struct {
	Logger *slog.Logger
	Tracer trace.Tracer
}

func New(logger *slog.Logger, tp trace.TracerProvider) Observer {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if tp == nil {
		tp = noop.NewTracerProvider()
	}
	return Observer{logger, tp.Tracer("github.com/dariopb/perch")}
}

// Event's values must be identifiers/categories, never arbitrary upstream errors.
func (o Observer) Event(ctx context.Context, name string, attrs ...any) {
	sc := trace.SpanContextFromContext(ctx)
	if sc.IsValid() {
		attrs = append(attrs, "trace_id", sc.TraceID().String(), "span_id", sc.SpanID().String())
	}
	o.Logger.InfoContext(ctx, name, attrs...)
}

func (o Observer) Start(ctx context.Context, name string, host string) (context.Context, trace.Span) {
	return o.Tracer.Start(ctx, name, trace.WithAttributes(attribute.String("host.id", host)))
}
