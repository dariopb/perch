package httpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/events"
	"github.com/dariopb/perch/pkg/model"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Models a bandwidth-limited connection without sleeping for the transfer.
type pacedStreamWriter struct {
	*httptest.ResponseRecorder
	elapsed, deadline time.Duration
	maxWrite          int
}

func (w *pacedStreamWriter) SetWriteDeadline(deadline time.Time) error {
	if deadline.IsZero() {
		w.deadline = 0
	} else {
		w.deadline = w.elapsed + time.Until(deadline)
	}
	return nil
}
func (w *pacedStreamWriter) Write(p []byte) (int, error) {
	transfer := time.Duration(len(p)) * time.Second / (256 << 10)
	if w.deadline != 0 && w.elapsed+transfer >= w.deadline {
		return 0, os.ErrDeadlineExceeded
	}
	w.elapsed += transfer
	if len(p) > w.maxWrite {
		w.maxWrite = len(p)
	}
	return w.ResponseRecorder.Write(p)
}

func TestSSELargeFrameUsesProgressDeadline(t *testing.T) {
	f := newFake()
	defer f.hub.Close()
	label := strings.Repeat("x", 4<<20)
	f.initial = []events.Event{{Kind: "host.updated", HostID: "h", Data: jsonBytes(model.Host{ID: "h", Label: label})}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e := mountTest(t, f, Options{Token: "HTTP_SECRET"})
	r := httptest.NewRequest("GET", "http://localhost/mount/api/v1/events", nil).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer HTTP_SECRET")
	w := &pacedStreamWriter{ResponseRecorder: httptest.NewRecorder()}
	// Stop after the complete initial reset; no background reader is needed.
	wrapped := &cancelAfterFrameWriter{pacedStreamWriter: w, cancel: cancel}
	e.ServeHTTP(wrapped, r)
	if w.elapsed <= 10*time.Second {
		t.Fatal("fixture did not exceed the old frame deadline")
	}
	if w.maxWrite > 64<<10 {
		t.Fatalf("unbounded write: %d bytes", w.maxWrite)
	}
	if w.deadline != 0 {
		t.Fatal("write deadline remained armed between frames")
	}
	body := w.Body.String()
	start := strings.Index(body, "data: ")
	if start < 0 {
		t.Fatal("missing reset data")
	}
	line, _, _ := strings.Cut(body[start+len("data: "):], "\n")
	var initial []events.Event
	if err := json.Unmarshal([]byte(line), &initial); err != nil || len(initial) != 1 {
		t.Fatalf("incomplete SSE frame: %v", err)
	}
	var host model.Host
	if err := json.Unmarshal(initial[0].Data, &host); err != nil || host.Label != label {
		t.Fatal("large payload was changed or truncated")
	}
}

type cancelAfterFrameWriter struct {
	*pacedStreamWriter
	cancel context.CancelFunc
}

func (w *cancelAfterFrameWriter) Write(p []byte) (int, error) {
	n, err := w.pacedStreamWriter.Write(p)
	if bytes.HasSuffix(p, []byte("\n\n")) && bytes.Contains(w.Body.Bytes(), []byte("event: reset\n")) {
		w.cancel()
	}
	return n, err
}

func TestSSEIdleHeartbeatOutlivesWriteDeadline(t *testing.T) {
	f := newFake()
	defer f.hub.Close()
	e := mountTest(t, f, Options{Token: "HTTP_SECRET", Heartbeat: 11 * time.Second})
	server := httptest.NewUnstartedServer(e)
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/mount/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer HTTP_SECRET")
	response, err := server.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("idle stream closed before its heartbeat: %v", err)
		}
		if line == ": heartbeat\n" {
			return
		}
	}
}

type failingStreamWriter struct {
	*httptest.ResponseRecorder
	failAt string
	err    error
	writes int
}

func (w *failingStreamWriter) SetWriteDeadline(time.Time) error { return nil }
func (w *failingStreamWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.failAt == "write" && w.writes == 2 {
		return 0, w.err
	}
	return w.ResponseRecorder.Write(p)
}
func (w *failingStreamWriter) FlushError() error {
	if w.failAt == "flush" && w.writes == 2 {
		return w.err
	}
	w.ResponseRecorder.Flush()
	return nil
}

func TestSSEDisconnectDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, stage, reason string
		err                 error
	}{
		{"timeout", "write", "write_timeout", &net.OpError{Op: "write", Err: os.ErrDeadlineExceeded}},
		{"peer_reset", "flush", "peer_disconnected", syscall.ECONNRESET},
		{"unknown", "write", "write_failed", errors.New("PRIVATE_UPSTREAM_ERROR")},
		{"short_write", "write", "write_failed", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			f := newFake()
			defer f.hub.Close()
			e := mountTest(t, f, Options{Token: "HTTP_SECRET", Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
			r := httptest.NewRequest("GET", "http://localhost/mount/api/v1/events", nil)
			r.Header.Set("Authorization", "Bearer HTTP_SECRET")
			w := &failingStreamWriter{ResponseRecorder: httptest.NewRecorder(), failAt: tc.stage, err: tc.err}
			e.ServeHTTP(w, r)
			var sawFailure, sawClose bool
			dec := json.NewDecoder(strings.NewReader(logs.String()))
			for dec.More() {
				var record map[string]any
				if err := dec.Decode(&record); err != nil {
					t.Fatal(err)
				}
				switch record["msg"] {
				case "http.sse.write_failed":
					sawFailure = true
					if record["reason"] != tc.reason || record["stage"] != tc.stage || record["phase"] != "initial" || record["frame_kind"] != "reset" || record["write_deadline_set"] != true || record["frame_bytes"].(float64) == 0 {
						t.Fatalf("incorrect failure diagnostics: %v", record)
					}
				case "http.sse.closed":
					sawClose = true
					if record["reason"] != tc.reason || record["frames_sent"] != float64(1) {
						t.Fatalf("incorrect close diagnostics: %v", record)
					}
				}
			}
			if !sawFailure || !sawClose {
				t.Fatal("missing stream disconnect diagnostics")
			}
			for _, secret := range []string{"HTTP_SECRET", "PRIVATE_UPSTREAM_ERROR"} {
				if strings.Contains(logs.String(), secret) {
					t.Fatal("stream diagnostics leaked private data")
				}
			}
		})
	}
}

func TestHostDebugSummaryReasonAndTraceRedaction(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	defer tp.Shutdown(context.Background())
	f := newFake()
	defer f.hub.Close()
	f.err = model.Err("invalid_request", "Insecure remote upstream is disabled")
	e := mountTest(t, f, Options{Token: "HEADER_SECRET", Logger: logger, TracerProvider: tp})
	body := `{"id":"bridge","label":"LABEL_SECRET","endpoint":"ws://192.0.2.1:8765/PATH_SECRET?tkn=URL_SECRET&tenant=QUERY_SECRET","token":"BODY_SECRET","enabled":true}`
	res := request(e, "POST", "/mount/api/v1/hosts", body, map[string]string{"Authorization": "Bearer HEADER_SECRET"})
	if res.Code != 400 {
		t.Fatalf("expected validation rejection, got %d", res.Code)
	}
	var failure struct {
		Error struct{ Code, Reason, Message, RequestID string }
	}
	if err := json.Unmarshal(res.Body.Bytes(), &failure); err != nil {
		t.Fatal(err)
	}
	if failure.Error.Reason != "insecure_upstream_disabled" || !strings.Contains(failure.Error.Message, "--allow-insecure-upstream") || failure.Error.RequestID == "" {
		t.Fatalf("missing actionable error: %s", res.Body.String())
	}
	var events []string
	dec := json.NewDecoder(strings.NewReader(logs.String()))
	for dec.More() {
		var record map[string]any
		if err := dec.Decode(&record); err != nil {
			t.Fatal(err)
		}
		events = append(events, record["msg"].(string))
		if record["request_id"] != failure.Error.RequestID {
			t.Fatal("diagnostic is not correlated with the response")
		}
		if record["msg"] == "http.request.payload" {
			payload := record["payload"].(map[string]any)
			endpoint := payload["endpoint"].(map[string]any)
			if payload["id"] != "bridge" || payload["token"] != "[REDACTED]" || endpoint["host"] != "192.0.2.1" || endpoint["scheme"] != "ws" || endpoint["port"] != "8765" {
				t.Fatalf("missing useful redacted payload: %v", payload)
			}
		}
		if record["msg"] == "http.request" {
			if record["reason"] != "insecure_upstream_disabled" || record["stage"] != "host_validation" || record["duration_ms"] == nil {
				t.Fatalf("summary lacks failure reason/stage/duration: %v", record)
			}
		}
	}
	for _, expected := range []string{"http.request.received", "http.request.payload", "http.request.validated", "http.request.rejected", "http.request"} {
		if !strings.Contains(strings.Join(events, ","), expected) {
			t.Fatal("missing debug event", expected)
		}
	}
	spans := exporter.GetSpans()
	if len(spans) != 1 {
		t.Fatal("missing request span")
	}
	foundReason := false
	for _, a := range spans[0].Attributes {
		if a.Key == "error.reason" && a.Value.AsString() == "insecure_upstream_disabled" {
			foundReason = true
		}
	}
	if !foundReason {
		t.Fatal("span ended before recording validation reason")
	}
	wire, _ := json.Marshal(spans)
	for _, secret := range []string{"HEADER_SECRET", "LABEL_SECRET", "PATH_SECRET", "URL_SECRET", "QUERY_SECRET", "BODY_SECRET"} {
		if strings.Contains(logs.String()+res.Body.String()+string(wire), secret) {
			t.Fatal("secret/content leaked into diagnostics")
		}
	}
}

func TestDecodeFailureReasonsNeverEchoUntrustedInput(t *testing.T) {
	for _, tc := range []struct{ name, body, contentType, reason string }{
		{"wrong content type", `{"id":"bridge"}`, "text/plain", "content_type"},
		{"malformed", `{"token":"SECRET_VALUE","id":`, "application/json", "malformed_json"},
		{"unknown field", `{"id":"bridge","SECRET_FIELD":"SECRET_VALUE"}`, "application/json", "unknown_json_field"},
		{"wrong type", `{"id":{"secret":"SECRET_VALUE"}}`, "application/json", "json_type_mismatch"},
		{"array", `["SECRET_VALUE"]`, "application/json", "json_object_required"},
		{"trailing", `{"id":"bridge"} {"token":"SECRET_VALUE"}`, "application/json", "trailing_json"},
		{"missing id", `{"token":"SECRET_VALUE","endpoint":"wss://example.invalid"}`, "application/json", "invalid_host_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			f := newFake()
			defer f.hub.Close()
			e := mountTest(t, f, Options{Token: "HTTP_SECRET", Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
			res := request(e, "POST", "/mount/api/v1/hosts", tc.body, map[string]string{"Authorization": "Bearer HTTP_SECRET", "Content-Type": tc.contentType})
			if res.Code != 400 || !strings.Contains(res.Body.String(), `"reason":"`+tc.reason+`"`) {
				t.Fatalf("unexpected failure: %d %s", res.Code, res.Body.String())
			}
			if strings.Contains(logs.String()+res.Body.String(), "SECRET_") {
				t.Fatal("untrusted fields/content leaked")
			}
		})
	}
}

func TestInfoLogsFailureWithoutPayloadOrFakeTraceID(t *testing.T) {
	var logs bytes.Buffer
	f := newFake()
	defer f.hub.Close()
	f.err = errors.New("RAW_UPSTREAM_SECRET")
	e := mountTest(t, f, Options{Token: "HTTP_SECRET", Logger: slog.New(slog.NewJSONHandler(&logs, nil))})
	res := request(e, "POST", "/mount/api/v1/hosts", `{"id":"bridge","endpoint":"wss://example.invalid","token":"BODY_SECRET"}`, map[string]string{"Authorization": "Bearer HTTP_SECRET"})
	if res.Code != 500 || !strings.Contains(logs.String(), `"reason":"internal"`) || !strings.Contains(logs.String(), `"error_code":"internal"`) {
		t.Fatalf("missing safe summary: %s", logs.String())
	}
	for _, forbidden := range []string{"http.request.payload", "trace_id", "RAW_UPSTREAM_SECRET", "HTTP_SECRET", "BODY_SECRET"} {
		if strings.Contains(logs.String()+res.Body.String(), forbidden) {
			t.Fatal("unexpected log/response value", forbidden)
		}
	}
}

func TestAttachmentPayloadsStayOutOfLogsAndTraces(t *testing.T) {
	var logs bytes.Buffer
	f := newFake()
	defer f.hub.Close()
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	defer tp.Shutdown(context.Background())
	e := mountTest(t, f, Options{Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})), TracerProvider: tp, Token: "TOKEN_SECRET"})
	data := base64.StdEncoding.EncodeToString([]byte("DOCUMENT_PRIVATE_CONTENT"))
	body := `{"text":"","mode":"send","attachments":[{"label":"PRIVATE_FILENAME.txt","contentType":"text/plain","data":"` + data + `"}]}`
	res := request(e, "POST", "/mount/api/v1/hosts/h/sessions/"+f.session.Handle+"/chats/"+f.chat.Handle+"/messages", body, map[string]string{"Authorization": "Bearer TOKEN_SECRET"})
	if res.Code != 202 {
		t.Fatalf("attachment route status: %d", res.Code)
	}
	spans, _ := json.Marshal(exporter.GetSpans())
	for _, secret := range []string{"TOKEN_SECRET", "PRIVATE_FILENAME", "DOCUMENT_PRIVATE_CONTENT", data} {
		if strings.Contains(logs.String()+string(spans)+res.Body.String(), secret) {
			t.Fatal("attachment or credential leaked into diagnostics")
		}
	}
}

func TestCredentialEchoInHostCoordinatesIsRedacted(t *testing.T) {
	var logs bytes.Buffer
	f := newFake()
	defer f.hub.Close()
	f.err = model.Err("invalid_request", "Invalid upstream endpoint")
	e := mountTest(t, f, Options{Token: "HEADER_SECRET", Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	request(e, "POST", "/mount/api/v1/hosts", `{"id":"HEADER_SECRET","endpoint":"wss://BODY_SECRET?tkn=BODY_SECRET","token":"BODY_SECRET"}`, map[string]string{"Authorization": "Bearer HEADER_SECRET"})
	if strings.Contains(logs.String(), "HEADER_SECRET") || strings.Contains(logs.String(), "BODY_SECRET") {
		t.Fatal("credential echoed through permitted coordinate fields")
	}
}
