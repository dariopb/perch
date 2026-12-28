package ahpclient

import (
	"context"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestTransportReviewHandshakeRejections(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusServiceUnavailable} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			const secret = "review-secret-body-and-token"
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				http.Error(w, secret, status)
			}))
			defer server.Close()
			transport, err := dialTransport(testContext(t), "ws"+strings.TrimPrefix(server.URL, "http")+"/rpc?tkn="+secret)
			if transport != nil {
				_ = transport.Close(context.Background())
				t.Fatal("rejected handshake returned a transport")
			}
			var handshake *handshakeError
			if !errors.As(err, &handshake) || handshake.status != status || errors.Unwrap(handshake) == nil {
				t.Fatalf("expected typed handshake error with status %d and cause, got %v", status, err)
			}
			if terminalHandshake(err) != (status != http.StatusServiceUnavailable) {
				t.Fatalf("incorrect terminal classification for HTTP %d", status)
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), server.URL) {
				t.Fatalf("handshake error exposes upstream details: %v", err)
			}
			if hits.Load() != 1 {
				t.Fatalf("handshake requests = %d, want 1", hits.Load())
			}
		})
	}
}

func TestTransportReviewBackendStopsAuthenticationRetries(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.WriteHeader(status)
			}))
			defer server.Close()
			// Exercise the default factory, including typed error propagation.
			b := New(Options{DialTimeout: time.Second, RequestTimeout: 100 * time.Millisecond})
			transportReviewCleanupBackend(t, b)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if err := b.Connect(ctx, model.Host{ID: "auth", Endpoint: "ws" + strings.TrimPrefix(server.URL, "http")}, "", nil); err == nil {
				t.Fatal("authentication rejection unexpectedly connected")
			}
			b.mu.Lock()
			h := b.hosts["auth"]
			b.mu.Unlock()
			if h == nil {
				t.Fatal("missing host actor")
			}
			// Connect returning an error is not evidence that retries stopped.
			// The actor must exit without cancellation or Shutdown driving it.
			select {
			case <-h.done:
			case <-time.After(time.Second):
				t.Fatalf("HTTP %d did not terminate host actor; requests = %d", status, hits.Load())
			}
			if hits.Load() != 1 {
				t.Fatalf("terminal authentication rejection retried: requests = %d", hits.Load())
			}
		})
	}
}

func TestTransportReviewRejectsRedirects(t *testing.T) {
	for _, tlsSource := range []bool{false, true} {
		name := "ws"
		if tlsSource {
			name = "wss-to-plain"
		}
		t.Run(name, func(t *testing.T) {
			var targetHits, sourceHits atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				targetHits.Add(1)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer target.Close()
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sourceHits.Add(1)
				http.Redirect(w, r, target.URL+"/rpc?tkn=redirect-secret", http.StatusFound)
			})
			var source *httptest.Server
			if tlsSource {
				source = httptest.NewTLSServer(handler)
				// dialTransport's client uses http.DefaultTransport. Trust only
				// this local certificate on a temporary clone; never disable TLS
				// verification. This test must not run in parallel.
				original := http.DefaultTransport
				base, ok := original.(*http.Transport)
				if !ok {
					source.Close()
					t.Fatal("default transport is not *http.Transport")
				}
				trusted := base.Clone()
				trusted.Proxy = nil
				if trusted.TLSClientConfig == nil {
					trusted.TLSClientConfig = source.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
				} else {
					trusted.TLSClientConfig = trusted.TLSClientConfig.Clone()
				}
				roots := x509.NewCertPool()
				roots.AddCert(source.Certificate())
				trusted.TLSClientConfig.RootCAs = roots
				http.DefaultTransport = trusted
				defer func() {
					http.DefaultTransport = original
					trusted.CloseIdleConnections()
				}()
			} else {
				source = httptest.NewServer(handler)
			}
			defer source.Close()
			transport, err := dialTransport(testContext(t), "ws"+strings.TrimPrefix(source.URL, "http"))
			if transport != nil {
				_ = transport.Close(context.Background())
				t.Fatal("redirect returned a transport")
			}
			var handshake *handshakeError
			// websocket.Dial discards the response when CheckRedirect returns
			// an error, so classification must use the wrapped sentinel.
			if !errors.As(err, &handshake) || !errors.Is(err, errRedirect) || !terminalHandshake(err) {
				t.Fatalf("expected terminal typed redirect rejection, got %v", err)
			}
			if sourceHits.Load() != 1 || targetHits.Load() != 0 {
				t.Fatalf("redirect requests: source=%d target=%d; target must never be contacted", sourceHits.Load(), targetHits.Load())
			}
		})
	}
}

// Deliberately ignore Send's context, but honor the custom-transport contract
// that Close unblocks Send and Recv. Channels also prove no worker is leaked.
type transportReviewStalled struct {
	started  chan struct{}
	returned chan struct{}
	closed   chan struct{}
	once     sync.Once
	sends    atomic.Int32
}

func newTransportReviewStalled(t *testing.T) *transportReviewStalled {
	t.Helper()
	f := &transportReviewStalled{started: make(chan struct{}), returned: make(chan struct{}), closed: make(chan struct{})}
	t.Cleanup(func() { _ = f.Close(context.Background()) })
	return f
}

func (f *transportReviewStalled) Send(_ context.Context, _ ahp.TransportMessage) error {
	if f.sends.Add(1) == 1 {
		close(f.started)
		defer close(f.returned)
	}
	<-f.closed
	return ahp.ErrClosed
}

func (f *transportReviewStalled) Recv(ctx context.Context) (ahp.TransportMessage, error) {
	select {
	case <-f.closed:
		return ahp.TransportMessage{}, ahp.ErrClosed
	case <-ctx.Done():
		return ahp.TransportMessage{}, ctx.Err()
	}
}

func (f *transportReviewStalled) Close(context.Context) error {
	f.once.Do(func() { close(f.closed) })
	return nil
}

func TestTransportReviewStalledSendBoundsAndFaults(t *testing.T) {
	f := newTransportReviewStalled(t)
	opts := Options{RequestTimeout: 80 * time.Millisecond}
	tap := &ingressTransport{Transport: f, writeTimeout: opts.RequestTimeout}
	message := ahp.NewParsedMessage(ahptypes.JsonRpcMessage{Notification: &ahptypes.JsonRpcNotification{JsonRpc: ahptypes.JsonRpcV2, Method: "dispatchAction", Params: []byte(`{}`)}})
	start := time.Now()
	result := make(chan error, 1)
	go func() { result <- tap.Send(context.Background(), message) }()
	waitClosed(t, f.started)
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stalled write returned %v, want deadline exceeded", err)
		}
	case <-time.After(opts.RequestTimeout + 250*time.Millisecond):
		t.Fatal("wrapper did not bound context-ignoring Send")
	}
	if elapsed := time.Since(start); elapsed > opts.RequestTimeout+250*time.Millisecond {
		t.Fatalf("write exceeded request-timeout budget plus scheduling allowance: %v", elapsed)
	}
	if !tap.failed.Load() {
		t.Fatal("write timeout did not latch failure before returning")
	}
	waitClosed(t, f.closed)
	waitClosed(t, f.returned)
}

func TestTransportReviewStalledSDKWriteDropsQueuedMutation(t *testing.T) {
	f := newTransportReviewStalled(t)
	tap := &ingressTransport{Transport: f, writeTimeout: 150 * time.Millisecond}
	client, err := ahp.Connect(context.Background(), tap, ahp.Config{DefaultRequestTimeout: tap.writeTimeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := client.Shutdown(ctx); err != nil {
			t.Errorf("SDK shutdown: %v", err)
		}
	})
	first := make(chan error, 1)
	go func() { first <- client.Request(context.Background(), "listSessions", nil, nil) }()
	waitClosed(t, f.started)
	// The SDK writer is stuck on the first message and its 64-slot queue is
	// empty. Notify enqueues this mutation, then the caller times out waiting
	// for the writer. Caller cancellation alone does not remove queued work.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	err = client.Notify(ctx, "dispatchAction", map[string]string{"channel": ahptypes.RootResourceURI})
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued mutation did not time out behind stalled write: %v", err)
	}
	waitClosed(t, client.Done())
	waitClosed(t, f.closed)
	waitClosed(t, f.returned)
	select {
	case err := <-first:
		if err == nil {
			t.Fatal("stalled SDK request succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("SDK request did not resolve after write fault")
	}
	if !tap.failed.Load() || client.Err() == nil {
		t.Fatal("write timeout did not fault wrapper and SDK")
	}
	if err := client.Shutdown(testContext(t)); err != nil {
		t.Fatal(err)
	}
	if f.sends.Load() != 1 {
		t.Fatalf("queued mutation reached underlying transport: sends=%d", f.sends.Load())
	}
}

func TestTransportReviewBackendUsesRequestTimeoutForWrites(t *testing.T) {
	f := newTransportReviewStalled(t)
	opts := Options{RequestTimeout: 80 * time.Millisecond, DialTimeout: time.Second, TransportFactory: func(context.Context, string) (ahp.Transport, error) { return f, nil }}
	b := New(opts)
	transportReviewCleanupBackend(t, b)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		result <- b.Connect(ctx, model.Host{ID: "stalled", Endpoint: "ws://local.invalid/rpc"}, "", nil)
	}()
	waitClosed(t, f.started)
	select {
	case <-f.closed:
	case <-time.After(opts.RequestTimeout + 250*time.Millisecond):
		t.Fatal("backend did not close stalled writer within RequestTimeout plus scheduling allowance")
	}
	waitClosed(t, f.returned)
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("stalled initialization succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("backend Connect did not resolve after write fault")
	}
}

func transportReviewCleanupBackend(t *testing.T, b *Backend) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testWait)
		defer cancel()
		if err := b.Shutdown(ctx); err != nil {
			t.Errorf("backend shutdown: %v", err)
		}
	})
}
