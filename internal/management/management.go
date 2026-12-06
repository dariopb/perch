// Package management composes the management API and the existing WebSocket
// handler on a single HTTP listener.
package management

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/labstack/echo/v4"
)

// Backend provides management snapshots and session disposal. Implementations
// must support concurrent requests. Stopping an externally owned session only
// disconnects it; it must not terminate the external host.
type Backend interface {
	ManagementSessions() []bridge.ManagedSession
	ManagementSession(id string) (bridge.ManagedSession, bool)
	StopManagementSession(id string) bool
	ManagementConnections() int
}

// New routes /api and its subtree to an authenticated, non-cacheable JSON API.
// WebSocket requests are routed through Echo at /ahp-bridge only, with ws's own auth policy.
// With no token configured, API requests carrying Origin are forbidden to
// prevent browser access to an unauthenticated local listener. No CORS is added.
func New(backend Backend, ws http.Handler, token string) http.Handler {
	e := echo.New()
	e.HideBanner = true
	e.HidePort = true
	e.HTTPErrorHandler = func(err error, c echo.Context) {
		if c.Response().Committed {
			return
		}
		code := http.StatusInternalServerError
		if he, ok := err.(*echo.HTTPError); ok {
			code = he.Code
		}
		_ = c.JSON(code, map[string]string{"message": http.StatusText(code)})
	}

	status := func(c echo.Context) error {
		return c.JSON(http.StatusOK, struct {
			Sessions    int                       `json:"sessions"`
			Connections bridge.ManagedConnections `json:"connections"`
		}{len(backend.ManagementSessions()), bridge.ManagedConnections{AHP: backend.ManagementConnections()}})
	}
	e.GET("/api", status)
	e.GET("/api/", status)
	e.GET("/api/sessions", func(c echo.Context) error {
		sessions := backend.ManagementSessions()
		if sessions == nil {
			sessions = []bridge.ManagedSession{}
		}
		return c.JSON(http.StatusOK, struct {
			Sessions []bridge.ManagedSession `json:"sessions"`
		}{sessions})
	})
	e.GET("/api/sessions/:id", func(c echo.Context) error {
		session, ok := backend.ManagementSession(c.Param("id"))
		if !ok {
			return echo.ErrNotFound
		}
		return c.JSON(http.StatusOK, session)
	})
	e.PUT("/api/sessions/:id/config", configurationHandler(backend))
	e.PATCH("/api/sessions/:id/config", configurationHandler(backend))
	stop := func(c echo.Context) error {
		if !backend.StopManagementSession(c.Param("id")) {
			return echo.ErrNotFound
		}
		return c.NoContent(http.StatusNoContent)
	}
	e.DELETE("/api/sessions/:id", stop)
	e.POST("/api/sessions/:id/stop", stop)
	// Override Echo's automatic OPTIONS response: unsupported methods must
	// return JSON errors rather than an implicit preflight success.
	for _, path := range []string{"/api", "/api/", "/api/sessions", "/api/sessions/:id", "/api/sessions/:id/stop", "/api/sessions/:id/config"} {
		e.OPTIONS(path, func(c echo.Context) error { return echo.ErrMethodNotAllowed })
	}

	e.GET("/ahp-bridge", echo.WrapHandler(ws))

	want := sha256.Sum256([]byte(token))
	e.Pre(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			r := c.Request()
			if r.URL.Path != "/api" && !strings.HasPrefix(r.URL.Path, "/api/") {
				return next(c)
			}
			c.Response().Header().Set("Cache-Control", "no-store")
			code := 0
			if token == "" {
				if _, present := r.Header["Origin"]; present {
					code = http.StatusForbidden
				}
			} else {
				got := sha256.Sum256([]byte(requestToken(r)))
				if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
					code = http.StatusUnauthorized
				}
			}
			if code != 0 {
				return echo.NewHTTPError(code)
			}
			return next(c)
		}
	})
	return e
}

// An explicitly supplied Authorization header takes precedence over query
// credentials, including when it is malformed or contains the wrong token.
func requestToken(r *http.Request) string {
	if authorization := r.Header.Get("Authorization"); authorization != "" {
		parts := strings.Fields(authorization)
		if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			return parts[1]
		}
		return ""
	}
	q := r.URL.Query()
	if token := q.Get("tkn"); token != "" {
		return token
	}
	return q.Get("token")
}
