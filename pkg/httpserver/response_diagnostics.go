package httpserver

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"

	"github.com/dariopb/perch/pkg/model"
	"github.com/labstack/echo/v4"
)

func diagnosticID(id string) string {
	if id == "" {
		return ""
	}
	hash := sha256.Sum256([]byte(id))
	return "sha256:" + hex.EncodeToString(hash[:8])
}

func lifecycleSummary(value string) string {
	switch value {
	case "creating", "ready", "failed":
		return value
	default:
		return "unknown"
	}
}

func hostStateSummary(h model.Host) map[string]any {
	status := h.Status
	switch status {
	case "connected", "connecting", "disconnected", "reconnecting", "failed":
	default:
		status = "unknown"
	}
	return map[string]any{"host_id": diagnosticID(h.ID), "status": status, "generation": h.Generation, "enabled": h.Enabled, "has_credential": h.HasCredential}
}

func (s *server) debugHostState(c echo.Context, event, id string) {
	if s.opts.Logger == nil || !s.opts.Logger.Enabled(c.Request().Context(), slog.LevelDebug) {
		return
	}
	for _, h := range s.svc.Hosts() {
		if h.ID == id {
			s.debug(c, event, "host", hostStateSummary(h))
			return
		}
	}
	s.debug(c, event, "host_id", diagnosticID(id), "status", "not_registered")
}
