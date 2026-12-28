package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"strings"
	"time"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const maxOperations = 1024

// Execute reserves idempotency before reads or writes. Accepted work is owned
// by the service context, not the lifetime of its initiating HTTP request.
func (s *Service) Execute(ctx context.Context, c model.Command) (model.Operation, error) {
	if err := ctx.Err(); err != nil {
		return model.Operation{}, safe(err)
	}
	if len(c.Principal) > 256 || len(c.IdempotencyKey) > 256 || strings.ContainsAny(c.Principal+c.IdempotencyKey, "\x00\r\n") {
		return model.Operation{}, model.Err("invalid_request", "Invalid command identity")
	}
	if len(c.Body) > 1<<20 {
		return model.Operation{}, model.Err("invalid_request", "Command body is too large")
	}
	tokenDecoder := json.NewDecoder(strings.NewReader(string(c.Body)))
	tokenDecoder.UseNumber()
	if err := commandTokens(tokenDecoder, 0); err != nil {
		return model.Operation{}, err
	}
	if _, err := tokenDecoder.Token(); err != io.EOF {
		return model.Operation{}, commandInvalid("Trailing JSON data")
	}
	// JSON canonicalization makes whitespace and object-key ordering irrelevant.
	var value any
	decoder := json.NewDecoder(strings.NewReader(string(c.Body)))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return model.Operation{}, commandInvalid("Invalid JSON body")
	}
	canonical, _ := json.Marshal(value)
	hashBytes, _ := json.Marshal(struct {
		Kind, Host, Session, Chat, Target string
		Body                              json.RawMessage
	}{c.Kind, c.HostID, c.Session, c.Chat, c.Target, canonical})
	hash := sha256.Sum256(hashBytes)
	key := ""
	if c.IdempotencyKey != "" {
		raw, _ := json.Marshal([]string{c.Principal, c.IdempotencyKey})
		key = string(raw)
	}
	s.mu.Lock()
	if s.closed {
		s.unlockAndEmit()
		return model.Operation{}, model.Err("host_unavailable", "Service stopped")
	}
	if key != "" {
		if id, ok := s.keys[key]; ok {
			e := s.operations[id]
			if e.hash != hash {
				s.unlockAndEmit()
				return model.Operation{}, model.Err("conflict", "Idempotency key was reused for a different command")
			}
			done := e.done
			s.unlockAndEmit()
			select {
			case <-done:
				s.mu.Lock()
				op, err := e.op, e.err
				s.unlockAndEmit()
				return op, err
			case <-ctx.Done():
				return model.Operation{}, safe(ctx.Err())
			}
		}
	}
	if _, err := s.availableLocked(c.HostID); err != nil {
		s.unlockAndEmit()
		return model.Operation{}, err
	}
	if len(s.operations) >= maxOperations {
		evicted := false
		for i, id := range s.order {
			e := s.operations[id]
			if e.op.State != "pending" && !e.preparing && !e.active {
				delete(s.operations, id)
				if e.key != "" {
					delete(s.keys, e.key)
				}
				s.order = append(s.order[:i], s.order[i+1:]...)
				evicted = true
				break
			}
		}
		if !evicted {
			s.unlockAndEmit()
			return model.Operation{}, model.Err("limit_exceeded", "Too many pending operations")
		}
	}
	now := time.Now().UTC()
	lifetime, stop := context.WithCancel(s.operationContext(ctx))
	e := &operationEntry{op: model.Operation{ID: model.NewID(), Principal: c.Principal, Kind: c.Kind, HostID: c.HostID, Session: c.Session, Chat: c.Chat, Target: c.Target, State: "pending", CreatedAt: now, UpdatedAt: now, Generation: s.hosts[c.HostID].host.Generation}, key: key, hash: hash, done: make(chan struct{}), ctx: lifetime, cancel: stop, correlations: map[correlation]bool{}, early: map[correlation]bool{}, dispatching: true, preparing: true, epoch: s.hosts[c.HostID].epoch, settled: make(chan struct{})}
	s.operations[e.op.ID] = e
	if key != "" {
		s.keys[key] = e.op.ID
	}
	s.order = append(s.order, e.op.ID)
	s.unlockAndEmit()
	request, cancel := context.WithTimeout(e.ctx, s.opts.RequestTimeout)
	p, err := s.prepare(request, c)
	cancel()
	s.mu.Lock()
	if err != nil {
		e.err = safe(err)
		s.finishLocked(e, "failed", model.ErrorCode(e.err))
	} else if e.op.State != "pending" {
		e.err = model.Err("host_unavailable", "Host changed during validation")
	} else {
		e.channel = p.channel
		e.active = true
		if p.session != "" {
			e.op.Session = p.session
		}
		if p.target != "" {
			e.op.Target = p.target
		}
		s.publishLocked("operation.updated", e.op.HostID, e.op.Session, e.op.Principal, e.op)
	}
	e.preparing = false
	close(e.done)
	op, err := e.op, e.err
	s.unlockAndEmit()
	if err != nil {
		e.cancel()
		return op, err
	}
	go s.perform(e, p)
	return op, nil
}
func (s *Service) Operation(principal, id string) (model.Operation, error) {
	s.mu.Lock()
	defer s.unlockAndEmit()
	e := s.operations[id]
	if e == nil || e.op.Principal != principal {
		return model.Operation{}, model.Err("not_found", "Operation not found")
	}
	return e.op, nil
}
func (s *Service) perform(e *operationEntry, p prepared) {
	defer func() { e.cancel(); s.mu.Lock(); e.active = false; s.unlockAndEmit() }()
	ctx, cancel := context.WithTimeout(e.ctx, s.opts.OperationTimeout)
	defer cancel()
	ctx, span := s.obs.Start(ctx, e.op.Kind, e.op.HostID)
	defer span.End()
	// Prevent writes if configuration changed while preparation was reading.
	s.mu.Lock()
	e.observationCtx = ctx
	h, err := s.availableLocked(e.op.HostID)
	valid := err == nil && h.epoch == e.epoch && h.host.Generation == e.op.Generation && e.op.State == "pending"
	s.unlockAndEmit()
	if !valid {
		s.mu.Lock()
		s.finishLocked(e, "unknown", "host_unavailable")
		s.unlockAndEmit()
		return
	}
	if p.inference != nil {
		backend := s.opts.Backend.(InferenceBackend)
		if err := backend.ConfigureInference(ctx, e.op.HostID, p.channel, *p.inference); err != nil {
			s.workError(e, err)
			return
		}
		// The management API confirms a running configuration commit. AHP
		// session/metaChanged (or this read) supplies the authoritative labels.
		_, _ = s.Session(ctx, e.op.HostID, e.op.Session)
		s.mu.Lock()
		current := s.hosts[e.op.HostID]
		if e.op.State == "pending" {
			if current == h && h.epoch == e.epoch && h.host.Generation == e.op.Generation {
				s.finishLocked(e, "confirmed", "")
			} else {
				s.finishLocked(e, "unknown", "host_unavailable")
			}
		}
		s.unlockAndEmit()
		return
	}
	if p.change != nil {
		// Revalidate immediately before invocation. Never retry an invocation.
		s.configMu.Lock()
		current, checkErr := s.prepareChange(ctx, model.Command{HostID: e.op.HostID, Session: e.op.Session}, p.change)
		if checkErr != nil {
			s.configMu.Unlock()
			s.workError(e, checkErr)
			return
		}
		var result ahptypes.InvokeChangesetOperationResult
		err := s.requestOperationLocked(ctx, e, current.method, current.params, &result)
		s.configMu.Unlock()
		if err != nil {
			s.workError(e, err)
			return
		}
		// An RPC success means accepted, not completed. Confirm only after
		// authoritative removal of the reviewed file(s); otherwise reconcile.
		for {
			v, readErr := s.Changes(ctx, e.op.HostID, e.op.Session, *p.change)
			if readErr == nil {
				failed := v.State.Status == ahptypes.ChangesetStatusError
				for _, op := range v.State.Operations {
					if op.Id == p.change.Operation && op.Status == ahptypes.ChangesetOperationStatusError {
						failed = true
					}
				}
				remaining := len(v.State.Files) > 0
				if p.change.File != "" {
					remaining = false
					for _, f := range v.State.Files {
						if f.Id == p.change.File {
							remaining = true
						}
					}
				}
				if failed || !remaining {
					s.mu.Lock()
					if failed {
						s.finishLocked(e, "failed", "upstream_error")
					} else {
						s.finishLocked(e, "confirmed", "")
					}
					s.unlockAndEmit()
					return
				}
			}
			select {
			case <-ctx.Done():
				s.workError(e, ctx.Err())
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	if p.method != "" {
		var out struct{}
		err = s.requestOperation(ctx, e, p.method, p.params, &out)
		if err != nil {
			s.workError(e, err)
			return
		}
		if p.method == "createSession" {
			// Readiness is authoritative state, not createSession's empty RPC result.
			for {
				v, readErr := s.Session(ctx, e.op.HostID, e.op.Session)
				if readErr == nil && v.Lifecycle == ahptypes.SessionLifecycleFailed {
					s.mu.Lock()
					s.finishLocked(e, "failed", "upstream_error")
					s.unlockAndEmit()
					return
				}
				if readErr == nil && v.Lifecycle == ahptypes.SessionLifecycleReady && !v.Stale {
					break
				}
				select {
				case <-ctx.Done():
					s.workError(e, ctx.Err())
					return
				case <-time.After(25 * time.Millisecond):
				}
			}
			if p.title != "" {
				p.actions = []ahptypes.StateAction{{Value: &ahptypes.SessionTitleChangedAction{Type: ahptypes.ActionTypeSessionTitleChanged, Title: p.title}}}
			}
		} else {
			s.mu.Lock()
			s.finishLocked(e, "confirmed", "")
			s.unlockAndEmit()
			return
		}
	}
	for _, action := range p.actions {
		s.mu.Lock()
		if e.op.State != "pending" {
			s.unlockAndEmit()
			return
		}
		e.dispatching = true
		s.unlockAndEmit()
		result, err := s.dispatchOperation(ctx, e, p.channel, action)
		if err != nil {
			s.workError(e, err)
			return
		}
		s.mu.Lock()
		k := correlation{e.op.HostID, result.Generation, result.ClientID, result.ClientSeq}
		if result.Generation != e.op.Generation || result.ClientID == "" || result.ClientSeq < 1 {
			s.finishLocked(e, "unknown", "host_unavailable")
			s.unlockAndEmit()
			return
		}
		e.op.ClientID = result.ClientID
		e.op.ClientSeq = result.ClientSeq
		e.correlations[k] = false
		if rejection, ok := e.early[k]; ok {
			if rejection {
				s.finishLocked(e, "failed", "upstream_rejected")
			} else {
				e.correlations[k] = true
			}
		}
		s.unlockAndEmit()
	}
	s.mu.Lock()
	e.dispatching = false
	if len(p.actions) == 0 {
		s.finishLocked(e, "confirmed", "")
	} else {
		s.confirmIfAckedLocked(e)
	}
	s.unlockAndEmit()
	select {
	case <-e.settled:
		return
	case <-ctx.Done():
		s.mu.Lock()
		if e.op.State == "pending" {
			s.finishLocked(e, "unknown", "timeout")
		}
		s.unlockAndEmit()
	case <-s.ctx.Done():
	}
}
func (s *Service) workError(e *operationEntry, err error) {
	state := "failed"
	code := model.ErrorCode(safe(err))
	if code == "timeout" || code == "host_unavailable" {
		state = "unknown"
	}
	s.mu.Lock()
	s.finishLocked(e, state, code)
	s.unlockAndEmit()
}
func (s *Service) finishLocked(e *operationEntry, state, code string) {
	if e.op.State == "confirmed" || e.op.State == "failed" {
		return
	}
	if e.op.State == "unknown" && state == "unknown" {
		return
	}
	if e.op.State == state && e.op.ErrorCode == code {
		return
	}
	e.settleOnce.Do(func() { close(e.settled) })
	e.op.State = state
	e.op.ErrorCode = code
	e.op.UpdatedAt = time.Now().UTC()
	s.publishLocked("operation.updated", e.op.HostID, e.op.Session, e.op.Principal, e.op)
	s.pendingTransitions = append(s.pendingTransitions, transition{
		ctx: operationObservationContext(e), name: "operation." + state,
		attrs: []any{"host_id", e.op.HostID, "operation_id", e.op.ID, "error_code", code},
	})
}
func (s *Service) confirmIfAckedLocked(e *operationEntry) {
	if e.dispatching || len(e.correlations) == 0 {
		return
	}
	for _, acked := range e.correlations {
		if !acked {
			return
		}
	}
	s.finishLocked(e, "confirmed", "")
}
func (s *Service) ackLocked(host string, generation uint64, env *ahptypes.ActionEnvelope) {
	if env.Origin == nil {
		return
	} // Missing origin is never assumed to mean our write.
	k := correlation{host, generation, env.Origin.ClientId, env.Origin.ClientSeq}
	for _, e := range s.operations {
		if e.op.HostID != host || e.op.Generation != generation || e.channel != string(env.Channel) || s.hosts[host] == nil || s.hosts[host].epoch != e.epoch || e.op.State == "failed" || e.op.State == "confirmed" {
			continue
		}
		if e.op.State == "unknown" && e.op.ErrorCode == "host_unavailable" {
			continue // invalidated lifetimes cannot be confirmed by retired delivery
		}
		if _, ok := e.correlations[k]; ok {
			if env.RejectionReason != nil {
				s.finishLocked(e, "failed", "upstream_rejected")
			} else {
				e.correlations[k] = true
				s.confirmIfAckedLocked(e)
			}
		} else if e.dispatching && len(e.early) < 64 {
			// A duplicate success must never erase an authoritative rejection.
			e.early[k] = e.early[k] || env.RejectionReason != nil
		}
	}
}
func (s *Service) creationReadyLocked(host string, p model.Session) {
	for _, e := range s.operations {
		h := s.hosts[host]
		if h != nil && h.epoch == e.epoch && h.host.Generation == e.op.Generation && e.op.State == "pending" && e.op.HostID == host && e.op.Session == p.Handle && e.op.Kind == "session.create" && !p.Stale {
			e.ready = p.Lifecycle == ahptypes.SessionLifecycleReady
			if p.Lifecycle == ahptypes.SessionLifecycleFailed {
				s.finishLocked(e, "failed", "upstream_error")
			}
		}
	}
}
func (s *Service) invalidateOperationsLocked(host string) {
	for _, e := range s.operations {
		if e.op.HostID == host && e.op.State == "pending" {
			s.finishLocked(e, "unknown", "host_unavailable")
			e.cancel()
		}
	}
}
