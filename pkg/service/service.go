package service

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/dariopb/perch/pkg/credentials"
	"github.com/dariopb/perch/pkg/events"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/observability"
	"github.com/dariopb/perch/pkg/registry"
	"go.opentelemetry.io/otel/trace"
)

type attempt struct {
	cancel   context.CancelFunc
	done     chan struct{}
	err      error
	retrying bool // backend owns recovery even after its first readiness error
}
type hostState struct {
	host               model.Host
	epoch              uint64
	attempt            *attempt
	catalog            model.Catalog
	catalogRevision    uint64
	sessions           map[string]model.Session
	chats              map[string]model.Chat
	models             map[string][]model.SessionModelInfo
	inferenceSupported bool
	fresh              map[string]bool
	connectionRevision uint64
	sourceRevisions    map[string]uint64 // backend revisions restart with each generation
}
type operationEntry struct {
	op             model.Operation
	hash           [32]byte
	key            string
	done           chan struct{}
	ctx            context.Context
	observationCtx context.Context // operation span context, guarded by mu
	cancel         context.CancelFunc
	correlations   map[correlation]bool
	early          map[correlation]bool
	dispatching    bool
	ready          bool
	preparing      bool
	err            error
	epoch          uint64
	channel        string
	settled        chan struct{}
	settleOnce     sync.Once
	active         bool
}
type correlation struct {
	host       string
	generation uint64
	client     string
	seq        int64
}

// Service owns memory projections and connection lifetimes. Never copy it.
type Service struct {
	opts               Options
	obs                observability.Observer
	ctx                context.Context
	cancel             context.CancelFunc
	configMu           sync.Mutex // configuration/secret transactions, never the state commit lock
	mu                 sync.Mutex // commits and subscribe boundary; no backend I/O under this lock
	hosts              map[string]*hostState
	hub                *events.Hub
	closed             bool
	running            bool
	operations         map[string]*operationEntry
	keys               map[string]string
	order              []string
	nextEpoch          uint64
	pendingTransitions []transition
}

// Epochs must survive removal/re-registration of the same stable host ID.
func (s *Service) advanceLocked(h *hostState) {
	s.nextEpoch++
	h.epoch = s.nextEpoch
	h.models = nil
	h.inferenceSupported = false
}

func New(opts Options) (*Service, error) {
	if opts.Backend == nil {
		return nil, model.Err("invalid_request", "Backend is required")
	}
	if opts.Registry == nil {
		opts.Registry = registry.NewMemory()
	}
	if opts.Secrets == nil {
		opts.Secrets = credentials.NewMemory()
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = 30 * time.Second
	}
	if opts.OperationTimeout <= 0 {
		opts.OperationTimeout = 30 * time.Second
	}
	if opts.MaxHosts <= 0 {
		opts.MaxHosts = 64
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{opts: opts, obs: observability.New(opts.Logger, opts.TracerProvider), ctx: ctx, cancel: cancel, hosts: map[string]*hostState{}, hub: events.New(256), operations: map[string]*operationEntry{}, keys: map[string]string{}}
	list, err := opts.Registry.List(ctx)
	if err != nil {
		cancel()
		return nil, safe(err)
	}
	if len(list) > opts.MaxHosts {
		cancel()
		return nil, model.Err("limit_exceeded", "Too many hosts")
	}
	for _, h := range list {
		if !model.ValidHostID(h.ID) || s.hosts[h.ID] != nil {
			cancel()
			return nil, model.Err("invalid_request", "Invalid stored host")
		}
		endpoint, token, err := normalizeEndpoint(h.Endpoint, opts.AllowInsecureUpstream)
		if err != nil || token != nil {
			cancel()
			return nil, model.Err("invalid_request", "Invalid stored endpoint")
		}
		h.Endpoint = endpoint
		h.Status = "disconnected"
		h.Generation = 0
		h.ErrorCode = ""
		h.Protocol = ""
		secret, err := opts.Secrets.Get(ctx, h.ID)
		if err != nil {
			cancel()
			return nil, safe(err)
		}
		h.HasCredential = secret != ""
		s.hosts[h.ID] = newHost(h)
	}
	return s, nil
}
func newHost(h model.Host) *hostState {
	return &hostState{host: h, catalog: model.Catalog{HostID: h.ID, Sessions: []model.SessionSummary{}, Stale: true}, sessions: map[string]model.Session{}, chats: map[string]model.Chat{}, fresh: map[string]bool{}, sourceRevisions: map[string]uint64{}}
}

// Run starts enabled hosts and blocks until cancellation. It installs no global handlers.
func (s *Service) Run(ctx context.Context) error {
	s.mu.Lock()
	if s.closed || s.running {
		s.unlockAndEmit()
		return model.Err("conflict", "Service is stopped or already running")
	}
	s.running = true
	s.unlockAndEmit()
	for _, h := range s.Hosts() {
		if h.Enabled {
			go func(id string) { _ = s.Connect(s.ctx, id) }(h.ID)
		}
	}
	select {
	case <-ctx.Done():
	case <-s.ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), s.opts.RequestTimeout)
	defer cancel()
	return s.Shutdown(shutdown)
}
func (s *Service) Shutdown(ctx context.Context) error {
	s.cancel() // unblock bounded in-flight backend writes before acquiring their transaction lock
	s.configMu.Lock()
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		s.cancel()
		for _, h := range s.hosts {
			if h.attempt != nil {
				h.attempt.cancel()
			}
			s.advanceLocked(h)
			if h.host.Status != "disconnected" {
				s.recorderLocked(ctx, h.host.ID)("host.status", "from", h.host.Status, "to", "disconnected")
			}
			h.host.Status = "disconnected"
			s.staleLocked(h)
		}
		for _, e := range s.operations {
			if e.op.State == "pending" {
				s.finishLocked(e, "unknown", "host_unavailable")
			}
		}
		s.hub.Close()
	}
	s.unlockAndEmit()
	s.configMu.Unlock()
	return safe(s.opts.Backend.Shutdown(ctx))
}
func (s *Service) Hosts() []model.Host {
	s.mu.Lock()
	defer s.unlockAndEmit()
	out := make([]model.Host, 0, len(s.hosts))
	for _, h := range s.hosts {
		out = append(out, h.host)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
func safe(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return model.Err("timeout", "Operation timed out")
	}
	if errors.Is(err, context.Canceled) {
		return model.Err("host_unavailable", "Operation interrupted")
	}
	switch model.ErrorCode(err) {
	case "persistence_failed":
		return model.Err("persistence_failed", "Host persistence failed")
	case "invalid_request", "not_found", "conflict", "unsupported", "forbidden", "host_unavailable", "timeout", "limit_exceeded", "unavailable":
		return model.Err(model.ErrorCode(err), "Operation could not be completed")
	}
	return model.Err("upstream_error", "Upstream operation failed")
}
func (s *Service) availableLocked(id string) (*hostState, error) {
	if s.closed {
		return nil, model.Err("host_unavailable", "Service is stopped")
	}
	h := s.hosts[id]
	if h == nil {
		return nil, model.Err("not_found", "Host not found")
	}
	if h.host.Status != "connected" {
		return nil, model.Err("host_unavailable", "Host is disconnected")
	}
	return h, nil
}
func (s *Service) publishLocked(kind, host, resource, principal string, value any) {
	raw, err := json.Marshal(value)
	if err == nil {
		s.hub.Publish(events.Event{Kind: kind, HostID: host, Resource: resource, Principal: principal, Data: raw})
	}
}
func (s *Service) staleLocked(h *hostState) {
	if !h.catalog.Stale {
		h.catalog.Stale = true
		s.publishLocked("catalog.updated", h.host.ID, "", "", h.catalog)
	}
	for k, v := range h.sessions {
		if !v.Stale {
			v.Stale = true
			h.sessions[k] = v
			s.publishLocked("session.updated", h.host.ID, k, "", v)
		}
	}
	for k, v := range h.chats {
		if !v.Stale {
			v.Stale = true
			h.chats[k] = v
			s.publishLocked("chat.updated", h.host.ID, k, "", v)
		}
	}
}

// Subscribe serializes only cached, individually authorized projections under the commit lock.
func (s *Service) Subscribe(cursor string, filter events.Filter) *events.Subscription {
	s.mu.Lock()
	defer s.unlockAndEmit()
	snapshot := []events.Event{}
	add := func(kind, host, resource, principal string, v any) {
		raw, _ := json.Marshal(v)
		e := events.Event{Kind: kind, HostID: host, Resource: resource, Principal: principal, Data: raw}
		if (kind != "operation.updated" || filter != nil) && (principal == "" || filter != nil) && (filter == nil || filter(e)) {
			snapshot = append(snapshot, e)
		}
	}
	for id, h := range s.hosts {
		add("host.updated", id, "", "", h.host)
		add("catalog.updated", id, "", "", h.catalog)
		for handle, v := range h.sessions {
			add("session.updated", id, handle, "", v)
		}
		for handle, v := range h.chats {
			add("chat.updated", id, handle, "", v)
		}
	}
	for _, e := range s.operations {
		add("operation.updated", e.op.HostID, e.op.Session, e.op.Principal, e.op)
	}
	raw, _ := json.Marshal(snapshot)
	// A nil filter cannot authorize private operations. The same rule covers replay/live.
	scoped := func(e events.Event) bool {
		return (e.Kind != "operation.updated" || filter != nil) && (e.Principal == "" || filter != nil) && (filter == nil || filter(e))
	}
	return s.hub.Subscribe(cursor, scoped, raw)
}

// Reads are request-scoped but must also stop when the service shuts down.
func (s *Service) requestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	request, cancel := context.WithTimeout(ctx, s.opts.RequestTimeout)
	stop := context.AfterFunc(s.ctx, cancel)
	return request, func() { stop(); cancel() }
}

func (s *Service) operationContext(ctx context.Context) context.Context {
	return trace.ContextWithSpanContext(s.ctx, trace.SpanContextFromContext(ctx))
}
