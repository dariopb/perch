// Package ahpclient adapts the official SDK to application-owned host runtimes.
package ahpclient

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/observability"
	"github.com/dariopb/perch/pkg/service"
	"github.com/dariopb/perch/pkg/state"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"go.opentelemetry.io/otel/trace"
)

type Options struct {
	DialTimeout      time.Duration
	RequestTimeout   time.Duration
	Logger           *slog.Logger
	TracerProvider   trace.TracerProvider
	DisableProxy     bool // Dial WebSocket upstreams directly instead of using environment proxies.
	TransportFactory func(context.Context, string) (ahp.Transport, error)
}

type Backend struct {
	mu     sync.Mutex
	wg     sync.WaitGroup
	hosts  map[string]*host
	next   uint64
	closed bool
	opts   Options
	obs    observability.Observer
}

var _ service.Backend = (*Backend)(nil)

type call struct {
	run    func(*host) (any, error)
	result chan result
}
type result struct {
	value any
	err   error
}
type host struct {
	managementMu        sync.Mutex
	managementChecked   time.Time
	managementSupported bool
	b                   *Backend
	config              model.Host
	token               string
	ctx                 context.Context
	cancel              context.CancelFunc
	done                chan struct{}
	ready               chan struct{}
	readyOnce           sync.Once
	readyErr            error // protected by Backend.mu
	emit                func(service.Update)
	calls               chan call
	client              *ahp.Client // actor-owned
	generation          uint64      // actor-owned; assigned under Backend.mu
	clientID            string
	protocol            string
	store               *state.Store
	desired             map[string]bool
	ingress             chan ahptypes.JsonRpcNotification
	tap                 *ingressTransport
	refresh             chan struct{}
	connectionRevision  uint64
	completions         chan requestCompletion // actor-owned commits, per connection
	pendingRequests     int                    // actor-owned; bounded workers
	pending             []ahptypes.JsonRpcNotification
}

func New(opts Options) *Backend {
	if opts.DialTimeout <= 0 {
		opts.DialTimeout = 10 * time.Second
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = 30 * time.Second
	}
	if opts.TransportFactory == nil {
		opts.TransportFactory = dialTransport
		if opts.DisableProxy {
			opts.TransportFactory = dialDirectTransport
		}
	}
	return &Backend{hosts: make(map[string]*host), opts: opts, obs: observability.New(opts.Logger, opts.TracerProvider)}
}

// Connect deduplicates an effective configuration. ctx MUST be the owning
// application's lifetime, never an HTTP request context.
func (b *Backend) Connect(ctx context.Context, config model.Host, token string, emit func(service.Update)) error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return unavailable()
	}
	h := b.hosts[config.ID]
	if h != nil && (h.config.Endpoint != config.Endpoint || h.token != token || h.ctx.Err() != nil) {
		h.cancel()
		h = nil
	}
	if h == nil {
		lifetime, cancel := context.WithCancel(ctx)
		h = &host{b: b, config: config, token: token, ctx: lifetime, cancel: cancel, done: make(chan struct{}), ready: make(chan struct{}), emit: emit, calls: make(chan call), store: state.New(), desired: map[string]bool{ahptypes.RootResourceURI: true}, refresh: make(chan struct{}, 1)}
		b.hosts[config.ID] = h
		b.wg.Add(1)
		go func() { defer b.wg.Done(); h.run() }()
	}
	b.mu.Unlock()
	select {
	case <-h.ready:
		b.mu.Lock()
		err := h.readyErr
		b.mu.Unlock()
		return err
	case <-ctx.Done():
		return safeError(ctx.Err())
	case <-h.done:
		return unavailable()
	}
}
func unavailable() error { return model.Err("host_unavailable", "Host is disconnected") }
func safeError(err error) error {
	if err == nil {
		return nil
	}
	var app *model.Error
	if errors.As(err, &app) {
		return app
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return model.Err("timeout", "Upstream operation timed out; write outcome may be unknown")
	}
	if errors.Is(err, context.Canceled) {
		return model.Err("host_unavailable", "Upstream operation was interrupted")
	}
	var rpc *ahp.RPCError
	if errors.As(err, &rpc) {
		if rpc.Code == -32601 {
			return model.Err("unsupported", "Operation is not supported by the host")
		}
		return model.Err("upstream_error", "Host rejected the request")
	}
	return model.Err("host_unavailable", "Upstream connection failed")
}
func (b *Backend) Disconnect(ctx context.Context, id string) error {
	b.mu.Lock()
	h := b.hosts[id]
	delete(b.hosts, id)
	if h != nil {
		h.cancel()
	}
	b.mu.Unlock()
	if h == nil {
		return nil
	}
	select {
	case <-h.done:
		return nil
	case <-ctx.Done():
		return safeError(ctx.Err())
	}
}
func (b *Backend) Shutdown(ctx context.Context) error {
	b.mu.Lock()
	b.closed = true
	hs := make([]*host, 0, len(b.hosts))
	for _, h := range b.hosts {
		h.cancel()
		hs = append(hs, h)
	}
	b.hosts = make(map[string]*host)
	b.mu.Unlock()
	for _, h := range hs {
		select {
		case <-h.done:
		case <-ctx.Done():
			return safeError(ctx.Err())
		}
	}
	done := make(chan struct{})
	go func() { b.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return safeError(ctx.Err())
	}
}
func (h *host) publish(u service.Update) {
	if h.ctx.Err() != nil {
		return
	}
	if h.tap != nil && h.tap.failed.Load() && (u.State != nil || u.Kind == "action") {
		return
	}
	h.b.mu.Lock()
	valid := h.b.hosts[h.config.ID] == h
	h.b.mu.Unlock()
	if !valid {
		return
	}
	u.HostID = h.config.ID
	u.Generation = h.generation
	u.ClientID = h.clientID
	if h.emit != nil {
		h.emit(u)
	}
}
func (h *host) connection(status, code string) {
	h.connectionRevision++
	h.publish(service.Update{Kind: "connection", Status: status, ErrorCode: code, Protocol: h.protocol, Revision: h.connectionRevision})
	h.b.obs.Event(h.ctx, "host.connection", "host_id", h.config.ID, "generation", h.generation, "status", status, "error_code", code)
}
func (h *host) finishReady(err error) {
	// Publish one immutable readiness result. Recovery/retirement must not
	// rewrite the result after waiting Connect callers have been released.
	h.readyOnce.Do(func() {
		h.b.mu.Lock()
		h.readyErr = err
		h.b.mu.Unlock()
		close(h.ready)
	})
}
func (h *host) closeClient() {
	if h.client != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = h.client.Shutdown(ctx)
		cancel()
		h.client = nil
	}
}
func (h *host) run() {
	defer close(h.done)
	defer h.cancel()
	defer h.closeClient()
	defer h.finishReady(unavailable())
	backoff := 250 * time.Millisecond
	for h.ctx.Err() == nil {
		h.b.mu.Lock()
		h.b.next++
		h.generation = h.b.next
		h.b.mu.Unlock()
		// A fresh ID for each snapshot recovery prevents dispatch-sequence reuse.
		h.clientID = "ahp-http-" + model.NewID()
		h.tap = nil
		h.connection("connecting", "")
		err := h.establish()
		if err == nil {
			h.connection("connected", "")
			h.finishReady(nil)
			backoff = 250 * time.Millisecond
			err = h.serve()
		}
		transportFailed := false
		if h.client != nil {
			select {
			case <-h.client.Done():
				transportFailed = true
			default:
			}
		}
		h.closeClient()
		if h.ctx.Err() != nil {
			return
		}
		h.publish(service.Update{Kind: "invalidated", Status: "stale", ErrorCode: model.ErrorCode(safeError(err)), Revision: h.connectionRevision})
		h.connection("reconnecting", model.ErrorCode(safeError(err)))
		// Authentication/protocol rejection is terminal, not a hot retry loop.
		var rpc *ahp.RPCError
		if (errors.As(err, &rpc) && !transportFailed) || errors.Is(err, errProtocol) || terminalHandshake(err) {
			h.connection("failed", model.ErrorCode(safeError(err)))
			h.finishReady(safeError(err))
			return
		}
		h.finishReady(safeError(err))
		// Bounded exponential backoff with process-local random jitter.
		jitter := time.Duration(time.Now().UnixNano() % int64(backoff/4+1))
		timer := time.NewTimer(backoff + jitter)
		select {
		case <-h.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if backoff < 15*time.Second {
			backoff *= 2
			if backoff > 15*time.Second {
				backoff = 15 * time.Second
			}
		}
	}
}

var errProtocol = errors.New("invalid upstream protocol state")

func (h *host) establish() error {
	endpoint, err := url.Parse(h.config.Endpoint)
	if err != nil || endpoint.Host == "" || (endpoint.Scheme != "ws" && endpoint.Scheme != "wss") {
		return errProtocol
	}
	if h.token != "" {
		q := endpoint.Query()
		q.Set("tkn", h.token)
		endpoint.RawQuery = q.Encode()
	}
	ctx, cancel := context.WithTimeout(h.ctx, h.b.opts.DialTimeout)
	ctx, span := h.b.obs.Start(ctx, "ahp.dial", h.config.ID)
	transport, err := h.b.opts.TransportFactory(ctx, endpoint.String())
	dialErr := ctx.Err()
	span.End()
	cancel()
	if err == nil {
		err = dialErr
	}
	if err != nil {
		if transport != nil {
			closeCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
			_ = transport.Close(closeCtx)
			stop()
		}
		return err
	}
	if transport == nil {
		return errProtocol
	}
	h.ingress = make(chan ahptypes.JsonRpcNotification, 4096)
	h.pending = nil
	h.tap = &ingressTransport{Transport: transport, events: h.ingress, writeTimeout: h.b.opts.RequestTimeout}
	h.completions = make(chan requestCompletion, 64)
	h.pendingRequests = 0
	h.client, err = ahp.Connect(h.ctx, h.tap, ahp.Config{DefaultRequestTimeout: h.b.opts.RequestTimeout})
	if err != nil {
		_ = transport.Close(context.Background())
		return err
	}
	ctx, cancel = context.WithTimeout(h.ctx, h.b.opts.DialTimeout)
	defer cancel()
	ctx, initSpan := h.b.obs.Start(ctx, "ahp.initialize", h.config.ID)
	init, err := h.client.Initialize(ctx, h.clientID, ahptypes.SupportedProtocolVersions(), nil)
	initSpan.End()
	if err != nil {
		return err
	}
	supported := false
	for _, v := range ahptypes.SupportedProtocolVersions() {
		if v == init.ProtocolVersion {
			supported = true
		}
	}
	if !supported {
		return errProtocol
	}
	if err = h.restoreDesired(); err != nil {
		return err
	}
	if err = h.catalog(); err != nil {
		return err
	}
	h.protocol = init.ProtocolVersion
	if err := h.drain(); err != nil {
		return err
	}
	return nil
}
func kind(uri string) string {
	if uri == ahptypes.RootResourceURI {
		return "root"
	}
	if strings.HasPrefix(uri, "ahp-session:/") {
		return "session"
	}
	if strings.HasPrefix(uri, "ahp-changeset:/") {
		return "changeset"
	}
	return "chat"
}

// retireSession is actor-owned. Only the cached session establishes chat
// ownership; URI spelling and defaultChat are not ownership information.
func (h *host) retireSession(uri string) {
	if !strings.HasPrefix(uri, "ahp-session:/") {
		return
	}
	if session, err := h.store.Session(uri); err == nil {
		for _, change := range session.Changesets {
			if !strings.ContainsAny(change.UriTemplate, "{}") {
				h.retireResource(change.UriTemplate)
			}
		}
		for _, chat := range session.Chats {
			if strings.HasPrefix(chat.Resource, "ahp-chat:/") {
				h.retireResource(chat.Resource)
			}
		}
	}
	h.retireResource(uri)
}

func (h *host) retireResource(uri string) {
	if uri == "" || uri == ahptypes.RootResourceURI {
		return
	}
	delete(h.desired, uri)
	h.store.Delete(uri)
}

func missingResource(err error) bool {
	var rpc *ahp.RPCError
	return errors.As(err, &rpc) && (rpc.Code == ahptypes.ErrorCodeNotFound || rpc.Code == ahptypes.ErrorCodeSessionNotFound)
}

// Restore sessions before chats, so a missing session retires its known chats
// before any attempt to resubscribe them. The same policy applies periodically.
func (h *host) restoreDesired() error {
	for _, resourceKind := range []string{"root", "session", "chat"} {
		for uri := range h.desired {
			if kind(uri) != resourceKind {
				continue
			}
			if err := h.subscribe(uri); err != nil {
				if uri != ahptypes.RootResourceURI && missingResource(err) {
					continue
				}
				return err
			}
		}
	}
	return nil
}

func (h *host) subscribe(uri string) error {
	ctx, cancel := context.WithTimeout(h.ctx, h.b.opts.RequestTimeout)
	defer cancel()
	ctx, span := h.b.obs.Start(ctx, "ahp.subscribe", h.config.ID)
	defer span.End()
	// We intentionally use Request, not SDK Subscribe: the transport ingress
	// owns loss detection and ordering; SDK fan-out silently drops on overflow.
	var out ahptypes.SubscribeResult
	if err := h.client.Request(ctx, "subscribe", ahptypes.SubscribeParams{Channel: uri}, &out); err != nil {
		if uri != ahptypes.RootResourceURI && missingResource(err) {
			if kind(uri) == "session" {
				h.retireSession(uri)
			} else {
				h.retireResource(uri)
			}
		}
		return err
	}
	if out.FlowControl != nil {
		// Windowed delivery requires acknowledgement accounting, not negotiated
		// by this ordinary-delivery client.
		return errProtocol
	}
	for out.Snapshot == nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-h.client.Done():
			return unavailable()
		case n := <-h.ingress:
			if n.Method == "channel/snapshot" {
				var params ahptypes.ChannelSnapshotParams
				if json.Unmarshal(n.Params, &params) != nil || params.Channel != params.Snapshot.Resource {
					return errProtocol
				}
				if params.Channel == uri {
					out.Snapshot = &params.Snapshot
					continue
				}
			}
			if len(h.pending) >= cap(h.ingress) {
				return errIngressOverflow
			}
			h.pending = append(h.pending, n)
		}
	}
	return h.replaceSnapshot(uri, *out.Snapshot)
}

func (h *host) replaceSnapshot(uri string, snapshot ahptypes.Snapshot) error {
	switch kind(uri) {
	case "root":
		if snapshot.State.Root == nil {
			return errProtocol
		}
	case "session":
		if snapshot.State.Session == nil {
			return errProtocol
		}
	case "chat":
		if !strings.HasPrefix(uri, "ahp-chat:/") || snapshot.State.Chat == nil || string(snapshot.State.Chat.Resource) != uri {
			return errProtocol
		}
	}
	raw, rev, err := h.store.Replace(uri, snapshot)
	if err != nil {
		return errProtocol
	}
	h.publish(service.Update{Kind: kind(uri), URI: uri, Revision: rev, State: raw, Snapshot: true})
	return nil
}
func (h *host) catalog() error {
	ctx, cancel := context.WithTimeout(h.ctx, h.b.opts.RequestTimeout)
	defer cancel()
	ctx, span := h.b.obs.Start(ctx, "state.reconciled", h.config.ID)
	defer span.End()
	items := []ahptypes.SessionSummary{}
	seen := map[string]bool{}
	var cursor *string
	limit := int64(200)
	for page := 0; page < 1000; page++ {
		var out ahptypes.ListSessionsResult
		if err := h.awaitRPC(ctx, func(client *ahp.Client) error {
			return client.Request(ctx, "listSessions", ahptypes.ListSessionsParams{Channel: ahptypes.RootResourceURI, Cursor: cursor, Limit: &limit}, &out)
		}); err != nil {
			return err
		}
		items = append(items, out.Items...)
		if out.NextCursor == nil {
			raw, rev, err := h.store.SetCatalog(items)
			if err != nil {
				return errProtocol
			}
			h.publish(service.Update{Kind: "catalog", Revision: rev, State: raw})
			return nil
		}
		if seen[*out.NextCursor] {
			return errProtocol
		}
		seen[*out.NextCursor] = true
		cursor = out.NextCursor
	}
	return errProtocol
}
func (h *host) serve() error {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	var flush <-chan time.Time
	for {
		if len(h.pending) > 0 && flush == nil {
			timer.Reset(20 * time.Millisecond)
			flush = timer.C
		}
		select {
		case <-h.ctx.Done():
			return h.ctx.Err()
		case <-h.client.Done():
			return h.client.Err()
		case n := <-h.ingress:
			h.pending = append(h.pending, n)
			if len(h.pending) >= 512 {
				if err := h.drain(); err != nil {
					return err
				}
			}
		case <-flush:
			flush = nil
			if err := h.drain(); err != nil {
				return err
			}
		case c := <-h.calls:
			// Reads/commands observe all notifications already received before them.
			if err := h.drain(); err != nil {
				c.result <- result{err: safeError(err)}
				return err
			}
			if h.ctx.Err() != nil {
				c.result <- result{err: unavailable()}
				continue
			}
			value, err := c.run(h)
			c.result <- result{value, err}
		case completion := <-h.completions:
			if err := h.drain(); err != nil {
				completion.result <- result{err: safeError(err)}
				return err
			}
			h.commitRequest(completion)
		case <-h.refresh:
			if err := h.catalog(); err != nil {
				return err
			}
		case <-ticker.C:
			if err := h.catalog(); err != nil {
				return err
			}
			// Reconciliation discovers external changes in retained session metadata
			// and replaces all selected resources, including idle selected chats.
			if err := h.restoreDesired(); err != nil {
				return err
			}
		}
	}
}
func (h *host) drain() error {
	if h.tap.failed.Load() {
		return errIngressOverflow
	}
	select {
	case <-h.client.Done():
		return unavailable()
	default:
	}
	// Capture a finite boundary so continuous streams cannot starve commands.
	count := len(h.ingress)
	pending := h.pending
	h.pending = nil
	for i := 0; i < count; i++ {
		pending = append(pending, <-h.ingress)
	}
	return h.notifications(pending)
}
func (h *host) notification(n ahptypes.JsonRpcNotification) error {
	return h.notifications([]ahptypes.JsonRpcNotification{n})
}

// Coalesce a finite receive boundary. Reducers still see every action in order;
// large immutable history is decoded/encoded and projected once per channel.
// Non-action notifications are ordering barriers, especially replacements.
func (h *host) notifications(notifications []ahptypes.JsonRpcNotification) error {
	for len(notifications) > 0 {
		var channels []string
		var actions []ahptypes.ActionEnvelope
		batches := map[string][]ahptypes.ActionEnvelope{}
		for len(notifications) > 0 && notifications[0].Method == "action" {
			var env ahptypes.ActionEnvelope
			if json.Unmarshal(notifications[0].Params, &env) != nil {
				return errProtocol
			}
			notifications = notifications[1:]
			if !h.desired[env.Channel] {
				continue
			}
			if len(batches[env.Channel]) == 0 {
				channels = append(channels, env.Channel)
			}
			batches[env.Channel] = append(batches[env.Channel], env)
			actions = append(actions, env)
		}
		// A replacement already received at this boundary can supersede an
		// entire historical burst. Install it once instead of projecting the
		// obsolete intermediate states as live activity. Keep all envelopes.
		if len(notifications) > 0 && notifications[0].Method == "channel/snapshot" {
			var header struct {
				Channel  string `json:"channel"`
				Snapshot struct {
					FromSeq int64 `json:"fromSeq"`
				} `json:"snapshot"`
			}
			if json.Unmarshal(notifications[0].Params, &header) != nil {
				return errProtocol
			}
			batch := batches[header.Channel]
			covered := len(batch) > 0
			for _, env := range batch {
				covered = covered && env.ServerSeq >= 0 && env.ServerSeq <= header.Snapshot.FromSeq
			}
			if covered {
				if err := h.controlNotification(notifications[0]); err != nil {
					return err
				}
				notifications = notifications[1:]
			}
		}
		revisions := make(map[string]uint64, len(channels))
		for _, channel := range channels {
			batch := batches[channel]
			before := h.store.Revision(channel)
			raw, rev, err := h.store.ApplyBatch(batch)
			if err != nil {
				return errProtocol
			}
			if rev != before {
				h.publish(service.Update{Kind: kind(channel), URI: channel, Revision: rev, State: raw})
			}
			revisions[channel] = rev
			if channel == ahptypes.RootResourceURI && rev != before {
				select {
				case h.refresh <- struct{}{}:
				default:
				}
			}
		}
		for i := range actions {
			// Acknowledgements/rejections retain global delivery order.
			env := &actions[i]
			h.publish(service.Update{Kind: "action", URI: env.Channel, Revision: revisions[env.Channel], Envelope: env})
		}
		if len(notifications) > 0 && notifications[0].Method != "action" {
			if err := h.controlNotification(notifications[0]); err != nil {
				return err
			}
			notifications = notifications[1:]
		}
	}
	return nil
}

func (h *host) controlNotification(n ahptypes.JsonRpcNotification) error {
	switch n.Method {
	case "channel/snapshot":
		var params ahptypes.ChannelSnapshotParams
		if json.Unmarshal(n.Params, &params) != nil || params.Channel == "" || params.Channel != params.Snapshot.Resource {
			return errProtocol
		}
		if h.desired[params.Channel] {
			return h.replaceSnapshot(params.Channel, params.Snapshot)
		}
	case "root/sessionRemoved":
		var params ahptypes.SessionRemovedParams
		if json.Unmarshal(n.Params, &params) != nil || params.Channel != ahptypes.RootResourceURI || !strings.HasPrefix(params.Session, "ahp-session:/") {
			return errProtocol
		}
		h.retireSession(params.Session)
		select {
		case h.refresh <- struct{}{}:
		default:
		}
	case "root/sessionAdded", "root/sessionSummaryChanged":
		select {
		case h.refresh <- struct{}{}:
		default:
		}
	case "auth/required":
		return errProtocol
	case "channel/deliveryFailed":
		return errProtocol
	}
	return nil
}
func (b *Backend) invoke(ctx context.Context, id string, fn func(*host) (any, error)) (any, error) {
	b.mu.Lock()
	h := b.hosts[id]
	b.mu.Unlock()
	if h == nil {
		return nil, unavailable()
	}
	r := make(chan result, 1)
	c := call{fn, r}
	select {
	case h.calls <- c:
	case <-h.done:
		return nil, unavailable()
	case <-ctx.Done():
		return nil, safeError(ctx.Err())
	}
	// Once submitted, work uses h.ctx, NOT the caller's cancellation.
	select {
	case out := <-r:
		return out.value, safeError(out.err)
	case <-h.done:
		return nil, unavailable()
	case <-ctx.Done():
		return nil, safeError(ctx.Err())
	}
}
func (h *host) ensure(uri string) error {
	if h.desired[uri] {
		return nil
	}
	if len(h.desired) >= 257 {
		return model.Err("resource_limit", "Selected subscription limit reached")
	}
	if err := h.subscribe(uri); err != nil {
		cleanup, stop := context.WithTimeout(h.ctx, h.b.opts.RequestTimeout)
		_ = h.client.Unsubscribe(cleanup, uri)
		stop()
		if errors.Is(err, errProtocol) {
			shutdown, stop := context.WithTimeout(context.Background(), 2*time.Second)
			_ = h.client.Shutdown(shutdown)
			stop()
		}
		return safeError(err)
	}
	h.desired[uri] = true
	return nil
}
func (b *Backend) Root(ctx context.Context, id string) (*ahptypes.RootState, error) {
	v, e := b.invoke(ctx, id, func(h *host) (any, error) { return h.store.Root() })
	if e != nil {
		return nil, e
	}
	return v.(*ahptypes.RootState), nil
}
func (b *Backend) Sessions(ctx context.Context, id string) ([]ahptypes.SessionSummary, error) {
	v, e := b.invoke(ctx, id, func(h *host) (any, error) { return h.store.Catalog() })
	if e != nil {
		return nil, e
	}
	return v.([]ahptypes.SessionSummary), nil
}
func (b *Backend) Session(ctx context.Context, id, uri string) (*ahptypes.SessionState, error) {
	if !strings.HasPrefix(uri, "ahp-session:/") {
		return nil, model.Err("invalid_request", "Invalid session resource")
	}
	v, e := b.invoke(ctx, id, func(h *host) (any, error) {
		if e := h.ensure(uri); e != nil {
			return nil, e
		}
		return h.store.Session(uri)
	})
	if e != nil {
		return nil, e
	}
	return v.(*ahptypes.SessionState), nil
}
func (b *Backend) Chat(ctx context.Context, id, uri string) (*ahptypes.ChatState, error) {
	if !strings.HasPrefix(uri, "ahp-chat:/") {
		return nil, model.Err("invalid_request", "Invalid chat resource")
	}
	v, e := b.invoke(ctx, id, func(h *host) (any, error) {
		if e := h.ensure(uri); e != nil {
			return nil, e
		}
		return h.store.Chat(uri)
	})
	if e != nil {
		return nil, e
	}
	return v.(*ahptypes.ChatState), nil
}
func (b *Backend) Changeset(ctx context.Context, id, uri string) (*ahptypes.ChangesetState, error) {
	if !strings.HasPrefix(uri, "ahp-changeset:/") {
		return nil, model.Err("invalid_request", "Invalid changeset")
	}
	v, err := b.invoke(ctx, id, func(h *host) (any, error) {
		if err := h.ensure(uri); err != nil {
			return nil, err
		}
		return h.store.Changeset(uri)
	})
	if err != nil {
		return nil, err
	}
	return v.(*ahptypes.ChangesetState), nil
}
func (b *Backend) Dispatch(ctx context.Context, id, uri string, action ahptypes.StateAction) (service.DispatchResult, error) {
	// Clone now: the caller may time out before actor-owned work completes.
	raw, e := json.Marshal(action)
	if e != nil {
		return service.DispatchResult{}, model.Err("invalid_request", "Invalid action")
	}
	var owned ahptypes.StateAction
	if json.Unmarshal(raw, &owned) != nil {
		return service.DispatchResult{}, model.Err("invalid_request", "Invalid action")
	}
	v, e := b.invoke(ctx, id, func(h *host) (any, error) {
		if !h.desired[uri] {
			return nil, model.Err("invalid_request", "Resource must be subscribed before dispatch")
		}
		c, cancel := context.WithTimeout(h.ctx, h.b.opts.RequestTimeout)
		defer cancel()
		c, span := h.b.obs.Start(c, "ahp.dispatch", h.config.ID)
		defer span.End()
		receipt, err := h.client.Dispatch(c, uri, owned)
		if err != nil {
			return nil, safeError(err)
		}
		return service.DispatchResult{Generation: h.generation, ClientID: h.clientID, ClientSeq: receipt.ClientSeq}, nil
	})
	if e != nil {
		return service.DispatchResult{}, e
	}
	return v.(service.DispatchResult), nil
}
