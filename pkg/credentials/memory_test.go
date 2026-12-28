package credentials_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/credentials"
)

func TestMemorySecrets(t *testing.T) {
	ctx := context.Background()
	for name, store := range map[string]*credentials.Memory{"new": credentials.NewMemory(), "zero": {}} {
		t.Run(name, func(t *testing.T) {
			if got, err := store.Get(ctx, "absent"); got != "" || err != nil {
				t.Fatalf("missing Get = %q, %v", got, err)
			}
			if err := store.Delete(ctx, "absent"); err != nil {
				t.Fatal(err)
			}
			if err := store.Set(ctx, "other", "other-token"); err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{"first", "  replacement\n", "", "last"} {
				if err := store.Set(ctx, "host", secret); err != nil {
					t.Fatal(err)
				}
				if got, err := store.Get(ctx, "host"); got != secret || err != nil {
					t.Fatalf("Get did not preserve the secret verbatim, error %v", err)
				}
			}
			for i := 0; i < 2; i++ {
				if err := store.Delete(ctx, "host"); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := store.Get(ctx, "host"); got != "" || err != nil {
				t.Fatalf("deleted Get is not empty, error %v", err)
			}
			if got, err := store.Get(ctx, "other"); got != "other-token" || err != nil {
				t.Fatalf("another host's secret changed, error %v", err)
			}
			if got, err := credentials.NewMemory().Get(ctx, "other"); got != "" || err != nil {
				t.Fatalf("new store shares secrets, error %v", err)
			}
		})
	}
}

func TestMemoryContextErrors(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelDeadline := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelDeadline()
	for _, ctx := range []context.Context{canceled, expired} {
		store := credentials.NewMemory()
		if err := store.Set(context.Background(), "host", "original"); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"host", "absent"} {
			if got, err := store.Get(ctx, id); got != "" || !errors.Is(err, ctx.Err()) {
				t.Fatalf("Get must return no secret and %v; error %v", ctx.Err(), err)
			}
			if err := store.Set(ctx, id, "replacement"); !errors.Is(err, ctx.Err()) {
				t.Fatalf("Set error = %v; want %v", err, ctx.Err())
			}
			if err := store.Delete(ctx, id); !errors.Is(err, ctx.Err()) {
				t.Fatalf("Delete error = %v; want %v", err, ctx.Err())
			}
		}
		if got, err := store.Get(context.Background(), "host"); got != "original" || err != nil {
			t.Fatalf("canceled operations changed the secret, error %v", err)
		}
		if got, err := store.Get(context.Background(), "absent"); got != "" || err != nil {
			t.Fatalf("canceled Set inserted a secret, error %v", err)
		}
	}
}

func TestMemoryConcurrent(t *testing.T) {
	store := credentials.NewMemory()
	ctx := context.Background()
	const workers = 16
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("host-%02d", i)
			for j := 0; j < 100; j++ {
				secret := fmt.Sprintf("token-%d-%d", i, j)
				if err := store.Set(ctx, id, secret); err != nil {
					t.Error(err)
				}
				if got, err := store.Get(ctx, id); got != secret || err != nil {
					t.Errorf("concurrent Get mismatch, error %v", err)
				}
				// Also contend on one key; its value depends on operation order.
				if err := store.Set(ctx, "shared", secret); err != nil {
					t.Error(err)
				}
				if _, err := store.Get(ctx, "shared"); err != nil {
					t.Error(err)
				}
				for _, key := range []string{id, "shared"} {
					if err := store.Delete(ctx, key); err != nil {
						t.Error(err)
					}
				}
				if got, err := store.Get(ctx, id); got != "" || err != nil {
					t.Errorf("concurrent Delete mismatch, error %v", err)
				}
			}
			if err := store.Set(ctx, id, "final"); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	for i := 0; i < workers; i++ {
		if got, err := store.Get(ctx, fmt.Sprintf("host-%02d", i)); got != "final" || err != nil {
			t.Fatalf("unexpected final secret, error %v", err)
		}
	}
}
