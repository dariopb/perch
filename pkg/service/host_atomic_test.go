package service

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/model"
)

type atomicHostWrite struct {
	host   model.Host
	secret string
}

// Both adapters share the same transaction state, as durable adapters must.
// Direct writes deliberately fail: even a successful rollback would be a bug.
type atomicRegistry struct {
	mu                                       sync.Mutex
	hosts                                    map[string]model.Host
	secrets                                  map[string]string
	saves                                    []atomicHostWrite
	removes                                  []string
	puts, deletes, gets, sets, secretDeletes int
	failure                                  error
	getFailure                               error
	beforeSave                               func(context.Context) error
	beforeRemove                             func(context.Context) error
}

type atomicSecrets struct{ store *atomicRegistry }

var _ AtomicHostStore = (*atomicRegistry)(nil)
var _ Registry = (*atomicRegistry)(nil)
var _ SecretStore = atomicSecrets{}

func (r *atomicRegistry) List(context.Context) ([]model.Host, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []model.Host
	for _, h := range r.hosts {
		out = append(out, h)
	}
	return out, nil
}
func (r *atomicRegistry) Put(context.Context, model.Host) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.puts++
	return errors.New("unexpected Registry.Put")
}
func (r *atomicRegistry) Delete(context.Context, string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deletes++
	return errors.New("unexpected Registry.Delete")
}
func (r *atomicRegistry) SaveHost(ctx context.Context, h model.Host, secret string) error {
	r.mu.Lock()
	r.saves = append(r.saves, atomicHostWrite{h, secret})
	hook, failure := r.beforeSave, r.failure
	r.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return err
		}
	}
	if failure != nil {
		return failure
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hosts[h.ID], r.secrets[h.ID] = h, secret
	return nil
}
func (r *atomicRegistry) RemoveHost(ctx context.Context, id string) error {
	r.mu.Lock()
	r.removes = append(r.removes, id)
	hook, failure := r.beforeRemove, r.failure
	r.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return err
		}
	}
	if failure != nil {
		return failure
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.hosts, id)
	delete(r.secrets, id)
	return nil
}
func (s atomicSecrets) Get(_ context.Context, id string) (string, error) {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	s.store.gets++
	return s.store.secrets[id], s.store.getFailure
}
func (s atomicSecrets) Set(context.Context, string, string) error {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	s.store.sets++
	return errors.New("unexpected Secrets.Set")
}
func (s atomicSecrets) Delete(context.Context, string) error {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	s.store.secretDeletes++
	return errors.New("unexpected Secrets.Delete")
}

func atomicTestService(t *testing.T, existing bool) (*Service, *atomicRegistry, *fakeBackend) {
	t.Helper()
	r := &atomicRegistry{hosts: map[string]model.Host{}, secrets: map[string]string{}}
	if existing {
		r.hosts["one"] = model.Host{ID: "one", Label: "old label", Endpoint: "wss://old.example/ahp", Enabled: true, HasCredential: true}
		r.secrets["one"] = "old-token"
	}
	b := newFakeBackend()
	s, err := New(Options{Backend: b, Registry: r, Secrets: atomicSecrets{r}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.puts != 0 || r.deletes != 0 || r.sets != 0 || r.secretDeletes != 0 {
			t.Errorf("non-atomic writes: Put=%d Delete=%d Secrets.Set=%d Secrets.Delete=%d", r.puts, r.deletes, r.sets, r.secretDeletes)
		}
	})
	return s, r, b
}

func TestAtomicHostFailureDoesNotPublishOrRetire(t *testing.T) {
	for _, operation := range []string{"register", "replace", "clear", "remove"} {
		t.Run(operation, func(t *testing.T) {
			s, r, b := atomicTestService(t, operation != "register")
			if operation != "register" {
				if err := s.Connect(context.Background(), "one"); err != nil {
					t.Fatal(err)
				}
			}
			before := s.Hosts()
			s.mu.Lock()
			state := s.hosts["one"]
			var epoch uint64
			var attemptBefore *attempt
			if state != nil {
				epoch, attemptBefore = state.epoch, state.attempt
			}
			s.mu.Unlock()
			sub := s.Subscribe("", nil)
			defer sub.Close()
			r.mu.Lock()
			r.failure = model.Err("persistence_failed", "disk /private/store.json old-token new-token")
			gets := r.gets
			r.mu.Unlock()
			token := "new-token"
			in := model.HostInput{ID: "one", Label: "new label", Endpoint: "wss://new.example/ahp", Token: &token}
			var err error
			switch operation {
			case "register":
				_, err = s.Register(context.Background(), in)
			case "replace":
				_, err = s.UpdateHost(context.Background(), "one", in)
			case "clear":
				in.Token, in.ClearCredential = nil, true
				_, err = s.UpdateHost(context.Background(), "one", in)
			case "remove":
				err = s.RemoveHost(context.Background(), "one")
			}
			requireCode(t, err, "persistence_failed")
			if err.Error() != "Host persistence failed" {
				t.Fatalf("unsafe or unstable error: %v", err)
			}
			if !reflect.DeepEqual(s.Hosts(), before) {
				t.Fatalf("failed commit changed public hosts: %+v", s.Hosts())
			}
			s.mu.Lock()
			unchanged := s.hosts["one"] == state && (state == nil || state.epoch == epoch && state.attempt == attemptBefore)
			s.mu.Unlock()
			if !unchanged {
				t.Fatal("failed commit retired the active host")
			}
			if len(b.matching("Disconnect")) != 0 || len(b.matching("Connect")) != len(before) {
				t.Fatal("failed commit changed backend connection")
			}
			select {
			case e := <-sub.C:
				t.Fatalf("phantom event: %+v", e)
			default:
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			if operation == "register" {
				if len(r.hosts) != 0 || len(r.secrets) != 0 {
					t.Fatal("failed registration persisted")
				}
			} else if r.hosts["one"].Label != "old label" || r.secrets["one"] != "old-token" {
				t.Fatal("failure changed stored host/credential")
			}
			if operation == "remove" {
				if len(r.removes) != 1 || r.removes[0] != "one" || len(r.saves) != 0 || r.gets != gets {
					t.Fatal("remove must be one transaction without reading secrets")
				}
			} else if len(r.saves) != 1 || len(r.removes) != 0 {
				t.Fatal("save must be exactly one transaction")
			}
		})
	}
}

func TestAtomicHostCompleteTransactions(t *testing.T) {
	s, r, b := atomicTestService(t, false)
	ctx := context.Background()
	disabled := false
	first := "first-token"
	in := model.HostInput{ID: "one", Label: "first", Endpoint: "wss://example/ahp?region=west&TOKEN=" + first, Enabled: &disabled}
	h, err := s.Register(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	want := model.Host{ID: "one", Label: "first", Endpoint: "wss://example/ahp?region=west", Enabled: false, HasCredential: true, Status: "disconnected"}
	if h != want {
		t.Fatalf("host = %+v, want %+v", h, want)
	}
	writes := []atomicHostWrite{{want, first}}
	for _, change := range []string{"replace", "preserve", "clear"} {
		in.Endpoint, in.Label = "wss://replacement.example/ahp", change
		in.Token, in.ClearCredential = nil, false
		secret := "replacement-token"
		if change == "replace" {
			in.Token = &secret
		}
		if change == "clear" {
			in.ClearCredential, secret = true, ""
		}
		h, err = s.UpdateHost(ctx, "one", in)
		if err != nil {
			t.Fatal(err)
		}
		want.Label, want.Endpoint, want.HasCredential = change, in.Endpoint, secret != ""
		if h != want {
			t.Fatalf("%s host = %+v, want %+v", change, h, want)
		}
		writes = append(writes, atomicHostWrite{want, secret})
	}
	r.mu.Lock()
	if !reflect.DeepEqual(r.saves, writes) {
		t.Errorf("complete transactions = %+v, want %+v", r.saves, writes)
	}
	if r.hosts["one"] != want || r.secrets["one"] != "" {
		t.Error("store did not replace complete record")
	}
	// Atomic removal must not need a credential read even if reads now fail.
	r.getFailure = errors.New("private credential read failure")
	r.mu.Unlock()
	if err := s.RemoveHost(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	if len(s.Hosts()) != 0 {
		t.Fatal("successful removal retained host")
	}
	r.mu.Lock()
	if !reflect.DeepEqual(r.removes, []string{"one"}) || len(r.hosts) != 0 || len(r.secrets) != 0 {
		t.Error("remove did not commit exactly once")
	}
	r.mu.Unlock()
	if len(b.matching("Connect")) != 0 {
		t.Fatal("disabled host autoconnected")
	}
}

func TestAtomicCommitPrecedesPublicationAndBackendChanges(t *testing.T) {
	for _, remove := range []bool{false, true} {
		t.Run(fmt.Sprint("remove=", remove), func(t *testing.T) {
			s, r, b := atomicTestService(t, true)
			if err := s.Connect(context.Background(), "one"); err != nil {
				t.Fatal(err)
			}
			before := s.Hosts()
			sub := s.Subscribe("", nil)
			defer sub.Close()
			hook := func(context.Context) error {
				if !reflect.DeepEqual(s.Hosts(), before) {
					t.Error("published before durable commit")
				}
				if len(b.matching("Disconnect")) != 0 || len(b.matching("Connect")) != 1 {
					t.Error("backend changed before durable commit")
				}
				select {
				case e := <-sub.C:
					t.Errorf("event before commit: %+v", e)
				default:
				}
				return nil
			}
			r.mu.Lock()
			r.beforeSave, r.beforeRemove = hook, hook
			r.mu.Unlock()
			if remove {
				if err := s.RemoveHost(context.Background(), "one"); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := s.UpdateHost(context.Background(), "one", model.HostInput{Label: "replacement", Endpoint: "wss://new.example/ahp"}); err != nil {
					t.Fatal(err)
				}
				deadline := time.Now().Add(3 * time.Second)
				for s.Hosts()[0].Status != "connected" {
					if time.Now().After(deadline) {
						t.Fatal("committed replacement did not autoconnect")
					}
					time.Sleep(time.Millisecond)
				}
				calls := b.matching("Connect")
				if len(calls) != 2 || calls[1].uri != "wss://new.example/ahp" || calls[1].token != "old-token" {
					t.Fatalf("replacement did not use committed endpoint and credential: %+v", calls)
				}
			}
			if len(b.matching("Disconnect")) != 1 {
				t.Fatal("successful commit did not retire backend")
			}
			select {
			case <-sub.C:
			default:
				t.Fatal("successful commit did not publish")
			}
		})
	}
}

func TestAtomicTransactionsCancellationAndShutdown(t *testing.T) {
	for _, remove := range []bool{false, true} {
		t.Run(fmt.Sprint("remove=", remove), func(t *testing.T) {
			s, r, _ := atomicTestService(t, true)
			entered := make(chan struct{})
			hook := func(ctx context.Context) error { close(entered); <-ctx.Done(); return ctx.Err() }
			r.mu.Lock()
			r.beforeSave, r.beforeRemove = hook, hook
			r.mu.Unlock()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			results := make(chan error, 4)
			go func() {
				if remove {
					results <- s.RemoveHost(ctx, "one")
					return
				}
				_, err := s.UpdateHost(ctx, "one", model.HostInput{Endpoint: "wss://new.example/ahp"})
				results <- err
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("transaction never started")
			}
			// These calls all contend for configMu, with unrelated request contexts.
			canceled, stop := context.WithCancel(context.Background())
			stop()
			go func() {
				_, err := s.UpdateHost(canceled, "one", model.HostInput{Endpoint: "wss://other.example/ahp"})
				results <- err
			}()
			go func() { results <- s.Connect(context.Background(), "one") }()
			go func() { results <- s.Shutdown(context.Background()) }()
			// Shutdown cancels the service lifetime before waiting for configMu.
			select {
			case <-s.ctx.Done():
			case <-time.After(3 * time.Second):
				t.Fatal("shutdown did not start")
			}
			// Persistence is request-scoped, not service-lifetime-scoped.
			cancel()
			for i := 0; i < 4; i++ {
				select {
				case <-results:
				case <-time.After(3 * time.Second):
					t.Fatal("transaction/Connect/Shutdown deadlock")
				}
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			if len(r.saves)+len(r.removes) != 1 || r.secrets["one"] != "old-token" || r.hosts["one"].Label != "old label" {
				t.Fatal("canceled transaction or queued request mutated storage")
			}
		})
	}
}

func TestSafePersistenceError(t *testing.T) {
	private := "disk /private/path token-secret"
	err := safe(fmt.Errorf("wrapped: %w", model.Err("persistence_failed", private)))
	requireCode(t, err, "persistence_failed")
	if err.Error() != "Host persistence failed" {
		t.Fatalf("unsafe error: %v", err)
	}
	if raw := safe(errors.New(private)); strings.Contains(raw.Error(), private) || strings.Contains(raw.Error(), "/private") {
		t.Fatalf("raw disk error leaked: %v", raw)
	}
}
