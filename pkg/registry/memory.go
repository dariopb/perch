// Package registry stores host records independently of connection lifetimes.
package registry

import (
	"context"
	"sort"
	"sync"

	"github.com/dariopb/perch/pkg/model"
)

// Memory is a process-local host registry with no persistence. Its zero value
// is ready to use. A Memory must not be copied after first use.
// Validation and endpoint normalization belong to the application service.
type Memory struct {
	mu    sync.RWMutex
	hosts map[string]model.Host
}

// NewMemory returns an empty, independent registry.
func NewMemory() *Memory { return &Memory{hosts: make(map[string]model.Host)} }

// List returns a detached snapshot ordered lexicographically by host ID.
// An empty registry returns a non-nil empty slice.
func (m *Memory) List(ctx context.Context) ([]model.Host, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	if err := ctx.Err(); err != nil {
		m.mu.RUnlock()
		return nil, err
	}
	hosts := make([]model.Host, 0, len(m.hosts))
	for _, host := range m.hosts {
		hosts = append(hosts, host)
	}
	m.mu.RUnlock()
	sort.Slice(hosts, func(i, j int) bool { return hosts[i].ID < hosts[j].ID })
	return hosts, nil
}

// Put inserts or replaces the entire record keyed by host.ID.
func (m *Memory) Put(ctx context.Context, host model.Host) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.hosts == nil {
		m.hosts = make(map[string]model.Host)
	}
	m.hosts[host.ID] = host
	return nil
}

// Delete removes a host record. Deleting an absent ID succeeds.
func (m *Memory) Delete(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	delete(m.hosts, id)
	return nil
}
