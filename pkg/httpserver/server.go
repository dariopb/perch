// Package httpserver mounts the application API without owning the service lifetime.
package httpserver

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/dariopb/perch/pkg/events"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/service"
	"github.com/dariopb/perch/pkg/webui"
	"github.com/labstack/echo/v4"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// Resource is an authorization request. Action is a fixed application verb,
// never a URL or RPC name. Empty handles denote collection/host scope.
// For read events, Session or Chat can be set independently: an authorizer must
// recognize either host-scoped handle without relying on the other being set.
type Resource struct {
	Action  string
	HostID  string
	Session string
	Chat    string
	Target  string
}

// Authorizer applies policy to every command, snapshot and event. Denials are
// always returned as a safe 403, irrespective of the supplied error's contents.
// Implement Authenticator as well to provide embedding-owned authentication.
type Authorizer interface {
	Authorize(context.Context, string, Resource) error
}

// Authenticator is an optional interface on Authorizer. It must authenticate
// from request headers/cookies, never query parameters, and return a stable
// nonempty principal. Its cookies, if any, remain subject to Origin/CSRF guards;
// for custom browser sessions use bootstrap sessions or implement CSRFValidator.
type Authenticator interface {
	Authenticate(*http.Request) (string, error)
}

// CSRFValidator optionally validates embedding-owned browser CSRF tokens.
// Origin checking still runs before this method. Bearer requests skip CSRF.
type CSRFValidator interface {
	ValidateCSRF(*http.Request, string) error
}

type Options struct {
	Logger               *slog.Logger
	TracerProvider       trace.TracerProvider
	Token                string
	AllowUnauthenticated bool // Embedding must restrict its listener to loopback.
	Authorizer           Authorizer
	Settings             SettingsStore // Shared UI preferences; nil uses private thread-safe memory.
	Assets               fs.FS         // Root contains css/ and js/, like webui.Assets().
	BasePath             string        // Optional explicit mount prefix; normally inferred from group.
	PublicOrigin         string        // Exact https://host[:port] for trusted TLS reverse proxies.
	SessionTTL           time.Duration
	MaxBodyBytes         int64
	Heartbeat            time.Duration
}

// API is the narrow adapter contract, exported for embedders and fake tests.
// Register is the convenience entry point for the concrete application service.
type API interface {
	Hosts() []model.Host
	Register(context.Context, model.HostInput) (model.Host, error)
	UpdateHost(context.Context, string, model.HostInput) (model.Host, error)
	RemoveHost(context.Context, string) error
	Connect(context.Context, string) error
	Disconnect(context.Context, string) error
	Sessions(context.Context, string) (model.Catalog, error)
	Session(context.Context, string, string) (model.Session, error)
	Chat(context.Context, string, string, string) (model.Chat, error)
	Execute(context.Context, model.Command) (model.Operation, error)
	Operation(string, string) (model.Operation, error)
	Resolve(context.Context, string, model.ResolveConfig) (*ahptypes.ResolveSessionConfigResult, error)
	Completions(context.Context, string, string, string, model.Completion) (*ahptypes.CompletionsResult, error)
	Subscribe(string, events.Filter) *events.Subscription
}

type server struct {
	svc       API
	opts      Options
	base      string
	auth      *sessions
	cursorKey string
	tracer    trace.Tracer
}

func Register(group *echo.Group, svc *service.Service, opts Options) error {
	if svc == nil {
		return fmt.Errorf("httpserver: service is required")
	}
	return RegisterAPI(group, svc, opts)
}

// RegisterAPI installs handlers only. It does not bind, run, or shut down API.
func RegisterAPI(group *echo.Group, svc API, opts Options) error {
	if group == nil || svc == nil {
		return fmt.Errorf("httpserver: group and service are required")
	}
	_, custom := opts.Authorizer.(Authenticator)
	if opts.Token == "" && !opts.AllowUnauthenticated && !custom {
		return fmt.Errorf("httpserver: authentication must be configured")
	}
	if opts.SessionTTL == 0 {
		opts.SessionTTL = 12 * time.Hour
	}
	if opts.SessionTTL < time.Minute || opts.SessionTTL > 7*24*time.Hour {
		return fmt.Errorf("httpserver: session lifetime out of range")
	}
	if opts.MaxBodyBytes == 0 {
		opts.MaxBodyBytes = 1 << 20
	}
	if opts.MaxBodyBytes < 1 {
		return fmt.Errorf("httpserver: invalid body limit")
	}
	if opts.Heartbeat == 0 {
		opts.Heartbeat = 15 * time.Second
	}
	if opts.Heartbeat < time.Millisecond {
		return fmt.Errorf("httpserver: invalid heartbeat")
	}
	if opts.PublicOrigin != "" && !validOrigin(opts.PublicOrigin) {
		return fmt.Errorf("httpserver: invalid public origin")
	}
	if opts.TracerProvider == nil {
		opts.TracerProvider = noop.NewTracerProvider()
	}
	if opts.Settings == nil {
		opts.Settings = &memorySettings{value: model.Settings{Theme: "system"}}
	}
	if opts.Assets == nil {
		opts.Assets = webui.Assets()
	}
	s := &server{svc: svc, opts: opts, auth: newSessions(opts.SessionTTL), cursorKey: randomID(), tracer: opts.TracerProvider.Tracer("github.com/dariopb/perch/pkg/httpserver")}
	// Echo does not expose a group's prefix. Registered route templates do; the
	// shell infers it from its own route, avoiding global Echo configuration.
	if opts.BasePath != "" {
		if !validBase(opts.BasePath) {
			return fmt.Errorf("httpserver: invalid base path")
		}
		s.base = strings.TrimRight(opts.BasePath, "/")
	}
	add := func(method, path string, h echo.HandlerFunc, protected bool) {
		group.Add(method, path, s.wrap(h, protected))
	}
	add(http.MethodGet, "/healthz", func(c echo.Context) error { return c.JSON(200, map[string]string{"status": "ok"}) }, false)
	add(http.MethodGet, "/readyz", func(c echo.Context) error { return c.JSON(200, map[string]string{"status": "ready"}) }, false)
	add(http.MethodGet, "", s.shell, false)
	add(http.MethodGet, "/", s.shell, false)
	add(http.MethodGet, "/assets/*", s.asset, false)
	add(http.MethodGet, "/favicon.ico", func(c echo.Context) error {
		return s.serveAsset(c, "perch.png")
	}, false)
	add(http.MethodGet, "/api/v1/auth", s.authInfo, true)
	add(http.MethodPost, "/api/v1/login", s.login, false)
	add(http.MethodPost, "/api/v1/logout", s.logout, true)
	s.routes(add)
	return nil
}

func randomID() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("httpserver: secure random source unavailable")
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}
func (s *server) mount(c echo.Context) string {
	if s.base != "" {
		return s.base
	}
	p := c.Path()
	for _, suffix := range []string{"/api/v1/", "/assets/"} {
		if i := strings.Index(p, suffix); i >= 0 {
			return strings.TrimRight(p[:i], "/")
		}
	}
	return strings.TrimRight(p, "/")
}
func (s *server) shell(c echo.Context) error {
	c.Response().Header().Set(echo.HeaderContentType, "text/html; charset=utf-8")
	return webui.Shell(c.Response(), s.mount(c))
}
func (s *server) asset(c echo.Context) error {
	return s.serveAsset(c, c.Param("*"))
}

func (s *server) serveAsset(c echo.Context, name string) error {
	if !fs.ValidPath(name) || strings.HasPrefix(name, ".") {
		return s.fail(c, "not_found")
	}
	file, err := s.opts.Assets.Open(name)
	if err != nil {
		return s.fail(c, "not_found")
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil || stat.IsDir() {
		return s.fail(c, "not_found")
	}
	// Stream only allowlisted asset types; no directory listings or HTML assets.
	typ := ""
	switch {
	case strings.HasSuffix(name, ".js"):
		typ = "text/javascript; charset=utf-8"
	case strings.HasSuffix(name, ".css"):
		typ = "text/css; charset=utf-8"
	case strings.HasSuffix(name, ".svg"):
		typ = "image/svg+xml"
	case name == "perch.png":
		typ = "image/png"
	}
	if typ == "" {
		return s.fail(c, "not_found")
	}
	return c.Stream(http.StatusOK, typ, file)
}

func (s *server) wrap(h echo.HandlerFunc, protected bool) echo.HandlerFunc {
	return func(c echo.Context) error {
		start := time.Now()
		id := randomID()
		c.Set("httpserver.requestID", id)
		header := c.Response().Header()
		header.Set("X-Request-ID", id)
		header.Set("Cache-Control", "no-store")
		header.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; media-src data:; font-src 'self'; connect-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'; object-src 'none'")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Referrer-Policy", "no-referrer")
		header.Set("X-Frame-Options", "DENY")
		route := c.Path()
		method := c.Request().Method
		meaningful := strings.Contains(route, "/api/v1/")
		if meaningful {
			ctx, span := s.tracer.Start(c.Request().Context(), method+" "+route, trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attribute.String("http.request.method", method), attribute.String("http.route", route), attribute.String("request.id", id)))
			c.SetRequest(c.Request().WithContext(ctx))
			defer func() {
				status := c.Response().Status
				span.SetAttributes(attribute.Int("http.response.status_code", status))
				if status >= 500 {
					span.SetStatus(codes.Error, "request failed")
				}
				if code, ok := c.Get("httpserver.errorCode").(string); ok {
					span.SetAttributes(attribute.String("error.code", code), attribute.String("error.reason", fmt.Sprint(c.Get(reasonKey))))
				}
				span.End()
				if s.opts.Logger != nil {
					attrs := []any{"method", method, "route", route, "status", status, "duration_ms", float64(time.Since(start)) / float64(time.Millisecond), "request_id", id}
					if code, ok := c.Get("httpserver.errorCode").(string); ok {
						attrs = append(attrs, "error_code", code, "reason", c.Get(reasonKey), "stage", c.Get("httpserver.stage"))
					}
					if sc := span.SpanContext(); sc.IsValid() {
						attrs = append(attrs, "trace_id", sc.TraceID().String(), "span_id", sc.SpanID().String())
					}
					s.opts.Logger.InfoContext(ctx, "http.request", attrs...)
				}
			}()
		}
		if meaningful {
			s.debug(c, "http.request.received", "content_length", c.Request().ContentLength, "content_type", contentTypeCategory(c.Request().Header.Get("Content-Type")), "authorization_present", c.Request().Header.Get("Authorization") != "")
		}
		c.Set("httpserver.stage", "origin")
		if mutation(method) {
			if !s.sameOrigin(c) {
				c.Set(reasonKey, "cross_origin")
				return s.fail(c, "forbidden")
			}
		}
		if protected {
			c.Set("httpserver.stage", "authentication")
			if err := s.authenticate(c); err != nil {
				c.Set(reasonKey, "authentication_failed")
				return s.fail(c, "unauthorized")
			}
			c.Set("httpserver.stage", "csrf")
			if mutation(method) && !s.csrf(c) {
				c.Set(reasonKey, "csrf_failed")
				return s.fail(c, "forbidden")
			}
		}
		c.Set("httpserver.stage", "handler")
		err := h(c)
		if err != nil && !c.Response().Committed {
			if c.Get(reasonKey) == nil {
				c.Set(reasonKey, failureReason(err))
			}
			return s.fail(c, model.ErrorCode(err))
		}
		return err
	}
}
func mutation(method string) bool {
	return method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions
}
func principal(c echo.Context) string { v, _ := c.Get("httpserver.principal").(string); return v }
func (s *server) allowed(c echo.Context, r Resource) bool {
	return s.allowedContext(c.Request().Context(), principal(c), r)
}
func (s *server) allowedContext(ctx context.Context, p string, r Resource) bool {
	return s.opts.Authorizer == nil || s.opts.Authorizer.Authorize(ctx, p, r) == nil
}
func (s *server) fail(c echo.Context, code string) error {
	status, message := errorStatus(code)
	if status == 500 {
		code = "internal"
	}
	reason, _ := c.Get(reasonKey).(string)
	if reason == "" {
		reason = code
	}
	c.Set(reasonKey, reason)
	c.Set("httpserver.errorCode", code)
	message = reasonMessage(reason, message)
	s.debug(c, "http.request.rejected", "error_code", code, "reason", reason, "stage", c.Get("httpserver.stage"))
	return c.JSON(status, map[string]any{"error": map[string]string{"code": code, "reason": reason, "message": message, "requestId": fmt.Sprint(c.Get("httpserver.requestID"))}})
}
func errorStatus(code string) (int, string) {
	switch code {
	case "invalid_request":
		return 400, "Invalid request"
	case "unauthorized":
		return 401, "Authentication required"
	case "forbidden":
		return 403, "Access denied"
	case "not_found":
		return 404, "Resource not found"
	case "conflict":
		return 409, "Request conflicts with current state"
	case "body_too_large":
		return 413, "Request body is too large"
	case "unsupported":
		return 422, "Operation is not supported"
	case "limit_exceeded":
		return 429, "Resource limit exceeded"
	case "upstream_error":
		return 502, "Upstream operation failed"
	case "persistence_failed":
		return 503, "Settings or host changes could not be persisted. Please retry."
	case "host_unavailable", "unavailable":
		return 503, "Service or host unavailable"
	case "timeout":
		return 504, "Operation timed out"
	default:
		return 500, "Request could not be completed"
	}
}
func writeJSON(c echo.Context, status int, v any, err error) error {
	if err != nil {
		return err
	}
	return c.JSON(status, v)
}
func jsonBytes(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
