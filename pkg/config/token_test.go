package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadTokenFile(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"secret-token", "secret-token"}, {"secret-token\n", "secret-token"}, {"secret-token\r\n", "secret-token"},
		{"  secret-token \t\n", "  secret-token \t"}, {" ", " "},
	} {
		p := fixture(t, tc.input, 0600)
		got, err := ReadTokenFile(p)
		if err != nil || got != tc.want {
			t.Fatalf("newline/whitespace handling failed: %v", err)
		}
	}
	for _, input := range []string{"", "\n", "\r\n", "secret-sentinel\n\n", "secret-sentinel\r", "first\nsecond", "first\rsecond", "secret-sentinel\x00", strings.Repeat("x", (64<<10)+1)} {
		p := fixture(t, input, 0600)
		got, err := ReadTokenFile(p)
		if err == nil || got != "" {
			t.Fatal("accepted invalid token contents")
		}
		if strings.Contains(err.Error(), p) || strings.Contains(err.Error(), "sentinel") {
			t.Fatal("error leaked token/path")
		}
	}
	for _, mode := range []os.FileMode{0400, 0600} {
		if _, err := ReadTokenFile(fixture(t, "token", mode)); err != nil {
			t.Errorf("rejected %o: %v", mode, err)
		}
	}
	for _, mode := range []os.FileMode{0000, 0200, 0644, 0640, 0604, 0700, 0666} {
		if _, err := ReadTokenFile(fixture(t, "token", mode)); err == nil {
			t.Errorf("accepted %o", mode)
		}
	}
	p := fixture(t, "secret-sentinel", 0600)
	link := filepath.Join(t.TempDir(), "symlink-sentinel")
	if err := os.Symlink(p, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadTokenFile(link); err == nil {
		t.Fatal("accepted symlink")
	}
	if _, err := ReadTokenFile(t.TempDir()); err == nil {
		t.Fatal("accepted directory")
	}
	if _, err := ReadTokenFile("/missing/secret-sentinel"); err == nil || strings.Contains(err.Error(), "sentinel") {
		t.Fatal("missing file not sanitized")
	}
}

func fixture(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "private-sentinel-file")
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}
