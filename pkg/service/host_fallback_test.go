package service

import (
	"context"
	"reflect"
	"testing"

	"github.com/dariopb/perch/pkg/credentials"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/registry"
)

// Named fields deliberately avoid promoting any optional atomic-store methods:
// these adapters must exercise the separate Registry/Secrets write path.
type fallbackRegistry struct {
	memory *registry.Memory
	calls  *[]string
	put    func(context.Context) error
	remove func(context.Context) error
}

func (r *fallbackRegistry) List(ctx context.Context) ([]model.Host, error) {
	return r.memory.List(ctx)
}

func (r *fallbackRegistry) Put(ctx context.Context, h model.Host) error {
	*r.calls = append(*r.calls, "registry.put")
	if r.put != nil {
		if err := r.put(ctx); err != nil {
			return err
		}
	}
	return r.memory.Put(ctx, h)
}

func (r *fallbackRegistry) Delete(ctx context.Context, id string) error {
	*r.calls = append(*r.calls, "registry.delete")
	if r.remove != nil {
		if err := r.remove(ctx); err != nil {
			return err
		}
	}
	return r.memory.Delete(ctx, id)
}

type fallbackSecrets struct {
	memory *credentials.Memory
	calls  *[]string
	get    func(context.Context) error
	set    func(context.Context, string) error
	remove func(context.Context) error
}

func (s *fallbackSecrets) Get(ctx context.Context, id string) (string, error) {
	*s.calls = append(*s.calls, "secrets.get")
	if s.get != nil {
		if err := s.get(ctx); err != nil {
			return "", err
		}
	}
	return s.memory.Get(ctx, id)
}

func (s *fallbackSecrets) Set(ctx context.Context, id, value string) error {
	*s.calls = append(*s.calls, "secrets.set")
	if s.set != nil {
		if err := s.set(ctx, value); err != nil {
			return err
		}
	}
	return s.memory.Set(ctx, id, value)
}

func (s *fallbackSecrets) Delete(ctx context.Context, id string) error {
	*s.calls = append(*s.calls, "secrets.delete")
	if s.remove != nil {
		if err := s.remove(ctx); err != nil {
			return err
		}
	}
	return s.memory.Delete(ctx, id)
}

func TestHostSeparateWriteFallbackFailures(t *testing.T) {
	for _, tc := range []struct {
		name        string
		remove      bool
		clear       bool
		failure     string
		cancel      bool
		rollbackErr bool
		calls       []string
	}{
		{name: "update secret read", failure: "get", calls: []string{"secrets.get"}},
		{name: "update secret set", failure: "set", calls: []string{"secrets.get", "secrets.set"}},
		{name: "update secret clear", clear: true, failure: "secret-delete", calls: []string{"secrets.get", "secrets.delete"}},
		{name: "update registry put rolls back replacement", failure: "registry", calls: []string{"secrets.get", "secrets.set", "registry.put", "secrets.set"}},
		{name: "update registry put rolls back clear", clear: true, failure: "registry", calls: []string{"secrets.get", "secrets.delete", "registry.put", "secrets.set"}},
		{name: "update rollback survives cancellation", failure: "registry", cancel: true, calls: []string{"secrets.get", "secrets.set", "registry.put", "secrets.set"}},
		{name: "update rollback is best effort", failure: "registry", rollbackErr: true, calls: []string{"secrets.get", "secrets.set", "registry.put", "secrets.set"}},
		{name: "remove secret read", remove: true, failure: "get", calls: []string{"secrets.get"}},
		{name: "remove secret delete", remove: true, failure: "secret-delete", calls: []string{"secrets.get", "secrets.delete"}},
		{name: "remove registry delete rolls back secret", remove: true, failure: "registry", calls: []string{"secrets.get", "secrets.delete", "registry.delete", "secrets.set"}},
		{name: "remove rollback survives cancellation", remove: true, failure: "registry", cancel: true, calls: []string{"secrets.get", "secrets.delete", "registry.delete", "secrets.set"}},
		{name: "remove rollback is best effort", remove: true, failure: "registry", rollbackErr: true, calls: []string{"secrets.get", "secrets.delete", "registry.delete", "secrets.set"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var calls []string
			r := &fallbackRegistry{memory: registry.NewMemory(), calls: &calls}
			secrets := &fallbackSecrets{memory: credentials.NewMemory(), calls: &calls}
			if _, ok := any(r).(AtomicHostStore); ok {
				t.Fatal("fallback registry unexpectedly implements AtomicHostStore")
			}
			b := newFakeBackend()
			b.seed("one", "original")
			s, err := New(Options{Backend: b, Registry: r, Secrets: secrets})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := s.Shutdown(context.Background()); err != nil {
					t.Errorf("Shutdown: %v", err)
				}
			})
			disabled := false
			originalSecret, replacement := "original-secret", "replacement-secret"
			if _, err := s.Register(ctx, model.HostInput{ID: "one", Label: "original", Endpoint: "wss://original.example/ahp", Token: &originalSecret, Enabled: &disabled}); err != nil {
				t.Fatal(err)
			}
			if err := s.Connect(ctx, "one"); err != nil {
				t.Fatal(err)
			}
			beforeHosts := s.Hosts()
			beforeRegistry, err := r.memory.List(ctx)
			if err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			beforeEpoch := s.hosts["one"].epoch
			beforeAttempt := s.hosts["one"].attempt
			s.mu.Unlock()
			sub := s.Subscribe("", nil)
			defer sub.Close()
			calls = nil

			requestCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			failure := model.Err("persistence_failed", "injected registry or secret failure")
			fail := func(context.Context) error { return failure }
			switch tc.failure {
			case "get":
				secrets.get = fail
			case "set":
				secrets.set = func(context.Context, string) error { return failure }
			case "secret-delete":
				secrets.remove = fail
			case "registry":
				failRegistry := func(context.Context) error {
					if tc.cancel {
						cancel()
					}
					return failure
				}
				r.put, r.remove = failRegistry, failRegistry
				secrets.set = func(ctx context.Context, value string) error {
					if value == originalSecret {
						if err := ctx.Err(); err != nil {
							t.Errorf("rollback used canceled request context: %v", err)
						}
						if tc.rollbackErr {
							return model.Err("unavailable", "injected rollback failure")
						}
					}
					return nil
				}
			}
			if tc.remove {
				err = s.RemoveHost(requestCtx, "one")
			} else {
				in := model.HostInput{Label: "changed", Endpoint: "wss://changed.example/ahp", Token: &replacement}
				if tc.clear {
					in.Token = nil
					in.ClearCredential = true
				}
				var got model.Host
				got, err = s.UpdateHost(requestCtx, "one", in)
				if got != (model.Host{}) {
					t.Fatalf("failed update returned host: %+v", got)
				}
			}
			requireCode(t, err, "persistence_failed")
			if !reflect.DeepEqual(calls, tc.calls) {
				t.Fatalf("store calls = %v, want %v", calls, tc.calls)
			}
			stored, err := r.memory.List(ctx)
			if err != nil || !reflect.DeepEqual(stored, beforeRegistry) {
				t.Fatalf("registry changed after failure: %+v, %v", stored, err)
			}
			wantSecret := originalSecret
			if tc.rollbackErr {
				wantSecret = replacement
				if tc.remove {
					wantSecret = ""
				}
			}
			if got, err := secrets.memory.Get(ctx, "one"); err != nil || got != wantSecret {
				t.Fatalf("secret = %q, %v; want %q", got, err, wantSecret)
			}
			if got := s.Hosts(); !reflect.DeepEqual(got, beforeHosts) {
				t.Fatalf("failed mutation changed public host: %+v, want %+v", got, beforeHosts)
			}
			s.mu.Lock()
			epoch, attempt := s.hosts["one"].epoch, s.hosts["one"].attempt
			s.mu.Unlock()
			if epoch != beforeEpoch || attempt != beforeAttempt {
				t.Fatal("failed mutation retired the current connection")
			}
			if got := b.matching("Disconnect"); len(got) != 0 {
				t.Fatalf("failed mutation disconnected backend: %+v", got)
			}
			if got := b.matching("Connect"); len(got) != 1 {
				t.Fatalf("failed mutation reconnected backend: %+v", got)
			}
			if got := drainEvents(sub); len(got) != 0 {
				t.Fatalf("failed mutation published events: %+v", got)
			}
		})
	}
}

func TestNewDefaultsRetainSeparateMemoryStores(t *testing.T) {
	s := testService(t, newFakeBackend())
	if _, ok := s.opts.Registry.(*registry.Memory); !ok {
		t.Fatalf("default registry = %T, want *registry.Memory", s.opts.Registry)
	}
	if _, ok := s.opts.Secrets.(*credentials.Memory); !ok {
		t.Fatalf("default secrets = %T, want *credentials.Memory", s.opts.Secrets)
	}
	ctx := context.Background()
	disabled, token := false, "memory-secret"
	h, err := s.Register(ctx, model.HostInput{ID: "memory", Endpoint: "wss://memory.example/ahp", Token: &token, Enabled: &disabled})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := s.opts.Registry.List(ctx)
	if err != nil || !reflect.DeepEqual(stored, []model.Host{h}) {
		t.Fatalf("default registry did not retain host: %+v, %v", stored, err)
	}
	if got, err := s.opts.Secrets.Get(ctx, h.ID); err != nil || got != token {
		t.Fatalf("default secrets did not retain credential: %q, %v", got, err)
	}
}
