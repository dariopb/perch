package service

import (
	"context"
	"strings"
	"time"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// FetchTurns is a scoped history read, not a model turn or replayed action.
// The host publishes chat/turnsLoaded before replying; the SDK reducer owns
// ordering/deduplication. Return that authoritative state rather than inventing
// a page from fetchTurns' empty result. Read-only child chats are supported.
func (s *Service) FetchTurns(ctx context.Context, host, session, chat, cursor string) (model.Chat, error) {
	if cursor == "" || len(cursor) > 4096 || strings.ContainsAny(cursor, "\r\n\x00") {
		return model.Chat{}, model.Err("invalid_request", "A valid older-history cursor is required")
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	request, cancel := s.requestContext(ctx)
	defer cancel()
	before, err := s.Chat(request, host, session, chat)
	if err != nil {
		return model.Chat{}, err
	}
	if before.Stale {
		return model.Chat{}, model.Err("host_unavailable", "Chat state is stale")
	}
	s.mu.Lock()
	h, err := s.availableLocked(host)
	if err != nil {
		s.unlockAndEmit()
		return model.Chat{}, err
	}
	generation, epoch := h.host.Generation, h.epoch
	s.unlockAndEmit()
	var result ahptypes.FetchTurnsResult
	if err := s.opts.Backend.Request(request, host, "fetchTurns", &ahptypes.FetchTurnsParams{Channel: ahptypes.URI(before.URI), Cursor: &cursor}, &result); err != nil {
		return model.Chat{}, safe(err)
	}
	currentCursor := before.TurnsNextCursor != nil && *before.TurnsNextCursor == cursor
	for {
		s.mu.Lock()
		current := s.hosts[host]
		valid := current == h && h.epoch == epoch && h.host.Generation == generation && h.host.Status == "connected"
		s.unlockAndEmit()
		if !valid {
			return model.Chat{}, model.Err("host_unavailable", "Host changed while loading older history")
		}
		next, err := s.Chat(request, host, session, chat)
		if err != nil {
			return model.Chat{}, err
		}
		if next.Stale {
			return model.Chat{}, model.Err("host_unavailable", "History state is stale")
		}
		if !currentCursor || next.TurnsNextCursor == nil || *next.TurnsNextCursor != cursor {
			return next, nil
		}
		// Transport ingress and RPC completion are separate actor queues. Wait
		// for the promised reducer commit if the completion won that race.
		select {
		case <-request.Done():
			return model.Chat{}, model.Err("timeout", "Older history was not confirmed; refresh before retrying")
		case <-time.After(20 * time.Millisecond):
		}
	}
}
