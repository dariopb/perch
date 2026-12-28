package service

import (
	"context"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/dariopb/perch/pkg/credentials"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/registry"
)

// Keep the explicit aliases and suffix examples independent of the production
// matcher, so removing an alias or normalization rule breaks these tests.
func confidentialQueryKeys() []string {
	aliases := []string{
		"tkn", "token", "accesstoken", "authtoken", "bearer", "bearertoken",
		"authorization", "auth", "apikey", "key", "password", "passwd",
		"secret", "clientsecret", "credential", "credentials",
		"customtoken", "customsecret", "custompassword",
	}
	var keys []string
	seen := map[string]bool{}
	for _, alias := range aliases {
		for _, key := range []string{alias, strings.ToUpper(alias), strings.ToUpper(alias[:1]) + alias[1:]} {
			variants := []string{key}
			for _, sep := range []string{"-", "_", ".", "-_."} {
				variants = append(variants, key[:1]+sep+key[1:], sep+key+sep)
			}
			for _, variant := range variants {
				// Encode every byte, including otherwise unescaped letters.
				var encoded strings.Builder
				for i := 0; i < len(variant); i++ {
					fmt.Fprintf(&encoded, "%%%02X", variant[i])
				}
				for _, wire := range []string{variant, encoded.String()} {
					if !seen[wire] {
						keys = append(keys, wire)
						seen[wire] = true
					}
				}
			}
		}
	}
	return keys
}

func TestNormalizeEndpointConfidentialAliases(t *testing.T) {
	for _, key := range confidentialQueryKeys() {
		decoded, err := url.QueryUnescape(key)
		if err != nil {
			t.Fatal(err)
		}
		if strings.EqualFold(decoded, "tkn") || strings.EqualFold(decoded, "token") {
			continue // Exact keys retain the supported extraction behavior.
		}
		t.Run(key, func(t *testing.T) {
			for _, value := range []string{"=private-marker", "=", ""} {
				for _, allow := range []bool{false, true} {
					endpoint, token, err := normalizeEndpoint("wss://example/ahp?keep=yes&"+key+value+"&TOKEN=private-marker", allow)
					requireCode(t, err, "invalid_request")
					if endpoint != "" || token != nil {
						t.Fatalf("rejection returned endpoint %q or token %v", endpoint, token)
					}
					if strings.Contains(err.Error(), "private-marker") || strings.Contains(err.Error(), "example") {
						t.Fatalf("unsafe error: %v", err)
					}
				}
			}
		})
	}
}

func TestNormalizeEndpointExactCredentialsAndUnknownQueries(t *testing.T) {
	for _, key := range []string{"token", "TOKEN", "ToKeN", "tkn", "TKN", "TkN", "%74%6f%6b%65%6e", "%54%4b%4e"} {
		t.Run(key, func(t *testing.T) {
			for _, value := range []string{"s+e&cret", ""} {
				raw := "wss://example/ahp?keep=yes&" + key + "=" + url.QueryEscape(value) + "&tkn=" + url.QueryEscape(value)
				endpoint, token, err := normalizeEndpoint(raw, false)
				if err != nil || endpoint != "wss://example/ahp?keep=yes" || token == nil || *token != value {
					t.Fatalf("normalize = %q, %v, %v", endpoint, token, err)
				}
			}
			endpoint, token, err := normalizeEndpoint("wss://example/?"+key+"=one&TKN=two", false)
			requireCode(t, err, "invalid_request")
			if endpoint != "" || token != nil {
				t.Fatal("conflicting credentials returned values")
			}
		})
	}
	// Unknown keys must not be rejected merely for containing a secret word;
	// only the configured exact aliases and suffix rules apply.
	raw := "wss://example/ahp?tokenizer=ok&secretary=ok&passwordHint=ok&monkey=ok&authentic=ok&mycredential=ok&xtkn=ok&region=west&region=east&note=token"
	endpoint, token, err := normalizeEndpoint(raw, false)
	if err != nil || token != nil {
		t.Fatalf("unknown query normalization = %q, %v, %v", endpoint, token, err)
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := url.Parse(raw)
	if !reflect.DeepEqual(u.Query(), want.Query()) {
		t.Fatalf("unknown queries changed: %q", endpoint)
	}
}

// Count all store accesses, not just final values: even a rolled-back write or
// unnecessary secret read on a rejected request should fail these tests.
type confidentialRegistry struct {
	*registry.Memory
	mu    sync.Mutex
	calls int
}

func (r *confidentialRegistry) List(ctx context.Context) ([]model.Host, error) {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	return r.Memory.List(ctx)
}
func (r *confidentialRegistry) Put(ctx context.Context, h model.Host) error {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	return r.Memory.Put(ctx, h)
}
func (r *confidentialRegistry) Delete(ctx context.Context, id string) error {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	return r.Memory.Delete(ctx, id)
}
func (r *confidentialRegistry) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

type confidentialSecrets struct {
	*credentials.Memory
	mu    sync.Mutex
	calls int
}

func (s *confidentialSecrets) Get(ctx context.Context, id string) (string, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	return s.Memory.Get(ctx, id)
}
func (s *confidentialSecrets) Set(ctx context.Context, id, value string) error {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	return s.Memory.Set(ctx, id, value)
}
func (s *confidentialSecrets) Delete(ctx context.Context, id string) error {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	return s.Memory.Delete(ctx, id)
}
func (s *confidentialSecrets) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func requireNoConfidentialBackendCalls(t *testing.T, b *fakeBackend) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.calls) != 0 || len(b.callbacks) != 0 {
		t.Fatalf("rejected endpoint reached backend: %+v", b.calls)
	}
}

func TestConfidentialEndpointRegistrationFailsClosed(t *testing.T) {
	ctx := context.Background()
	b := newFakeBackend()
	r := &confidentialRegistry{Memory: registry.NewMemory()}
	secrets := &confidentialSecrets{Memory: credentials.NewMemory()}
	disabled := false
	original := model.Host{ID: "existing", Label: "original", Endpoint: "wss://example/ahp?keep=yes", Enabled: false}
	if err := r.Memory.Put(ctx, original); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"existing", "new"} {
		if err := secrets.Memory.Set(ctx, id, "original-secret"); err != nil {
			t.Fatal(err)
		}
	}
	s, err := New(Options{Backend: b, Registry: r, Secrets: secrets})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(ctx) })
	beforeHosts := s.Hosts()
	beforeRegistry, err := r.Memory.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	registryCalls, secretCalls := r.count(), secrets.count()
	for _, key := range confidentialQueryKeys() {
		decoded, _ := url.QueryUnescape(key)
		if strings.EqualFold(decoded, "token") || strings.EqualFold(decoded, "tkn") {
			continue
		}
		t.Run(key, func(t *testing.T) {
			for _, updating := range []bool{false, true} {
				for _, clear := range []bool{false, true} {
					in := model.HostInput{ID: "new", Label: "changed", Endpoint: "wss://example/changed?" + key + "=private-marker&token=private-marker", ClearCredential: clear}
					if clear {
						in.Enabled = &disabled
					} // Otherwise defaults to enabled: rejection must prevent autoconnect.
					var h model.Host
					var err error
					if updating {
						in.ID = "existing"
						h, err = s.UpdateHost(ctx, "existing", in)
					} else {
						h, err = s.Register(ctx, in)
					}
					requireCode(t, err, "invalid_request")
					if h != (model.Host{}) || strings.Contains(err.Error(), "private-marker") {
						t.Fatalf("unsafe rejection: %+v, %v", h, err)
					}
				}
			}
			if r.count() != registryCalls || secrets.count() != secretCalls {
				t.Fatal("rejected endpoint accessed registry or secrets")
			}
			requireNoConfidentialBackendCalls(t, b)
			stored, err := r.Memory.List(ctx)
			if err != nil || !reflect.DeepEqual(stored, beforeRegistry) || !reflect.DeepEqual(s.Hosts(), beforeHosts) {
				t.Fatalf("rejected endpoint changed hosts: %+v, %v", stored, err)
			}
			for _, id := range []string{"existing", "new"} {
				value, err := secrets.Memory.Get(ctx, id)
				if err != nil || value != "original-secret" {
					t.Fatalf("rejected endpoint changed secret for %s", id)
				}
			}
		})
	}
}

func TestConfidentialStoredEndpointsFailClosed(t *testing.T) {
	ctx := context.Background()
	// Stored endpoints reject even the exact token/tkn keys, including empty
	// values: credentials must already reside in the separate secret store.
	for _, key := range confidentialQueryKeys() {
		t.Run(key, func(t *testing.T) {
			for _, value := range []string{"=private-marker", "="} {
				b := newFakeBackend()
				r := &confidentialRegistry{Memory: registry.NewMemory()}
				secrets := &confidentialSecrets{Memory: credentials.NewMemory()}
				h := model.Host{ID: "stored", Endpoint: "wss://example/ahp?keep=yes&" + key + value, Enabled: true}
				if err := r.Memory.Put(ctx, h); err != nil {
					t.Fatal(err)
				}
				if err := secrets.Memory.Set(ctx, h.ID, "original-secret"); err != nil {
					t.Fatal(err)
				}
				s, err := New(Options{Backend: b, Registry: r, Secrets: secrets})
				requireCode(t, err, "invalid_request")
				if s != nil || strings.Contains(err.Error(), "private-marker") || strings.Contains(err.Error(), "example") {
					t.Fatalf("unsafe stored endpoint rejection: %v, %v", s, err)
				}
				if r.count() != 1 || secrets.count() != 0 {
					t.Fatal("invalid stored endpoint accessed secrets or mutated registry")
				}
				requireNoConfidentialBackendCalls(t, b)
				stored, err := r.Memory.List(ctx)
				if err != nil || !reflect.DeepEqual(stored, []model.Host{h}) {
					t.Fatalf("stored host changed: %+v, %v", stored, err)
				}
				secret, err := secrets.Memory.Get(ctx, h.ID)
				if err != nil || secret != "original-secret" {
					t.Fatal("stored credential changed")
				}
			}
		})
	}
}
