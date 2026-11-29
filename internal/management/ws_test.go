package management

import (
	"net/http"
	"testing"
)

func TestWebSocketRouteOnly(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		code         int
	}{
		{"GET", "/", 404},
		{"GET", "/ws", 404},
		{"GET", "/apiary", 404},
		{"GET", "/api-v1", 404},
		{"GET", "/elsewhere?token=wrong", 404},
		{"GET", "/ahp-bridge/", 404},
		{"GET", "/ahp-bridge/extra", 404},
		{"POST", "/ahp-bridge", 405},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			b := fixture(t)
			h := New(b, noWebSocket(t), "secret")
			w := request(h, tc.method, tc.path, map[string]string{"Upgrade": "websocket"})
			if w.Code != tc.code {
				t.Fatalf("status = %d, want %d", w.Code, tc.code)
			}
			if b.calls != 0 || w.Header().Get("Cache-Control") != "" {
				t.Error("non-API request received API handling")
			}
		})
	}
}

func TestWebSocketUpgradeThroughEcho(t *testing.T) {
	// An ordinary request must still reach the WebSocket handler, not the API.
	ws := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUpgradeRequired)
	})
	w := request(New(fixture(t), ws, "secret"), http.MethodGet, "/ahp-bridge", nil)
	if w.Code != http.StatusUpgradeRequired {
		t.Fatalf("status = %d", w.Code)
	}
}
