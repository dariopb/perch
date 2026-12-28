package main

import (
	"context"
	"errors"
	"io"

	"github.com/dariopb/perch/pkg/config"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// Providers are injected, never installed as globals. Exporters are constructed
// only after explicit opt-in; 'none' does not even read exporter settings.
func newTelemetry(ctx context.Context, o config.Options, w io.Writer) (trace.TracerProvider, func(context.Context) error, error) {
	if o.TraceExporter == "none" {
		return noop.NewTracerProvider(), func(context.Context) error { return nil }, nil
	}
	var exporter sdktrace.SpanExporter
	var err error
	switch o.TraceExporter {
	case "stdout":
		exporter, err = stdouttrace.New(stdouttrace.WithWriter(w))
	case "otlp":
		if err := validateExporterEnvironment(); err != nil {
			return nil, nil, err
		}
		var opts []otlptracehttp.Option
		if o.OTelEndpoint != "" {
			opts = append(opts, otlptracehttp.WithEndpointURL(o.OTelEndpoint))
		}
		exporter, err = otlptracehttp.New(ctx, opts...)
	default:
		return nil, nil, safeError("perch-client: invalid trace exporter")
	}
	if err != nil {
		return nil, nil, safeError("perch-client: telemetry setup failed")
	}
	res, err := resource.New(ctx, resource.WithFromEnv(), resource.WithTelemetrySDK())
	if err != nil {
		shutdown, cancel := context.WithTimeout(context.Background(), o.ShutdownTimeout)
		defer cancel()
		_ = exporter.Shutdown(shutdown)
		return nil, nil, safeError("perch-client: invalid telemetry resource configuration")
	}
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(o.TraceSampleRatio))),
		sdktrace.WithBatcher(redactedExporter{exporter}),
	)
	return provider, provider.Shutdown, nil
}

// The SDK can send asynchronous errors to its global error handler. Strip raw
// exporter errors before that boundary, without changing the global handler.
type redactedExporter struct{ sdktrace.SpanExporter }

func (e redactedExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if err := e.SpanExporter.ExportSpans(ctx, spans); err != nil {
		return errors.New("trace export failed")
	}
	return nil
}
func (e redactedExporter) Shutdown(ctx context.Context) error {
	if err := e.SpanExporter.Shutdown(ctx); err != nil {
		return errors.New("trace exporter shutdown failed")
	}
	return nil
}
