package webhead

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestWebHeadListenerPolicy(t *testing.T) {
	for _, ip := range []net.IP{net.IPv4zero, net.IPv6zero, net.IPv4(192, 0, 2, 1)} {
		addr := &net.TCPAddr{IP: ip, Port: 8080}
		if _, err := New(addr, "bridge", "browser", Options{}); err == nil {
			t.Errorf("accepted non-loopback listener %s without opt-in", ip)
		}
		h, err := New(addr, "bridge", "browser", Options{AllowInsecureListen: true})
		if !ip.IsUnspecified() {
			if err == nil {
				h.Close()
				t.Errorf("allowed specific non-loopback upstream %s without opt-in", ip)
			}
			h, err = New(addr, "bridge", "browser", Options{AllowInsecureListen: true, AllowInsecureUpstream: true})
		}
		if err != nil {
			t.Fatalf("rejected explicitly allowed listen on %s: %v", ip, err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWebHeadRequiresDistinctPrivateToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "login.token")
	if err := os.WriteFile(path, []byte("browser\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := Options{AuthTokenFile: path}
	if token, err := opts.ReadToken("bridge"); err != nil || token != "browser" {
		t.Fatalf("failed to read a valid browser token: %v", err)
	}
	if _, err := opts.ReadToken("browser"); err == nil {
		t.Error("accepted the AHP connection token as the browser token")
	}
	if _, err := opts.ReadToken(""); err == nil {
		t.Error("accepted an unauthenticated AHP host")
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := opts.ReadToken("bridge"); err == nil {
		t.Error("accepted a world-readable browser token file")
	}
}
