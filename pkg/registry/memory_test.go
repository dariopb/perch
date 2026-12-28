package registry_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/registry"
)

func TestMemoryRecords(t *testing.T) {
	ctx := context.Background()
	for name, store := range map[string]*registry.Memory{"new": registry.NewMemory(), "zero": {}} {
		t.Run(name, func(t *testing.T) {
			hosts, err := store.List(ctx)
			if err != nil || hosts == nil || len(hosts) != 0 {
				t.Fatalf("empty List = %v, %v", hosts, err)
			}
			if err := store.Delete(ctx, "absent"); err != nil {
				t.Fatal(err)
			}
			a := model.Host{ID: "a", Label: "Alpha", Endpoint: "wss://example.test", HasCredential: true, Enabled: true, Status: "connected", Generation: 7, ErrorCode: "unavailable", Protocol: "ahp"}
			z := model.Host{ID: "z", Label: "Zulu"}
			for _, host := range []model.Host{z, a} {
				if err := store.Put(ctx, host); err != nil {
					t.Fatal(err)
				}
			}
			// The input record and returned slices must not alias stored records.
			a.Label = "changed input"
			want := []model.Host{{ID: "a", Label: "Alpha", Endpoint: "wss://example.test", HasCredential: true, Enabled: true, Status: "connected", Generation: 7, ErrorCode: "unavailable", Protocol: "ahp"}, z}
			for i := 0; i < 20; i++ {
				hosts, err = store.List(ctx)
				if err != nil || !reflect.DeepEqual(hosts, want) {
					t.Fatalf("List = %v, %v; want %v", hosts, err, want)
				}
				hosts[0].Label = "changed output"
				hosts[1] = model.Host{}
			}
			replacement := model.Host{ID: "a", Label: "replacement"}
			if err := store.Put(ctx, replacement); err != nil {
				t.Fatal(err)
			}
			hosts, err = store.List(ctx)
			if err != nil || !reflect.DeepEqual(hosts, []model.Host{replacement, z}) {
				t.Fatalf("replacement List = %v, %v", hosts, err)
			}
			for i := 0; i < 2; i++ {
				if err := store.Delete(ctx, "a"); err != nil {
					t.Fatal(err)
				}
			}
			hosts, err = store.List(ctx)
			if err != nil || !reflect.DeepEqual(hosts, []model.Host{z}) {
				t.Fatalf("deleted List = %v, %v", hosts, err)
			}
			fresh, err := registry.NewMemory().List(ctx)
			if err != nil || len(fresh) != 0 {
				t.Fatalf("new registry shares records: %v, %v", fresh, err)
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
		store := registry.NewMemory()
		original := model.Host{ID: "host", Label: "original"}
		if err := store.Put(context.Background(), original); err != nil {
			t.Fatal(err)
		}
		if hosts, err := store.List(ctx); hosts != nil || !errors.Is(err, ctx.Err()) {
			t.Fatalf("List = %v, %v; want %v", hosts, err, ctx.Err())
		}
		for _, host := range []model.Host{{ID: "host", Label: "replacement"}, {ID: "new"}} {
			if err := store.Put(ctx, host); !errors.Is(err, ctx.Err()) {
				t.Fatalf("Put error = %v; want %v", err, ctx.Err())
			}
		}
		if err := store.Delete(ctx, "host"); !errors.Is(err, ctx.Err()) {
			t.Fatalf("Delete error = %v; want %v", err, ctx.Err())
		}
		hosts, err := store.List(context.Background())
		if err != nil || !reflect.DeepEqual(hosts, []model.Host{original}) {
			t.Fatalf("canceled operations mutated records: %v, %v", hosts, err)
		}
	}
}

func TestMemoryConcurrent(t *testing.T) {
	store := registry.NewMemory()
	ctx := context.Background()
	const workers = 16
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("host-%02d", i)
			for j := 0; j < 100; j++ {
				if err := store.Put(ctx, model.Host{ID: id, Generation: uint64(j)}); err != nil {
					t.Error(err)
				}
				hosts, err := store.List(ctx)
				if err != nil {
					t.Error(err)
				}
				for k := 1; k < len(hosts); k++ {
					if hosts[k-1].ID >= hosts[k].ID {
						t.Error("snapshot is not ordered by unique IDs")
					}
				}
				if len(hosts) > 0 {
					hosts[0].Label = "detached"
				}
				if err := store.Delete(ctx, id); err != nil {
					t.Error(err)
				}
			}
			if err := store.Put(ctx, model.Host{ID: id, Generation: 100}); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	hosts, err := store.List(ctx)
	if err != nil || len(hosts) != workers {
		t.Fatalf("final List has %d records, error %v", len(hosts), err)
	}
	for i, host := range hosts {
		if host != (model.Host{ID: fmt.Sprintf("host-%02d", i), Generation: 100}) {
			t.Fatalf("unexpected final record: %+v", host)
		}
	}
}
