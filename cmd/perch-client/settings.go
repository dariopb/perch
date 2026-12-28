package main

import (
	"context"
	"sync"

	"github.com/dariopb/perch/pkg/model"
)

// Memory-only embedding still honors the initial theme, without selecting a
// persistence path or sharing settings with other server instances.
type memorySettings struct {
	mu    sync.RWMutex
	value model.Settings
}

func (m *memorySettings) GetSettings(ctx context.Context) (model.Settings, error) {
	if err := ctx.Err(); err != nil {
		return model.Settings{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.value, nil
}

func (m *memorySettings) PutSettings(ctx context.Context, value model.Settings) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.value = value
	return nil
}
