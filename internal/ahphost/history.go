package ahphost

import (
	"context"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type historyBackend interface {
	FetchTurns(context.Context, ahptypes.FetchTurnsParams) error
}

// Read durable history outside the host lock and connection read loop. Live
// actions can continue while an older page is fetched; publication is performed
// by the backend before the fetchTurns RPC response is queued.
func (h *Host) handleFetchTurns(c *Conn, req *inbound) {
	h.mu.Lock()
	p, err := decode[ahptypes.FetchTurnsParams](req.Params)
	if err == nil && c.clientID == "" {
		err = Errorf(ahptypes.ErrorCodeInvalidRequest, "initialize or reconnect must be the first request")
	}
	if err == nil && KindOf(p.Channel) != KindChat {
		err = invalidParams("fetchTurns requires a chat channel")
	}
	if err == nil && h.chats[p.Channel] == nil {
		err = Errorf(ahptypes.ErrorCodeNotFound, "Chat not found")
	}
	if err == nil {
		if _, ok := c.subs[p.Channel]; !ok {
			err = Errorf(ahptypes.ErrorCodePermissionDenied, "Subscribe to the chat before fetching history")
		}
	}
	backend, ok := h.backend.(historyBackend)
	if err == nil && !ok {
		err = methodNotFound("fetchTurns")
	}
	if err != nil {
		h.respondLocked(c, req.ID, nil, err)
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		go func() {
			select {
			case <-c.closed:
				cancel()
			case <-ctx.Done():
			}
		}()
		err := backend.FetchTurns(ctx, p)
		h.mu.Lock()
		defer h.mu.Unlock()
		h.respondLocked(c, req.ID, ahptypes.FetchTurnsResult{}, err)
	}()
}
