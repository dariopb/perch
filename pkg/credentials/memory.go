// Package credentials stores upstream secrets separately from host records.
package credentials

import (
	"context"
	"sync"
)

// Memory is a process-local secret store with no persistence. Its zero value
// is ready to use. A Memory must not be copied after first use.
type Memory struct {
	mu      sync.RWMutex
	secrets map[string]string
}

// NewMemory returns an empty, independent secret store.
func NewMemory() *Memory { return &Memory{secrets: make(map[string]string)} }

// Get returns the secret for id, or an empty string if no secret is stored.
func (m *Memory) Get(ctx context.Context, id string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return m.secrets[id], nil
}

// Set inserts or replaces a secret verbatim, including an empty string.
func (m *Memory) Set(ctx context.Context, id, secret string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.secrets == nil {
		m.secrets = make(map[string]string)
	}
	m.secrets[id] = secret
	return nil
}

// Delete removes a secret. Deleting an absent ID succeeds.
func (m *Memory) Delete(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	delete(m.secrets, id)
	return nil
}
