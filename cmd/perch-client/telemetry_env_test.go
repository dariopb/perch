package main

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/dariopb/perch/pkg/config"
)

func TestMalformedExporterEnvironmentRejectedBeforeSDK(t *testing.T) {
	for _, tc := range []struct{ key, value string }{
		{"OTEL_EXPORTER_OTLP_ENDPOINT", "https://user:SENTINEL@collector.invalid"},
		{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "https://collector.invalid/%SENTINEL"},
		{"OTEL_EXPORTER_OTLP_HEADERS", "SENTINEL"},
		{"OTEL_EXPORTER_OTLP_HEADERS", "Authorization=%SENTINEL"},
		{"OTEL_EXPORTER_OTLP_HEADERS", "SENTINEL()=value"},
		{"OTEL_EXPORTER_OTLP_HEADERS", "Authorization=value%0aSENTINEL"},
		{"OTEL_EXPORTER_OTLP_TIMEOUT", "SENTINEL"},
		{"OTEL_EXPORTER_OTLP_CERTIFICATE", "/missing/SENTINEL"},
		{"OTEL_EXPORTER_OTLP_CLIENT_KEY", "/missing/SENTINEL"},
	} {
		t.Run(tc.key+tc.value, func(t *testing.T) {
			t.Setenv(tc.key, tc.value)
			o := config.Defaults()
			o.TraceExporter = "otlp"
			_, _, err := newTelemetry(context.Background(), o, io.Discard)
			if err == nil || strings.Contains(err.Error(), "SENTINEL") {
				t.Fatal("malformed exporter environment accepted or exposed")
			}
			o.TraceExporter = "none"
			_, shutdown, err := newTelemetry(context.Background(), o, io.Discard)
			if err != nil {
				t.Fatal("disabled exporter read exporter environment")
			}
			_ = shutdown(context.Background())
		})
	}
}

func TestValidExporterEnvironment(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "https://collector.invalid")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=Bearer%20private, X-Project=example")
	t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "5000")
	if err := validateExporterEnvironment(); err != nil {
		t.Fatal(err)
	}
	// Only environment validation is tested; no exporter is connected.
}
