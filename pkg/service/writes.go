package service

import (
	"context"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// A backend routes by host ID, so serialize writes with endpoint/secret
// replacement. Otherwise a validated old-host resource could be dispatched to
// a newly registered endpoint under the same ID. This is the configuration
// transaction lock, never the state commit lock; callbacks remain unblocked.
func (s *Service) validWrite(ctx context.Context, e *operationEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.unlockAndEmit()
	h, err := s.availableLocked(e.op.HostID)
	if err != nil {
		return err
	}
	if h.epoch != e.epoch || h.host.Generation != e.op.Generation || e.op.State != "pending" {
		return model.Err("host_unavailable", "Host changed before delivery")
	}
	return nil
}
func (s *Service) requestOperation(ctx context.Context, e *operationEntry, method string, params, out any) error {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	return s.requestOperationLocked(ctx, e, method, params, out)
}

// Caller holds configMu across fresh capability validation and delivery.
func (s *Service) requestOperationLocked(ctx context.Context, e *operationEntry, method string, params, out any) error {
	if err := s.validWrite(ctx, e); err != nil {
		return err
	}
	return s.opts.Backend.Request(ctx, e.op.HostID, method, params, out)
}
func (s *Service) dispatchOperation(ctx context.Context, e *operationEntry, channel string, action ahptypes.StateAction) (DispatchResult, error) {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	if err := s.validWrite(ctx, e); err != nil {
		return DispatchResult{}, err
	}
	return s.opts.Backend.Dispatch(ctx, e.op.HostID, channel, action)
}
