package management

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"

	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/labstack/echo/v4"
)

// Optional interface keeps read-only embedders source compatible.
type configurationBackend interface {
	ConfigureManagementSession(context.Context, string, bridge.SessionConfig) (bridge.ManagedSession, error)
}

func configurationHandler(backend Backend) echo.HandlerFunc {
	return func(c echo.Context) error {
		media, _, err := mime.ParseMediaType(c.Request().Header.Get("Content-Type"))
		if err != nil || media != "application/json" {
			return echo.NewHTTPError(http.StatusUnsupportedMediaType)
		}
		c.Request().Body = http.MaxBytesReader(c.Response(), c.Request().Body, 8<<10)
		patch, err := decodeConfiguration(c.Request().Body)
		if err != nil {
			var large *http.MaxBytesError
			if errors.As(err, &large) {
				return echo.NewHTTPError(http.StatusRequestEntityTooLarge)
			}
			return c.JSON(http.StatusBadRequest, map[string]string{"code": "invalid_config", "message": "Expected model/provider/reasoning string fields or a separate permissions string; no nulls, duplicates or unknown fields"})
		}
		if err := patch.Validate(); err != nil {
			return c.JSON(http.StatusBadRequest, map[string]string{"code": "invalid_config", "message": err.Error()})
		}
		writer, ok := backend.(configurationBackend)
		if !ok {
			return echo.NewHTTPError(http.StatusNotImplemented)
		}
		session, err := writer.ConfigureManagementSession(c.Request().Context(), c.Param("id"), patch)
		if err == nil {
			return c.JSON(http.StatusOK, session)
		}
		var configErr *bridge.ConfigurationError
		code := http.StatusBadGateway
		message := "Host could not confirm configuration"
		category := "upstream_error"
		if errors.As(err, &configErr) {
			category, message = configErr.Code, configErr.Message
			switch configErr.Code {
			case "invalid_config":
				code = http.StatusBadRequest
			case "not_found":
				code = http.StatusNotFound
			case "conflict":
				code = http.StatusConflict
			case "unavailable":
				code = http.StatusServiceUnavailable
			case "forbidden":
				code = http.StatusForbidden
			case "unsupported":
				code = http.StatusNotImplemented
			case "timeout":
				code = http.StatusGatewayTimeout
			}
		}
		return c.JSON(code, map[string]string{"code": category, "message": message})
	}
}

// Decode explicitly: encoding/json struct decoding otherwise accepts duplicate
// keys and case-insensitive field names, and treats null as an omitted pointer.
func decodeConfiguration(r io.Reader) (bridge.SessionConfig, error) {
	var p bridge.SessionConfig
	d := json.NewDecoder(r)
	token, err := d.Token()
	if err != nil {
		return p, err
	}
	if token != json.Delim('{') {
		return p, errors.New("expected object")
	}
	seen := map[string]bool{}
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return p, err
		}
		key, ok := token.(string)
		if !ok || seen[key] {
			return p, errors.New("duplicate field")
		}
		seen[key] = true
		var value *string
		if err := d.Decode(&value); err != nil {
			return p, err
		}
		if value == nil {
			return p, errors.New("null field")
		}
		switch key {
		case "model":
			p.Model = value
		case "provider":
			p.Provider = value
		case "reasoning":
			p.Reasoning = value
		case "permissions":
			p.Permissions = value
		default:
			return p, errors.New("unknown field")
		}
	}
	if _, err := d.Token(); err != nil {
		return p, err
	}
	if _, err := d.Token(); err != io.EOF {
		if err != nil {
			return p, err
		}
		return p, errors.New("trailing JSON")
	}
	return p, nil
}
