package httpserver

import (
	"encoding/json"
	"errors"
	"log/slog"
	"mime"
	"net/url"
	"sort"
	"strings"

	"github.com/dariopb/perch/pkg/model"
	"github.com/labstack/echo/v4"
	"go.opentelemetry.io/otel/trace"
)

const reasonKey = "httpserver.reason"

// Reasons are static categories, never decoder/upstream error strings.
func (s *server) reject(c echo.Context, code, reason string) error {
	c.Set(reasonKey, reason)
	return model.Err(code, "")
}

func failureReason(err error) string {
	if model.ErrorCode(err) == "persistence_failed" {
		return "persistence_failed"
	}
	var e *model.Error
	if errors.As(err, &e) {
		switch e.Message {
		case "Insecure remote upstream is disabled":
			return "insecure_upstream_disabled"
		case "Invalid upstream endpoint":
			return "invalid_upstream_endpoint"
		case "Conflicting credentials", "Conflicting credential changes":
			return "conflicting_credentials"
		case "Invalid host metadata":
			return "invalid_host_metadata"
		case "Host ID cannot change":
			return "host_id_immutable"
		case "Host already exists":
			return "host_already_exists"
		case "Host not found":
			return "host_not_found"
		}
	}
	// Never include err.Error(), even at debug level: embedders/upstreams can
	// return credential-bearing errors. The generic code is enough otherwise.
	code := model.ErrorCode(err)
	if status, _ := errorStatus(code); status == 500 {
		return "internal"
	}
	return code
}

func reasonMessage(reason, fallback string) string {
	switch reason {
	case "persistence_failed":
		return "Changes could not be persisted or settings could not be loaded. Please retry."
	case "invalid_theme":
		return "Theme must be system, light or dark."
	case "insecure_upstream_disabled":
		return "Remote ws:// connections require --allow-insecure-upstream; otherwise use wss://. --allow-insecure-listen only affects browser access."
	case "invalid_host_id":
		return "Host ID must be 1–64 letters, digits, underscores or hyphens, starting with a letter or digit."
	case "invalid_host_metadata":
		return "Host ID is invalid or label exceeds 256 bytes."
	case "invalid_upstream_endpoint":
		return "Invalid upstream endpoint. Use ws:// or wss:// with a hostname and valid port, without userinfo or fragments."
	case "conflicting_credentials":
		return "Choose one matching token source or explicit credential clear, not conflicting credential changes."
	case "host_id_immutable":
		return "Host ID cannot change."
	case "host_already_exists":
		return "Host ID already exists."
	case "body_too_large":
		return "Request body exceeds the configured size limit."
	case "content_type":
		return "Request body must use Content-Type: application/json."
	case "json_object_required":
		return "Request body must be a JSON object."
	case "unknown_json_field":
		return "Request contains an unknown JSON field."
	case "json_type_mismatch":
		return "A request field has the wrong JSON type."
	case "malformed_json", "trailing_json":
		return "Request body is not a single valid JSON object."
	}
	return fallback
}

func (s *server) debug(c echo.Context, event string, attrs ...any) {
	if s.opts.Logger == nil || !s.opts.Logger.Enabled(c.Request().Context(), slog.LevelDebug) {
		return
	}
	base := []any{"method", c.Request().Method, "route", c.Path(), "request_id", c.Get("httpserver.requestID")}
	sc := trace.SpanContextFromContext(c.Request().Context())
	if sc.IsValid() {
		base = append(base, "trace_id", sc.TraceID().String(), "span_id", sc.SpanID().String())
	}
	s.opts.Logger.DebugContext(c.Request().Context(), event, append(base, attrs...)...)
}

func contentTypeCategory(raw string) string {
	if raw == "" {
		return "absent"
	}
	typ, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return "invalid"
	}
	if typ == "application/json" {
		return typ
	}
	return "other"
}

// debugBody reports a bounded structural summary, not a body dump. Only known
// top-level field names and host network coordinates are permitted. Paths,
// queries, labels and all content/credential values are never logged.
func (s *server) debugBody(c echo.Context, raw []byte) {
	if s.opts.Logger == nil || !s.opts.Logger.Enabled(c.Request().Context(), slog.LevelDebug) {
		return
	}
	payload := map[string]any{"bodyBytes": len(raw)}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		payload["shape"] = "invalid_or_non_object"
		s.debug(c, "http.request.payload", "payload", payload)
		return
	}
	payload["shape"] = "object"
	known := map[string]bool{"theme": true, "id": true, "label": true, "endpoint": true, "token": true, "clearCredential": true, "enabled": true, "title": true, "provider": true, "workingDirectories": true, "workingDirectory": true, "config": true, "archived": true, "text": true, "mode": true, "attachments": true, "cursor": true, "approved": true, "turnId": true, "answers": true, "offset": true, "order": true}
	present := []string{}
	unknown := 0
	for name := range fields {
		if known[name] {
			present = append(present, name)
		} else {
			unknown++
		}
	}
	sort.Strings(present)
	payload["fields"] = present
	payload["unknownFieldCount"] = unknown
	// Summary-only data is valid for every route; inspect host fields only on
	// registration/replacement, never arbitrary command/config/answer payloads.
	if c.Request().Method == "POST" && strings.HasSuffix(c.Path(), "/api/v1/hosts") || c.Request().Method == "PUT" && strings.HasSuffix(c.Path(), "/api/v1/hosts/:host") {
		secrets := []string{}
		if auth := c.Request().Header.Get("Authorization"); auth != "" {
			if _, value, ok := strings.Cut(auth, " "); ok {
				secrets = append(secrets, value)
			} else {
				secrets = append(secrets, auth)
			}
		}
		for _, cookie := range c.Request().Cookies() {
			secrets = append(secrets, cookie.Value)
		}
		var token string
		if value, ok := fields["token"]; ok {
			_ = json.Unmarshal(value, &token)
			payload["token"] = "[REDACTED]"
			if token != "" {
				secrets = append(secrets, token)
			}
		}
		var endpoint string
		if value, ok := fields["endpoint"]; ok && json.Unmarshal(value, &endpoint) == nil {
			payload["endpoint"] = endpointSummary(endpoint, &secrets)
		}
		if value, ok := fields["id"]; ok {
			var id string
			if json.Unmarshal(value, &id) == nil && model.ValidHostID(id) {
				payload["id"] = hideSecrets(id, secrets)
			} else {
				payload["id"] = "[INVALID]"
			}
		}
		if value, ok := fields["label"]; ok {
			var label string
			if json.Unmarshal(value, &label) == nil {
				payload["labelBytes"] = len(label)
			}
		}
		for _, name := range []string{"enabled", "clearCredential"} {
			if value, ok := fields[name]; ok {
				var b bool
				if json.Unmarshal(value, &b) == nil && string(value) != "null" {
					payload[name] = b
				} else {
					payload[name] = "[INVALID TYPE]"
				}
			}
		}
	}
	s.debug(c, "http.request.payload", "payload", payload)
}

func hideSecrets(value string, secrets []string) string {
	for _, secret := range secrets {
		if secret != "" && strings.Contains(value, secret) {
			return "[REDACTED]"
		}
	}
	return value
}

func endpointSummary(raw string, secrets *[]string) map[string]any {
	if len(raw) > 8192 {
		return map[string]any{"validShape": false, "endpointBytes": len(raw)}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "ws" && u.Scheme != "wss") {
		return map[string]any{"validShape": false}
	}
	if u.User != nil {
		*secrets = append(*secrets, u.User.Username())
		if password, ok := u.User.Password(); ok {
			*secrets = append(*secrets, password)
		}
	}
	// Treat every query value as sensitive, not just known token aliases. Query
	// keys, userinfo, paths and fragments are deliberately omitted.
	query, err := url.ParseQuery(u.RawQuery)
	for _, values := range query {
		*secrets = append(*secrets, values...)
	}
	return map[string]any{"validShape": true, "scheme": u.Scheme, "host": hideSecrets(u.Hostname(), *secrets), "port": hideSecrets(u.Port(), *secrets), "pathBytes": len(u.Path), "queryParams": len(query), "queryValid": err == nil, "userinfoPresent": u.User != nil, "fragmentPresent": u.Fragment != ""}
}
