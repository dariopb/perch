package ahpclient

import (
	"context"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
)

// awaitRPC keeps notification reduction on the actor while network work runs
// elsewhere. Use only for operations not replacing resource snapshots: a
// subscribe must install its checkpoint before queued actions are consumed.
// Calls remain serialized during reconciliation; public Request has separate
// bounded workers and actor-committed completions instead.
func (h *host) awaitRPC(ctx context.Context, run func(*ahp.Client) error) error {
	client := h.client
	done := make(chan error, 1)
	h.b.wg.Add(1)
	go func() {
		defer h.b.wg.Done()
		done <- run(client)
	}()
	for {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-client.Done():
			return client.Err()
		case n := <-h.ingress:
			h.pending = append(h.pending, n)
			if err := h.drain(); err != nil {
				return err
			}
		}
	}
}
