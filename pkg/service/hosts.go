package service

import (
	"context"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/dariopb/perch/pkg/model"
)

func normalizeEndpoint(raw string, allow bool) (string, *string, error) {
	invalid := func() (string, *string, error) {
		return "", nil, model.Err("invalid_request", "Invalid upstream endpoint")
	}
	if len(raw) > 8192 || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, "\x00\r\n") {
		return invalid()
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Fragment != "" || strings.Contains(raw, "#") || u.Opaque != "" || u.Hostname() == "" || (u.Scheme != "ws" && u.Scheme != "wss") {
		return invalid()
	}
	if port := u.Port(); port != "" {
		n, e := strconv.Atoi(port)
		if e != nil || n < 1 || n > 65535 {
			return invalid()
		}
	}
	if u.Scheme == "ws" && !allow {
		ip := net.ParseIP(u.Hostname())
		if !strings.EqualFold(u.Hostname(), "localhost") && (ip == nil || !ip.IsLoopback()) {
			return "", nil, model.Err("invalid_request", "Insecure remote upstream is disabled")
		}
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return invalid()
	}
	var token *string
	for key, values := range q {
		if strings.EqualFold(key, "token") || strings.EqualFold(key, "tkn") {
			for _, v := range values {
				if token != nil && *token != v {
					return invalid()
				}
				value := v
				token = &value
			}
			delete(q, key)
			continue
		}
		// Match pkg/config's secret query aliases without importing config.
		// Only exact token/tkn keys above may supply embedded credentials.
		normalized := strings.ToLower(key)
		normalized = strings.NewReplacer("-", "", "_", "", ".", "").Replace(normalized)
		if strings.HasSuffix(normalized, "token") || strings.HasSuffix(normalized, "secret") || strings.HasSuffix(normalized, "password") {
			return invalid()
		}
		switch normalized {
		case "tkn", "token", "accesstoken", "authtoken", "bearer", "bearertoken", "authorization", "auth", "apikey", "key", "password", "passwd", "secret", "clientsecret", "credential", "credentials":
			return invalid()
		}
	}
	u.RawQuery = q.Encode()
	u.ForceQuery = false
	return u.String(), token, nil
}
func (s *Service) Register(ctx context.Context, in model.HostInput) (model.Host, error) {
	return s.saveHost(ctx, "", in)
}
func (s *Service) UpdateHost(ctx context.Context, id string, in model.HostInput) (model.Host, error) {
	return s.saveHost(ctx, id, in)
}
func (s *Service) saveHost(ctx context.Context, id string, in model.HostInput) (model.Host, error) {
	updating := id != ""
	endpoint, embedded, err := normalizeEndpoint(in.Endpoint, s.opts.AllowInsecureUpstream)
	if err != nil {
		return model.Host{}, err
	}
	if in.Token != nil && embedded != nil && *in.Token != *embedded {
		return model.Host{}, model.Err("invalid_request", "Conflicting credentials")
	}
	token := in.Token
	if token == nil {
		token = embedded
	}
	if in.ClearCredential && token != nil {
		return model.Host{}, model.Err("invalid_request", "Conflicting credential changes")
	}
	if id == "" {
		id = in.ID
		if id == "" {
			id = model.NewID()
		}
	} else if in.ID != "" && in.ID != id {
		return model.Host{}, model.Err("invalid_request", "Host ID cannot change")
	}
	if !model.ValidHostID(id) || len(in.Label) > 256 {
		return model.Host{}, model.Err("invalid_request", "Invalid host metadata")
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	if err := ctx.Err(); err != nil {
		return model.Host{}, safe(err)
	}
	s.mu.Lock()
	old := s.hosts[id]
	if s.closed {
		s.unlockAndEmit()
		return model.Host{}, model.Err("host_unavailable", "Service is stopped")
	}
	if updating && old == nil {
		s.unlockAndEmit()
		return model.Host{}, model.Err("not_found", "Host not found")
	}
	if !updating && old != nil {
		s.unlockAndEmit()
		return model.Host{}, model.Err("conflict", "Host already exists")
	}
	s.unlockAndEmit()
	return s.commitHost(ctx, id, in, endpoint, token, old)
}
func (s *Service) commitHost(ctx context.Context, id string, in model.HostInput, endpoint string, token *string, old *hostState) (model.Host, error) {
	s.mu.Lock()
	var previous model.Host
	if old != nil {
		previous = old.host
	}
	s.unlockAndEmit()
	secret, err := s.opts.Secrets.Get(ctx, id)
	if err != nil {
		return model.Host{}, safe(err)
	}
	next := secret
	if token != nil {
		next = *token
	}
	if in.ClearCredential {
		next = ""
	}
	enabled := true
	if old != nil {
		enabled = previous.Enabled
	}
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	h := model.Host{ID: id, Label: in.Label, Endpoint: endpoint, Enabled: enabled, HasCredential: next != "", Status: "disconnected"}
	s.mu.Lock()
	if old == nil && len(s.hosts) >= s.opts.MaxHosts {
		s.unlockAndEmit()
		return model.Host{}, model.Err("limit_exceeded", "Too many hosts")
	}
	s.unlockAndEmit()
	if store, ok := s.opts.Registry.(AtomicHostStore); ok {
		// The store owns both writes. Commit before publishing or retiring the
		// current connection; a failed transaction must leave it untouched.
		if err := store.SaveHost(ctx, h, next); err != nil {
			return model.Host{}, safe(err)
		}
	} else {
		if next != secret {
			if next == "" {
				err = s.opts.Secrets.Delete(ctx, id)
			} else {
				err = s.opts.Secrets.Set(ctx, id, next)
			}
			if err != nil {
				return model.Host{}, safe(err)
			}
		}
		if err = s.opts.Registry.Put(ctx, h); err != nil {
			if next != secret {
				_ = s.opts.Secrets.Set(context.Background(), id, secret)
			}
			return model.Host{}, safe(err)
		}
	}
	registered := old == nil
	changed := old != nil && (previous.Endpoint != endpoint || secret != next || previous.Enabled && !enabled)
	var retiring *attempt
	s.mu.Lock()
	if old == nil {
		old = newHost(h)
		s.hosts[id] = old
	} else if !changed {
		h.Status = old.host.Status
		h.Generation = old.host.Generation
		h.Protocol = old.host.Protocol
		h.ErrorCode = old.host.ErrorCode
	}
	if changed {
		s.advanceLocked(old)
		if old.attempt != nil {
			retiring = old.attempt
			old.attempt.cancel()
			old.attempt = nil
		}
		old.catalog = model.Catalog{HostID: id, Sessions: []model.SessionSummary{}, Stale: true}
		old.sessions = map[string]model.Session{}
		old.chats = map[string]model.Chat{}
		s.invalidateOperationsLocked(id)
	}
	if changed && old.host.Status != h.Status {
		s.recorderLocked(ctx, id)("host.status", "from", old.host.Status, "to", h.Status)
	}
	old.host = h
	name := "host.saved"
	if registered {
		name = "host.register"
	}
	s.recorderLocked(ctx, id)(name)
	s.publishLocked("host.updated", id, "", "", h)
	if changed {
		// The UI must drop selections belonging to the retired endpoint.
		s.publishLocked("catalog.updated", id, "", "", old.catalog)
	}
	s.unlockAndEmit()
	if changed {
		if retiring != nil {
			<-retiring.done
		}
		if err := s.opts.Backend.Disconnect(ctx, id); err != nil {
			return h, safe(err)
		}
	}
	if enabled && (changed || h.Status == "disconnected") {
		go func() { _ = s.Connect(s.ctx, id) }()
	}
	return h, nil
}
func (s *Service) RemoveHost(ctx context.Context, id string) error {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	s.mu.Lock()
	h := s.hosts[id]
	if h == nil {
		s.unlockAndEmit()
		return model.Err("not_found", "Host not found")
	}
	if s.closed {
		s.unlockAndEmit()
		return model.Err("host_unavailable", "Service is stopped")
	}
	s.unlockAndEmit()
	if store, ok := s.opts.Registry.(AtomicHostStore); ok {
		if err := store.RemoveHost(ctx, id); err != nil {
			return safe(err)
		}
	} else {
		secret, err := s.opts.Secrets.Get(ctx, id)
		if err != nil {
			return safe(err)
		}
		if err = s.opts.Secrets.Delete(ctx, id); err != nil {
			return safe(err)
		}
		if err = s.opts.Registry.Delete(ctx, id); err != nil {
			_ = s.opts.Secrets.Set(context.Background(), id, secret)
			return safe(err)
		}
	}
	s.mu.Lock()
	s.advanceLocked(h)
	retiring := h.attempt
	if retiring != nil {
		retiring.cancel()
	}
	delete(s.hosts, id)
	s.invalidateOperationsLocked(id)
	s.publishLocked("host.removed", id, "", "", struct {
		ID string `json:"id"`
	}{id})
	s.unlockAndEmit()
	s.obs.Event(ctx, "host.remove", "host_id", id)
	if retiring != nil {
		<-retiring.done
	}
	return safe(s.opts.Backend.Disconnect(ctx, id))
}
func (s *Service) Connect(ctx context.Context, id string) error {
	s.configMu.Lock()
	s.mu.Lock()
	h := s.hosts[id]
	if s.closed || h == nil {
		s.unlockAndEmit()
		s.configMu.Unlock()
		return model.Err("host_unavailable", "Host unavailable")
	}
	if h.host.Status == "connected" {
		s.unlockAndEmit()
		s.configMu.Unlock()
		return nil
	}
	a := h.attempt
	if a == nil {
		s.unlockAndEmit()
		token, err := s.opts.Secrets.Get(s.ctx, id)
		if err != nil {
			s.configMu.Unlock()
			return safe(err)
		}
		s.mu.Lock()
		s.advanceLocked(h)
		h.host.Generation = 0
		h.connectionRevision = 0
		h.sourceRevisions = map[string]uint64{}
		h.fresh = map[string]bool{}
		epoch := h.epoch
		lifetime, cancel := context.WithCancel(s.ctx)
		a = &attempt{cancel: cancel, done: make(chan struct{})}
		h.attempt = a
		if h.host.Status != "connecting" {
			s.recorderLocked(ctx, id)("host.status", "from", h.host.Status, "to", "connecting")
		}
		h.host.Status = "connecting"
		h.host.ErrorCode = ""
		config := h.host
		s.publishLocked("host.updated", id, "", "", h.host)
		go func() {
			err := safe(s.opts.Backend.Connect(lifetime, config, token, func(u Update) { s.applyUpdate(id, epoch, u) }))
			s.mu.Lock()
			a.err = err
			// The backend returns its first readiness error while retaining an
			// actor that retries transient failures. Do not kill that lifetime.
			retrying := s.hosts[id] == h && h.epoch == epoch && h.attempt == a && a.retrying
			if err != nil && !retrying {
				a.cancel()
			}
			if s.hosts[id] == h && h.epoch == epoch {
				previousStatus := h.host.Status
				if err != nil && !retrying {
					h.host.Status = "failed"
					h.host.ErrorCode = model.ErrorCode(err)
					h.attempt = nil
					s.staleLocked(h)
				} else if h.host.Status == "connecting" {
					h.host.Status = "connected"
				}
				if previousStatus != h.host.Status {
					s.recorderLocked(ctx, id)("host.status", "from", previousStatus, "to", h.host.Status)
				}
				s.publishLocked("host.updated", id, "", "", h.host)
			}
			s.unlockAndEmit()
			close(a.done)
		}()
	}
	s.unlockAndEmit()
	s.configMu.Unlock()
	select {
	case <-a.done:
		return a.err
	case <-ctx.Done():
		return safe(ctx.Err())
	case <-s.ctx.Done():
		return model.Err("host_unavailable", "Service stopped")
	}
}
func (s *Service) Disconnect(ctx context.Context, id string) error {
	// Interrupt local in-flight writes before waiting for their configuration transaction.
	s.mu.Lock()
	s.invalidateOperationsLocked(id)
	s.unlockAndEmit()
	s.configMu.Lock()
	defer s.configMu.Unlock()
	s.mu.Lock()
	h := s.hosts[id]
	if h == nil {
		s.unlockAndEmit()
		return model.Err("not_found", "Host not found")
	}
	s.advanceLocked(h)
	retiring := h.attempt
	if h.attempt != nil {
		h.attempt.cancel()
		h.attempt = nil
	}
	if h.host.Status != "disconnected" {
		s.recorderLocked(ctx, id)("host.status", "from", h.host.Status, "to", "disconnected")
	}
	h.host.Status = "disconnected"
	h.host.Generation++
	s.staleLocked(h)
	s.invalidateOperationsLocked(id)
	s.publishLocked("host.updated", id, "", "", h.host)
	s.unlockAndEmit()
	s.obs.Event(ctx, "host.disconnect", "host_id", id)
	if retiring != nil {
		<-retiring.done
	}
	return safe(s.opts.Backend.Disconnect(ctx, id))
}
