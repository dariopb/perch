package observability

import (
	"io"
	"log/slog"
)

// NewLogger creates a logger for a validated level and format. It does not
// change the process-wide logger.
func NewLogger(w io.Writer, level, format string) *slog.Logger {
	var minimum slog.Level
	_ = minimum.UnmarshalText([]byte(level))
	opts := &slog.HandlerOptions{Level: minimum}
	if format == "text" {
		return slog.New(slog.NewTextHandler(w, opts))
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}
