package ahpclient

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type controlledTransport struct {
	*fakeTransport
	mu         sync.Mutex
	block      bool
	started    chan struct{}
	release    chan struct{}
	dispatched chan ahptypes.JsonRpcMessage
}

func (f *controlledTransport) Send(ctx context.Context, m ahp.TransportMessage) error {
	parsed, err := m.IntoParsed()
	if err != nil {
		return err
	}
	if parsed.Notification != nil {
		f.dispatched <- parsed
		return nil
	}
	f.mu.Lock()
	block := f.block
	f.mu.Unlock()
	if block && parsed.Request.Method == "listSessions" {
		close(f.started)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-f.release:
		}
	}
	return f.fakeTransport.Send(ctx, m)
}
func TestTypedRequestAndDispatch(t *testing.T) {
	f := &controlledTransport{fakeTransport: newFakeTransport("host", 0), dispatched: make(chan ahptypes.JsonRpcMessage, 1)}
	b := testBackend(t, func(context.Context, string) (ahp.Transport, error) { return f, nil })
	connectTestHost(t, b, "a", nil)
	ctx := testContext(t)
	if err := b.Request(ctx, "a", "arbitraryRPC", struct{}{}, nil); model.ErrorCode(err) != "unsupported" {
		t.Fatal(err)
	}
	if err := b.Request(ctx, "a", "listSessions", struct{}{}, nil); model.ErrorCode(err) != "invalid_request" {
		t.Fatal(err)
	}
	limit := int64(200)
	params := ahptypes.ListSessionsParams{Channel: ahptypes.RootResourceURI, Limit: &limit}
	var out ahptypes.ListSessionsResult
	if err := b.Request(ctx, "a", "listSessions", params, &out); err != nil || len(out.Items) != 1 {
		t.Fatalf("typed request: %+v %v", out, err)
	}
	if err := b.Request(ctx, "a", "listSessions", params, &struct{}{}); model.ErrorCode(err) != "invalid_request" {
		t.Fatal(err)
	}
	if _, err := b.Session(ctx, "a", testSessionURI); err != nil {
		t.Fatal(err)
	}
	action := testAction(t, testSessionURI, 1, `{"type":"session/titleChanged","title":"new"}`).Action
	receipt, err := b.Dispatch(ctx, "a", testSessionURI, action)
	if err != nil || receipt.ClientSeq != 1 || receipt.ClientID == "" || receipt.Generation == 0 {
		t.Fatalf("dispatch: %+v %v", receipt, err)
	}
	<-f.dispatched
	session, err := b.Session(ctx, "a", testSessionURI)
	if err != nil || session.Title != "host" {
		t.Fatal("dispatch must not optimistically confirm", err)
	}
}
func TestRequestCancellationDoesNotCancelOwnedWork(t *testing.T) {
	f := &controlledTransport{fakeTransport: newFakeTransport("host", 0), started: make(chan struct{}), release: make(chan struct{})}
	var once sync.Once
	unblock := func() { once.Do(func() { close(f.release) }) }
	defer unblock()
	b := testBackend(t, func(context.Context, string) (ahp.Transport, error) { return f, nil })
	connectTestHost(t, b, "a", nil)
	f.mu.Lock()
	f.block = true
	f.mu.Unlock()
	requestCtx, cancel := context.WithCancel(context.Background())
	var out ahptypes.ListSessionsResult
	limit := int64(200)
	result := make(chan error, 1)
	go func() {
		result <- b.Request(requestCtx, "a", "listSessions", ahptypes.ListSessionsParams{Channel: ahptypes.RootResourceURI, Limit: &limit}, &out)
	}()
	waitClosed(t, f.started)
	cancel()
	if err := <-result; model.ErrorCode(err) != "host_unavailable" {
		t.Fatal(err)
	}
	// Caller owns out again after return, while transport operation is blocked.
	out.Items = []ahptypes.SessionSummary{{Title: "caller-owned"}}
	unblock()
	if _, err := b.Root(testContext(t), "a"); err != nil {
		t.Fatal(err)
	} // actor boundary
	if len(out.Items) != 1 || out.Items[0].Title != "caller-owned" {
		t.Fatal("late result wrote caller memory")
	}
	select {
	case <-f.closed:
		t.Fatal("request cancellation closed host")
	default:
	}
}
func TestErrorsAndLogsDoNotContainUpstreamSecrets(t *testing.T) {
	var logs bytes.Buffer
	sentinel := "SENTINEL-secret-query-and-error"
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	b := New(Options{Logger: logger, TransportFactory: func(context.Context, string) (ahp.Transport, error) {
		return nil, errors.New("wss://example.test/?tkn=" + sentinel)
	}})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := b.Connect(ctx, model.Host{ID: "safe", Endpoint: "wss://example.test/"}, sentinel, nil)
	if err == nil || strings.Contains(err.Error(), sentinel) {
		t.Fatal("unsafe error", err)
	}
	if err = b.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), sentinel) || strings.Contains(logs.String(), "wss://") {
		t.Fatal("unsafe logs", logs.String())
	}
}
