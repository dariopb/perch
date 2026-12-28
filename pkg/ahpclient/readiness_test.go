package ahpclient

import (
	"errors"
	"sync"
	"testing"
)

func TestReadinessResultIsImmutableAcrossRecoveryAndRetirement(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first error
	}{
		{"success", nil},
		{"failure", errProtocol},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &host{b: New(Options{}), ready: make(chan struct{})}
			h.finishReady(tc.first)
			<-h.ready
			var wg sync.WaitGroup
			for i := 0; i < 50; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					h.finishReady(unavailable())
					h.finishReady(nil)
				}()
			}
			wg.Wait()
			h.b.mu.Lock()
			got := h.readyErr
			h.b.mu.Unlock()
			if !errors.Is(got, tc.first) {
				t.Fatalf("readiness changed from %v to %v", tc.first, got)
			}
		})
	}
}
