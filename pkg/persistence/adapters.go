package persistence

import (
	"context"

	"github.com/dariopb/perch/pkg/config"
	"github.com/dariopb/perch/pkg/model"
)

// RegistryAdapter structurally implements service.Registry and
// service.AtomicHostStore, without importing service.
type RegistryAdapter struct{ file *File }

// SecretAdapter structurally implements service.SecretStore. New hosts with
// credentials must be provisioned with RegistryAdapter.SaveHost: Set rejects
// unknown IDs rather than publishing an orphan credential.
type SecretAdapter struct{ file *File }

func (r *RegistryAdapter) List(ctx context.Context) ([]model.Host, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.file.mu.RLock()
	defer r.file.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	hosts := make([]model.Host, 0, len(r.file.state.hosts))
	for _, entry := range ordered(r.file.state) {
		h := entry.host
		h.HasCredential = entry.secret != ""
		h.Status = "disconnected"
		hosts = append(hosts, h)
	}
	return hosts, nil
}

func (f *File) validateHost(h model.Host) error {
	if !model.ValidHostID(h.ID) || len(h.Label) > 256 {
		return invalid()
	}
	// Validate only the endpoint using file-free defaults. Do not validate the
	// effective options again: that would reread token files and erase secrets.
	o := config.Defaults()
	o.AllowInsecureUpstream = f.initial.AllowInsecureUpstream
	o.Hosts = []config.Host{{ID: h.ID, Endpoint: h.Endpoint}}
	if err := config.Validate(&o); err != nil {
		return invalid()
	}
	return nil
}

func metadata(h model.Host) model.Host {
	return model.Host{ID: h.ID, Label: h.Label, Endpoint: h.Endpoint, Enabled: h.Enabled}
}

// Put commits host metadata, preserving the existing credential and its source.
// Transient model fields are discarded, not persisted or retained.
func (r *RegistryAdapter) Put(ctx context.Context, h model.Host) error {
	if err := r.file.validateHost(h); err != nil {
		return err
	}
	return r.file.update(ctx, func(next *state) error {
		entry := next.hosts[h.ID]
		entry.host = metadata(h)
		next.hosts[h.ID] = entry
		return nil
	})
}

// SaveHost commits host metadata and its effective secret in one disk write.
// An unchanged secret preserves an original tokenFile reference; replacement
// switches to inline plaintext, and an empty secret clears either source.
func (r *RegistryAdapter) SaveHost(ctx context.Context, h model.Host, secret string) error {
	if err := r.file.validateHost(h); err != nil {
		return err
	}
	if !validSecret(secret) {
		return invalid()
	}
	return r.file.update(ctx, func(next *state) error {
		entry := next.hosts[h.ID]
		entry.host = metadata(h)
		if entry.secret != secret || secret == "" {
			entry.tokenFile = ""
		}
		entry.secret = secret
		next.hosts[h.ID] = entry
		return nil
	})
}

// Delete removes a host and its credential atomically. Missing IDs succeed.
func (r *RegistryAdapter) Delete(ctx context.Context, id string) error { return r.RemoveHost(ctx, id) }

// RemoveHost removes both the registry record and every credential reference.
func (r *RegistryAdapter) RemoveHost(ctx context.Context, id string) error {
	if !model.ValidHostID(id) {
		return invalid()
	}
	return r.file.update(ctx, func(next *state) error { delete(next.hosts, id); return nil })
}

// Get returns an empty secret when the ID is absent.
func (s *SecretAdapter) Get(ctx context.Context, id string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !model.ValidHostID(id) {
		return "", invalid()
	}
	s.file.mu.RLock()
	defer s.file.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return s.file.state.hosts[id].secret, nil
}

// Set commits a credential change for an existing host, preserving tokenFile
// only when the effective secret is unchanged. Set(id, "") clears credentials.
func (s *SecretAdapter) Set(ctx context.Context, id, secret string) error {
	if !model.ValidHostID(id) || !validSecret(secret) {
		return invalid()
	}
	return s.file.update(ctx, func(next *state) error {
		entry, exists := next.hosts[id]
		if !exists {
			return model.Err("not_found", "Host not found")
		}
		if entry.secret != secret || secret == "" {
			entry.tokenFile = ""
		}
		entry.secret = secret
		next.hosts[id] = entry
		return nil
	})
}

// Delete clears an existing host's credential; an absent ID succeeds.
func (s *SecretAdapter) Delete(ctx context.Context, id string) error {
	if !model.ValidHostID(id) {
		return invalid()
	}
	return s.file.update(ctx, func(next *state) error {
		if entry, exists := next.hosts[id]; exists {
			entry.secret, entry.tokenFile = "", ""
			next.hosts[id] = entry
		}
		return nil
	})
}
