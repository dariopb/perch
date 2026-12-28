package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"reflect"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Records contain only scoped identifiers and allowlisted states. Emission must
// happen after the commit lock is released, including operation completions.
type transition struct {
	ctx   context.Context
	name  string
	attrs []any
}

func (s *Service) emitTransitions(records []transition) {
	for _, r := range records {
		ctx := r.ctx
		if ctx == nil {
			ctx = s.ctx
		}
		options := []trace.SpanStartOption{trace.WithNewRoot()}
		if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
			options = append(options, trace.WithLinks(trace.Link{SpanContext: sc}))
		}
		attrs := make([]attribute.KeyValue, 0, len(r.attrs)/2)
		for i := 0; i+1 < len(r.attrs); i += 2 {
			key := r.attrs[i].(string)
			switch v := r.attrs[i+1].(type) {
			case string:
				attrs = append(attrs, attribute.String(key, v))
			case int:
				attrs = append(attrs, attribute.Int(key, v))
			}
		}
		options = append(options, trace.WithAttributes(attrs...))
		eventCtx, span := s.obs.Tracer.Start(ctx, r.name, options...)
		// Successful snapshot replacement is routine recovery bookkeeping,
		// not an actionable log message. Retain its trace for diagnostics.
		if r.name != "state.snapshot_replaced" {
			s.obs.Event(eventCtx, r.name, r.attrs...)
		}
		span.End()
	}
}

// Hash upstream-controlled IDs rather than exposing URIs (or arbitrary strings
// masquerading as IDs). Host + resource scopes remain distinct in each record.
func observedID(id string) string {
	if id == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:16])
}
func enum(value string, allowed ...string) string {
	for _, v := range allowed {
		if value == v {
			return v
		}
	}
	if value == "" {
		return "absent"
	}
	return "unknown"
}
func lifecycle(v ahptypes.SessionLifecycle) string {
	return enum(string(v), "creating", "ready", "failed")
}
func sessionStatus(v ahptypes.SessionStatus) string {
	switch v {
	case 0:
		return "absent"
	case 1:
		return "idle"
	case 2:
		return "error"
	case 8:
		return "in-progress"
	case 24:
		return "input-needed"
	}
	return "unknown"
}
func operationObservationContext(e *operationEntry) context.Context {
	if e.observationCtx != nil {
		return e.observationCtx
	}
	return e.ctx
}
func (s *Service) transitionContextLocked(id string, epoch uint64, u Update) context.Context {
	for _, e := range s.operations {
		if e.op.HostID != id || e.epoch != epoch || e.op.Generation != u.Generation {
			continue
		}
		if u.Envelope != nil && u.Envelope.Origin != nil {
			k := correlation{id, u.Generation, u.Envelope.Origin.ClientId, u.Envelope.Origin.ClientSeq}
			if _, ok := e.correlations[k]; ok {
				return operationObservationContext(e)
			}
		}
		if e.op.State == "pending" && e.op.Kind == "session.create" && e.op.Target == u.URI {
			return operationObservationContext(e)
		}
	}
	return s.ctx
}
func sessionTransitions(old, next model.Session, add func(string, ...any)) {
	if old.Handle == "" || lifecycle(old.Lifecycle) != lifecycle(next.Lifecycle) {
		name := "session.lifecycle"
		if lifecycle(next.Lifecycle) == "ready" {
			name = "session.ready"
		}
		add(name, "from", lifecycle(old.Lifecycle), "to", lifecycle(next.Lifecycle))
	}
	if sessionStatus(old.Status) != sessionStatus(next.Status) {
		add("session.status", "from", sessionStatus(old.Status), "to", sessionStatus(next.Status))
	}
	if old.Handle != "" && old.Title != next.Title {
		add("session.title", "from", "set", "to", "changed")
	}
	if !reflect.DeepEqual(old.Config, next.Config) {
		from, to := "absent", "absent"
		if old.Config != nil {
			from = "configured"
		}
		if next.Config != nil {
			to = "configured"
		}
		add("session.config", "from", from, "to", to)
	}
}

func (s *Service) recorderLocked(ctx context.Context, host string, scope ...any) func(string, ...any) {
	return func(name string, attrs ...any) {
		fields := append([]any{"host_id", host}, scope...)
		fields = append(fields, attrs...)
		s.pendingTransitions = append(s.pendingTransitions, transition{ctx, name, fields})
	}
}
func (s *Service) catalogTransitionsLocked(ctx context.Context, h *hostState, next model.Catalog) {
	add := s.recorderLocked(ctx, h.host.ID)
	if !h.fresh["catalog"] && h.catalogRevision > 0 {
		add("state.snapshot_replaced", "resource_kind", "catalog", "count", len(next.Sessions))
	}
	before, after := map[string]bool{}, map[string]bool{}
	for _, v := range h.catalog.Sessions {
		before[v.Handle] = true
	}
	for _, v := range next.Sessions {
		after[v.Handle] = true
	}
	for _, v := range next.Sessions {
		if !before[v.Handle] {
			add("session.added", "session_id", observedID(v.Handle))
		}
	}
	for _, v := range h.catalog.Sessions {
		if !after[v.Handle] {
			add("session.removed", "session_id", observedID(v.Handle))
		}
	}
}
func (s *Service) sessionTransitionsLocked(ctx context.Context, h *hostState, old, next model.Session) {
	add := s.recorderLocked(ctx, h.host.ID, "session_id", observedID(next.Handle))
	if old.Handle != "" && !h.fresh[next.URI] {
		add("state.snapshot_replaced", "resource_kind", "session")
	}
	sessionTransitions(old, next, add)
}
func (s *Service) chatTransitionsLocked(ctx context.Context, h *hostState, old, next model.Chat) {
	add := s.recorderLocked(ctx, h.host.ID, "session_id", observedID(next.Session), "chat_id", observedID(next.Handle))
	if old.Handle != "" && !h.fresh[next.URI] {
		add("state.snapshot_replaced", "resource_kind", "chat")
	}
	chatTransitions(old, next, add)
}

type partKey struct{ turn, id, kind string }

func chatParts(p model.Chat) map[partKey]string {
	out := map[partKey]string{}
	collect := func(turn string, parts []ahptypes.ResponsePart) {
		for _, part := range parts {
			switch v := part.Value.(type) {
			case *ahptypes.ToolCallResponsePart:
				// Only known typed variants have these fields. Unknown wire data is never read.
				rv := reflect.ValueOf(v.ToolCall.Value)
				if !rv.IsValid() || rv.Kind() != reflect.Pointer || rv.IsNil() || !toolVariant(rv.Elem().Type()) {
					continue
				}
				id, status := rv.Elem().FieldByName("ToolCallId"), rv.Elem().FieldByName("Status")
				out[partKey{turn, id.String(), "tool"}] = enum(status.String(), "streaming", "pending-confirmation", "running", "auth-required", "pending-result-confirmation", "completed", "cancelled")
			case *ahptypes.InputRequestResponsePart:
				status := "requested"
				if v.Response != nil {
					status = enum(string(*v.Response), "accept", "decline", "cancel")
				}
				out[partKey{turn, v.Request.Id, "input"}] = status
			}
		}
	}
	for _, t := range p.Turns {
		collect(t.Id, t.ResponseParts)
	}
	if p.ActiveTurn != nil {
		collect(p.ActiveTurn.Id, p.ActiveTurn.ResponseParts)
	}
	return out
}
func chatTransitions(old, next model.Chat, add func(string, ...any)) {
	// A prepended history page is not newly completed activity. Keep genuine
	// active-turn/queue changes while suppressing historical tool/turn events.
	historical := map[string]bool{}
	if len(old.Turns) > 0 {
		for i, turn := range next.Turns {
			if turn.Id == old.Turns[0].Id {
				for _, older := range next.Turns[:i] {
					historical[older.Id] = true
				}
				break
			}
		}
	} else if old.TurnsNextCursor != nil && (next.TurnsNextCursor == nil || *old.TurnsNextCursor != *next.TurnsNextCursor) {
		for _, turn := range next.Turns {
			historical[turn.Id] = true
		}
	}
	oldID, nextID := "", ""
	if old.ActiveTurn != nil {
		oldID = old.ActiveTurn.Id
	}
	if next.ActiveTurn != nil {
		nextID = next.ActiveTurn.Id
	}
	if nextID != "" && nextID != oldID {
		add("chat.turn.started", "turn_id", observedID(nextID), "from", "absent", "to", "active")
	}
	prior := map[string]string{}
	for _, t := range old.Turns {
		prior[t.Id] = string(t.State)
	}
	for _, t := range next.Turns {
		if historical[t.Id] && t.Id != oldID {
			continue
		}
		state := enum(string(t.State), "complete", "cancelled", "error")
		if state == "unknown" || state == "absent" || prior[t.Id] == string(t.State) {
			continue
		}
		// Initial history is a snapshot, not newly completed activity.
		if old.Handle == "" && t.Id != oldID {
			continue
		}
		name := "chat.turn.completed"
		if state == "cancelled" {
			name = "chat.turn.cancelled"
		}
		if state == "error" {
			name = "chat.turn.error"
		}
		from := enum(prior[t.Id], "complete", "cancelled", "error")
		if t.Id == oldID {
			from = "active"
		}
		add(name, "turn_id", observedID(t.Id), "from", from, "to", state)
	}
	before, after := map[string]bool{}, map[string]bool{}
	for _, v := range old.QueuedMessages {
		before[v.Id] = true
	}
	for _, v := range next.QueuedMessages {
		after[v.Id] = true
	}
	for _, v := range next.QueuedMessages {
		if !before[v.Id] {
			add("queue.item.added", "item_id", observedID(v.Id), "count", len(next.QueuedMessages))
		}
	}
	for _, v := range old.QueuedMessages {
		if !after[v.Id] {
			add("queue.item.removed", "item_id", observedID(v.Id), "count", len(next.QueuedMessages))
		}
	}
	// Compare the relative order of surviving IDs, ignoring message text edits.
	a, b := []string{}, []string{}
	for _, v := range old.QueuedMessages {
		if after[v.Id] {
			a = append(a, v.Id)
		}
	}
	for _, v := range next.QueuedMessages {
		if before[v.Id] {
			b = append(b, v.Id)
		}
	}
	if !reflect.DeepEqual(a, b) {
		add("queue.reordered", "count", len(next.QueuedMessages))
	}
	previous := chatParts(old)
	for k, to := range chatParts(next) {
		if historical[k.turn] && k.turn != oldID {
			continue
		}
		from := previous[k]
		if from == to {
			continue
		}
		name := "tool.status"
		if k.kind == "input" {
			name = "input.requested"
			if to != "requested" {
				name = "input.completed"
			}
		} else if to == "pending-confirmation" || to == "pending-result-confirmation" {
			name = "tool.pending_confirmation"
		}
		if from == "" {
			from = "absent"
		}
		add(name, "turn_id", observedID(k.turn), k.kind+"_id", observedID(k.id), "from", from, "to", to)
	}
}
