// Package state owns one host's authoritative AHP state. Store serializes
// snapshot replacement and official SDK reducers, and never exposes mutable
// state: both typed reads and serialized results are independent deep copies.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

var (
	ErrNotFound        = errors.New("state not found")
	ErrInvalidSnapshot = errors.New("invalid snapshot")
	ErrWrongKind       = errors.New("wrong state kind")
)

// These aliases refer to SDK types, not browser-facing model projections.
type RootState = ahptypes.RootState
type SessionState = ahptypes.SessionState
type ChatState = ahptypes.ChatState
type SessionSummary = ahptypes.SessionSummary

type entry struct {
	data       json.RawMessage
	kind       string
	checkpoint int64
	revision   uint64
}

// Store is host-local. Allocate a separate Store for each host (and a fresh
// Store when discarding a host's connection history). Do not copy a Store.
// The zero value is usable. Revisions are per-resource local counters, not
// AHP server sequences; the catalog has its own counter.
type Store struct {
	mu              sync.RWMutex
	resources       map[string]entry
	catalog         json.RawMessage
	catalogRevision uint64
}

func New() *Store { return &Store{resources: make(map[string]entry)} }

// Delete forgets a resource's snapshot, revision and checkpoint. It is
// idempotent and does not affect any other resource or the catalog.
func (s *Store) Delete(uri string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.resources, uri)
}

// Replace installs an authoritative snapshot and its FromSeq checkpoint even
// if that checkpoint is lower than the old one (e.g. a restarted host).
// The URI must match snapshot.Resource. Unknown and empty SDK state variants
// are preserved for forward compatibility. The returned JSON is the state
// payload, not the Snapshot wrapper, and its revision starts at one.
func (s *Store) Replace(uri string, snapshot ahptypes.Snapshot) (json.RawMessage, uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if uri == "" || uri != snapshot.Resource || snapshot.FromSeq < 0 {
		return nil, 0, fmt.Errorf("%w: resource or checkpoint", ErrInvalidSnapshot)
	}
	kind, value, err := snapshotValue(snapshot.State)
	if err != nil {
		return nil, 0, err
	}
	if (uri == ahptypes.RootResourceURI && kind != "root" && kind != "unknown" && kind != "empty") ||
		(kind == "root" && uri != ahptypes.RootResourceURI) {
		return nil, 0, fmt.Errorf("%w: root resource mismatch", ErrInvalidSnapshot)
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, 0, fmt.Errorf("serialize snapshot: %w", err)
	}
	// Validate discriminated unions now, so no unusable snapshot is committed.
	if _, err := decode(kind, data); err != nil {
		return nil, 0, fmt.Errorf("decode snapshot: %w", err)
	}
	if s.resources == nil {
		s.resources = make(map[string]entry)
	}
	e := entry{data: data, kind: kind, checkpoint: snapshot.FromSeq, revision: s.resources[uri].revision + 1}
	s.resources[uri] = e
	return cloneBytes(e.data), e.revision, nil
}

// Apply executes an official SDK reducer under the host lock. Actions at or
// below the resource checkpoint are ignored, including replay duplicates.
// Sequences need not be contiguous and checkpoints are never shared between
// resources. Rejected, unknown, out-of-scope, and recognized no-op actions do
// not change the revision, but consume their sequence. Missing snapshots and
// failed reductions do not advance any checkpoint. Stale/no-op calls return
// the current serialized state and revision.
func (s *Store) Apply(env ahptypes.ActionEnvelope) (json.RawMessage, uint64, error) {
	return s.ApplyBatch([]ahptypes.ActionEnvelope{env})
}

// ApplyBatch atomically reduces an ordered batch for one resource. The state
// is decoded and serialized once, not once per streaming or replayed action.
// Each applied action still advances the revision; failures roll back the batch.
func (s *Store) ApplyBatch(envelopes []ahptypes.ActionEnvelope) (json.RawMessage, uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(envelopes) == 0 {
		return nil, 0, errors.New("empty action batch")
	}
	channel := envelopes[0].Channel
	e, ok := s.resources[channel]
	if !ok {
		return nil, 0, fmt.Errorf("%w: %s", ErrNotFound, channel)
	}
	var value any
	changed := false
	for _, env := range envelopes {
		if env.Channel != channel || env.ServerSeq < 0 {
			return nil, 0, errors.New("invalid action batch channel or sequence")
		}
		if env.ServerSeq <= e.checkpoint {
			continue
		}
		if env.RejectionReason != nil {
			e.checkpoint = env.ServerSeq
			continue
		}
		// A JSON round trip isolates the SDK's shallow assignments of action maps,
		// slices and union pointers, as well as validates the envelope's action.
		data, err := json.Marshal(env.Action)
		if err != nil {
			return nil, 0, fmt.Errorf("serialize action: %w", err)
		}
		var action ahptypes.StateAction
		if err := json.Unmarshal(data, &action); err != nil {
			return nil, 0, fmt.Errorf("decode action: %w", err)
		}
		if value == nil {
			value, err = decode(e.kind, e.data)
			if err != nil {
				return nil, 0, err
			}
		}
		outcome, err := reduce(value, action)
		if err != nil {
			return nil, 0, err
		}
		if outcome == ahp.ReduceOutcomeApplied {
			changed = true
			e.revision++
		}
		e.checkpoint = env.ServerSeq
	}
	if changed {
		data, err := json.Marshal(value)
		if err != nil {
			return nil, 0, fmt.Errorf("serialize reduced state: %w", err)
		}
		e.data = data
	}
	s.resources[channel] = e
	return cloneBytes(e.data), e.revision, nil
}

// Revision reads a local revision without copying a potentially large snapshot.
func (s *Store) Revision(uri string) uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.resources[uri].revision
}

// Snapshot atomically returns the immutable serialized state payload and its
// local revision, not the upstream Snapshot wrapper or server checkpoint.
func (s *Store) Snapshot(uri string) (json.RawMessage, uint64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.resources[uri]
	if !ok {
		return nil, 0, fmt.Errorf("%w: %s", ErrNotFound, uri)
	}
	return cloneBytes(e.data), e.revision, nil
}

func (s *Store) typed(uri, kind string) (any, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.resources[uri]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, uri)
	}
	if e.kind != kind {
		return nil, fmt.Errorf("%w: %s is %s, not %s", ErrWrongKind, uri, e.kind, kind)
	}
	return decode(kind, e.data)
}

func (s *Store) Root() (*RootState, error) {
	value, err := s.typed(ahptypes.RootResourceURI, "root")
	if err != nil {
		return nil, err
	}
	return value.(*RootState), nil
}
func (s *Store) Session(uri string) (*SessionState, error) {
	value, err := s.typed(uri, "session")
	if err != nil {
		return nil, err
	}
	return value.(*SessionState), nil
}
func (s *Store) Changeset(uri string) (*ahptypes.ChangesetState, error) {
	value, err := s.typed(uri, "changeset")
	if err != nil {
		return nil, err
	}
	return value.(*ahptypes.ChangesetState), nil
}
func (s *Store) Chat(uri string) (*ChatState, error) {
	value, err := s.typed(uri, "chat")
	if err != nil {
		return nil, err
	}
	return value.(*ChatState), nil
}

// SetCatalog atomically replaces the independent session-summary catalog.
// A nil input is normalized to an empty JSON array.
func (s *Store) SetCatalog(summaries []SessionSummary) (json.RawMessage, uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if summaries == nil {
		summaries = []SessionSummary{}
	}
	data, err := json.Marshal(summaries)
	if err != nil {
		return nil, 0, fmt.Errorf("serialize catalog: %w", err)
	}
	var check []SessionSummary
	if err := json.Unmarshal(data, &check); err != nil {
		return nil, 0, fmt.Errorf("decode catalog: %w", err)
	}
	s.catalog = data
	s.catalogRevision++
	return cloneBytes(data), s.catalogRevision, nil
}

// Catalog returns an independent copy, or an empty slice before SetCatalog.
func (s *Store) Catalog() ([]SessionSummary, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.catalog == nil {
		return []SessionSummary{}, nil
	}
	var summaries []SessionSummary
	if err := json.Unmarshal(s.catalog, &summaries); err != nil {
		return nil, err
	}
	return summaries, nil
}

func cloneBytes(data json.RawMessage) json.RawMessage { return append(json.RawMessage(nil), data...) }

func snapshotValue(state ahptypes.SnapshotState) (string, any, error) {
	var kind string
	var value any
	count := 0
	add := func(k string, v any, present bool) {
		if present {
			kind, value = k, v
			count++
		}
	}
	add("root", state.Root, state.Root != nil)
	add("session", state.Session, state.Session != nil)
	add("chat", state.Chat, state.Chat != nil)
	add("canvas", state.Canvas, state.Canvas != nil)
	add("terminal", state.Terminal, state.Terminal != nil)
	add("changeset", state.Changeset, state.Changeset != nil)
	add("resourceWatch", state.ResourceWatch, state.ResourceWatch != nil)
	add("annotations", state.Annotations, state.Annotations != nil)
	add("automations", state.Automations, state.Automations != nil)
	add("automationRun", state.AutomationRun, state.AutomationRun != nil)
	add("empty", state.Empty, state.Empty != nil)
	add("unknown", state.Unknown, state.Unknown != nil)
	if count != 1 {
		return "", nil, fmt.Errorf("%w: expected one state variant, got %d", ErrInvalidSnapshot, count)
	}
	return kind, value, nil
}

func decode(kind string, data json.RawMessage) (any, error) {
	var value any
	switch kind {
	case "root":
		value = new(ahptypes.RootState)
	case "session":
		value = new(ahptypes.SessionState)
	case "chat":
		value = new(ahptypes.ChatState)
	case "canvas":
		value = new(ahptypes.CanvasState)
	case "terminal":
		value = new(ahptypes.TerminalState)
	case "changeset":
		value = new(ahptypes.ChangesetState)
	case "resourceWatch":
		value = new(ahptypes.ResourceWatchState)
	case "annotations":
		value = new(ahptypes.AnnotationsState)
	case "automations":
		value = new(ahptypes.AutomationState)
	case "automationRun":
		value = new(ahptypes.AutomationRunState)
	case "empty":
		value = new(ahptypes.EmptyState)
	case "unknown":
		value = new(json.RawMessage)
	default:
		return nil, fmt.Errorf("%w: %s", ErrWrongKind, kind)
	}
	if err := json.Unmarshal(data, value); err != nil {
		return nil, err
	}
	return value, nil
}

// SDK reducers can panic on malformed timestamps/overflow. Reduce a detached
// value and report an error instead of allowing partially mutated state to
// escape or consuming its sequence.
func reduce(value any, action ahptypes.StateAction) (outcome ahp.ReduceOutcome, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("SDK reducer panic: %v", p)
		}
	}()
	switch v := value.(type) {
	case *ahptypes.RootState:
		return ahp.ApplyActionToRoot(v, action), nil
	case *ahptypes.SessionState:
		return ahp.ApplyActionToSession(v, action), nil
	case *ahptypes.ChatState:
		return ahp.ApplyActionToChat(v, action), nil
	case *ahptypes.CanvasState:
		return ahp.ApplyActionToCanvas(v, action), nil
	case *ahptypes.TerminalState:
		return ahp.ApplyActionToTerminal(v, action), nil
	case *ahptypes.ChangesetState:
		return ahp.ApplyActionToChangeset(v, action), nil
	case *ahptypes.ResourceWatchState:
		return ahp.ApplyActionToResourceWatch(v, action), nil
	case *ahptypes.AnnotationsState:
		return ahp.ApplyActionToAnnotations(v, action), nil
	case *ahptypes.AutomationState:
		return ahp.ApplyActionToAutomation(v, action), nil
	case *ahptypes.AutomationRunState:
		return ahp.ApplyActionToAutomationRun(v, action), nil
	default:
		return ahp.ReduceOutcomeOutOfScope, nil
	}
}
