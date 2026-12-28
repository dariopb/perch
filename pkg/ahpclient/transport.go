package ahpclient

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/microsoft/agent-host-protocol/clients/go/ahpws"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

var errIngressOverflow = errors.New("upstream ingress capacity exceeded")
var errRedirect = errors.New("upstream websocket redirects are forbidden")

// Retain the HTTP status without retaining an endpoint, credentials or body.
type handshakeError struct {
	status int
	cause  error
}

func (e *handshakeError) Error() string { return "upstream websocket handshake rejected" }
func (e *handshakeError) Unwrap() error { return e.cause }
func terminalHandshake(err error) bool {
	var e *handshakeError
	return errors.Is(err, errRedirect) || (errors.As(err, &e) && (e.status == http.StatusUnauthorized || e.status == http.StatusForbidden))
}

func dialTransport(ctx context.Context, endpoint string) (ahp.Transport, error) {
	return dialWebSocket(ctx, endpoint, nil)
}

var directWebSocketTransport = &http.Transport{}

func dialDirectTransport(ctx context.Context, endpoint string) (ahp.Transport, error) {
	return dialWebSocket(ctx, endpoint, directWebSocketTransport)
}

func dialWebSocket(ctx context.Context, endpoint string, transport http.RoundTripper) (ahp.Transport, error) {
	conn, response, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect }},
	})
	if err != nil {
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		return nil, &handshakeError{status: status, cause: err}
	}
	conn.SetReadLimit(32 * 1024 * 1024)
	return ahpws.FromConn(conn), nil
}

// Observe official decoded messages BEFORE SDK lossy fan-out. No JSON-RPC
// implementation is duplicated. A full queue faults the connection rather
// than silently losing an action. Recovery replaces every desired snapshot.
type ingressTransport struct {
	ahp.Transport
	events       chan ahptypes.JsonRpcNotification
	failed       atomic.Bool
	writeTimeout time.Duration
}

// SDK v1.1.0 passes its writer lifetime, not Request's context, to Send.
// Bound every write independently and fault the connection on a stuck write.
// The goroutine also bounds SDK shutdown for custom transports ignoring ctx;
// such transports must unblock Send on Close to avoid leaking that goroutine.
func (t *ingressTransport) Send(ctx context.Context, m ahp.TransportMessage) error {
	timeout := t.writeTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- t.Transport.Send(ctx, m) }()
	select {
	case err := <-done:
		if err == nil && ctx.Err() == nil {
			return nil
		}
		if err == nil {
			err = ctx.Err()
		}
		t.faultWrite()
		return err
	case <-ctx.Done():
		t.faultWrite()
		return ctx.Err()
	}
}

func (t *ingressTransport) faultWrite() {
	t.failed.Store(true)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = t.Transport.Close(ctx)
	}()
}

func (t *ingressTransport) Recv(ctx context.Context) (ahp.TransportMessage, error) {
	m, err := t.Transport.Recv(ctx)
	if err != nil {
		return m, err
	}
	parsed, err := m.IntoParsed()
	if err != nil {
		t.failed.Store(true)
		return ahp.TransportMessage{}, errProtocol
	}
	if parsed.Notification != nil {
		// Own Params even for transports that reuse their receive buffers.
		n := *parsed.Notification
		n.Params = append([]byte(nil), n.Params...)
		select {
		case t.events <- n:
		default:
			t.failed.Store(true)
			return ahp.TransportMessage{}, errIngressOverflow
		}
	}
	return m, nil
}
