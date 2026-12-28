//go:build unix

package persistence

import (
	"path/filepath"
	"testing"

	"github.com/dariopb/perch/pkg/model"
)

func TestCredentialYAMLScalarsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	f := newFile(t, path, initialOptions())
	h := firstHost(t, f)
	for _, secret := range []string{"true", "null", "12345", "2026-11-29", "!tag", " leading and trailing ", "value: #not a comment", "unicode-雪", "<not-xml/>"} {
		must(t, f.Registry().SaveHost(ctx, h, secret))
		if load(t, path).Hosts[0].Token != secret {
			t.Fatal("credential changed by YAML typing or whitespace handling")
		}
	}
	for _, secret := range []string{"bad\nline", "bad\rline", "bad\x00nul", string([]byte{0xff})} {
		if err := f.Registry().SaveHost(ctx, h, secret); model.ErrorCode(err) != "invalid_request" {
			t.Fatal("accepted unrepresentable credential")
		}
	}
}
