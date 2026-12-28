package httpserver

import (
	"context"
	"sync"

	"github.com/dariopb/perch/pkg/model"
	"github.com/labstack/echo/v4"
)

// SettingsStore persists shared trusted-operator UI preferences, not per-browser
// state or server startup configuration. Implementations must be concurrency-safe;
// PutSettings must not report success until persistence has completed.
// RegisterAPI uses a private in-memory store when Options.Settings is nil.
type SettingsStore interface {
	GetSettings(context.Context) (model.Settings, error)
	PutSettings(context.Context, model.Settings) error
}

type memorySettings struct {
	mu    sync.RWMutex
	value model.Settings
}

func (m *memorySettings) GetSettings(context.Context) (model.Settings, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.value, nil
}

func (m *memorySettings) PutSettings(_ context.Context, value model.Settings) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.value = value
	return nil
}

func validTheme(theme string) bool {
	return theme == "system" || theme == "light" || theme == "dark"
}

func (s *server) getSettings(c echo.Context) error {
	c.Set("httpserver.stage", "settings_read")
	value, err := s.opts.Settings.GetSettings(c.Request().Context())
	if err != nil || !validTheme(value.Theme) {
		return s.reject(c, "persistence_failed", "persistence_failed")
	}
	return c.JSON(200, value)
}

func (s *server) putSettings(c echo.Context) error {
	var value model.Settings
	if err := s.decode(c, &value, false); err != nil {
		return err
	}
	if !validTheme(value.Theme) {
		return s.reject(c, "invalid_request", "invalid_theme")
	}
	c.Set("httpserver.stage", "settings_write")
	if err := s.opts.Settings.PutSettings(c.Request().Context(), value); err != nil {
		// Store errors may contain paths, credentials or arbitrary embedder text.
		return s.reject(c, "persistence_failed", "persistence_failed")
	}
	return c.JSON(200, value)
}
