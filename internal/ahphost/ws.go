package ahphost

import (
	"context"
	"crypto/subtle"
	"net"
	"net/http"
	"strings"

	"github.com/coder/websocket"
)

// WebSocketServer accepts AHP clients over WebSocket. Each text frame is one
// complete JSON-RPC message, as the AHP transport section describes.
type WebSocketServer struct {
	Host *Host
	// Token, when set, must be presented as `?tkn=` (VS Code's name for a
	// connection token) or `?token=` on the upgrade request.
	Token string
}

type wsTransport struct{ c *websocket.Conn }

func (t wsTransport) Read(ctx context.Context) ([]byte, error) {
	for {
		typ, data, err := t.c.Read(ctx)
		if err != nil {
			return nil, err
		}
		if typ == websocket.MessageText || typ == websocket.MessageBinary {
			return data, nil
		}
	}
}

func (t wsTransport) Write(ctx context.Context, msg []byte) error {
	return t.c.Write(ctx, websocket.MessageText, msg)
}

func (t wsTransport) Close() error { return t.c.CloseNow() }

// ServeHTTP implements http.Handler.
func (s *WebSocketServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/ahp-bridge" {
		http.NotFound(w, r)
		return
	}
	if s.Token == "" {
		// A browser on another site can reach a loopback listener; without a
		// token, refuse anything that carries an Origin.
		if r.Header.Get("Origin") != "" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
	} else {
		q := r.URL.Query()
		got := q.Get("tkn")
		if got == "" {
			got = q.Get("token")
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.Token)) != 1 {
			s.Host.logf("rejecting connection from %s: bad or missing token", r.RemoteAddr)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	if !websocketUpgrade(r) {
		http.Error(w, "upgrade required", http.StatusUpgradeRequired)
		return
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// The token (or the Origin check above) is the access control; VS
		// Code's desktop client sends a vscode-file:// origin.
		InsecureSkipVerify: true,
		CompressionMode:    websocket.CompressionContextTakeover,
	})
	if err != nil {
		return
	}
	c.SetReadLimit(128 << 20)
	s.Host.logf("client connected from %s", r.RemoteAddr)
	s.Host.Serve(context.Background(), wsTransport{c})
	s.Host.logf("client from %s disconnected", r.RemoteAddr)
}

func websocketUpgrade(r *http.Request) bool {
	for _, v := range r.Header.Values("Upgrade") {
		if strings.EqualFold(strings.TrimSpace(v), "websocket") {
			return true
		}
	}
	return false
}

// Listen binds addr and serves until the listener fails.
func (s *WebSocketServer) Listen(addr string) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	go func() { _ = http.Serve(ln, s) }()
	return ln, nil
}
