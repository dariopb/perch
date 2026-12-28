package httpserver

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v4"
)

const cookieName = "ahp_browser_session"

type browserSession struct {
	principal, csrf string
	expires         time.Time
}
type sessions struct {
	mu    sync.Mutex
	items map[string]browserSession
	ttl   time.Duration
}

func newSessions(ttl time.Duration) *sessions {
	return &sessions{items: make(map[string]browserSession), ttl: ttl}
}
func (s *sessions) create(p string) (string, browserSession, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, v := range s.items {
		if !now.Before(v.expires) {
			delete(s.items, k)
		}
	}
	if len(s.items) >= 1024 {
		return "", browserSession{}, false
	}
	id := randomID()
	v := browserSession{principal: p, csrf: randomID(), expires: now.Add(s.ttl)}
	s.items[id] = v
	return id, v, true
}
func (s *sessions) get(id string) (browserSession, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.items[id]
	if ok && !time.Now().Before(v.expires) {
		delete(s.items, id)
		return browserSession{}, false
	}
	return v, ok
}
func (s *sessions) remove(id string) { s.mu.Lock(); defer s.mu.Unlock(); delete(s.items, id) }
func constantEqual(a, b string) bool {
	aa := sha256.Sum256([]byte(a))
	bb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(aa[:], bb[:]) == 1
}
func validOrigin(origin string) bool {
	u, err := url.Parse(origin)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == ""
}
func validBase(base string) bool {
	if !strings.HasPrefix(base, "/") || strings.ContainsAny(base, "?#\\%\"<> ") {
		return false
	}
	for _, r := range base {
		if r <= 32 || r == 127 {
			return false
		}
	}
	for _, p := range strings.Split(base, "/") {
		if p == "." || p == ".." || strings.Contains(p, ":") {
			return false
		}
	}
	return !strings.Contains(base, "//")
}
func (s *server) origin(c echo.Context) string {
	if s.opts.PublicOrigin != "" {
		return s.opts.PublicOrigin
	}
	scheme := "http"
	if c.Request().TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + c.Request().Host
}
func (s *server) sameOrigin(c echo.Context) bool {
	r := c.Request()
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	o := r.Header.Get("Origin")
	if o != "" && (!validOrigin(o) || o != s.origin(c)) {
		return false
	}
	// Do not trust Forwarded/X-Forwarded-* without an explicit PublicOrigin.
	return true
}
func (s *server) loopbackHost(c echo.Context) bool {
	h := c.Request().Host
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	h = strings.Trim(h, "[]")
	return strings.EqualFold(h, "localhost") || (net.ParseIP(h) != nil && net.ParseIP(h).IsLoopback())
}
func (s *server) authenticate(c echo.Context) error {
	r := c.Request()
	auth := r.Header.Get("Authorization")
	if auth != "" {
		if strings.HasPrefix(auth, "Bearer ") && s.opts.Token != "" && constantEqual(strings.TrimPrefix(auth, "Bearer "), s.opts.Token) {
			c.Set("httpserver.principal", "operator")
			c.Set("httpserver.bearer", true)
			return nil
		}
		if a, ok := s.opts.Authorizer.(Authenticator); ok {
			p, err := a.Authenticate(r)
			if err == nil && p != "" {
				c.Set("httpserver.principal", p)
				c.Set("httpserver.custom", true)
				c.Set("httpserver.bearer", strings.HasPrefix(auth, "Bearer "))
				return nil
			}
		}
		return errors.New("unauthorized")
	}
	if cookie, err := r.Cookie(cookieName); err == nil {
		if v, ok := s.auth.get(cookie.Value); ok {
			c.Set("httpserver.principal", v.principal)
			c.Set("httpserver.session", v)
			return nil
		}
		// Expired/invalid cookies must not fall through to unauthenticated mode.
		return errors.New("unauthorized")
	}
	if a, ok := s.opts.Authorizer.(Authenticator); ok {
		p, err := a.Authenticate(r)
		if err == nil && p != "" {
			c.Set("httpserver.principal", p)
			c.Set("httpserver.custom", true)
			return nil
		}
	}
	if s.opts.AllowUnauthenticated && s.loopbackHost(c) {
		c.Set("httpserver.principal", "loopback")
		return nil
	}
	return errors.New("unauthorized")
}
func (s *server) csrf(c echo.Context) bool {
	if bearer, _ := c.Get("httpserver.bearer").(bool); bearer {
		return true
	}
	if v, ok := c.Get("httpserver.session").(browserSession); ok {
		return c.Request().Header.Get("Origin") == s.origin(c) && constantEqual(c.Request().Header.Get("X-CSRF-Token"), v.csrf)
	}
	if custom, _ := c.Get("httpserver.custom").(bool); custom {
		validator, ok := s.opts.Authorizer.(CSRFValidator)
		return ok && c.Request().Header.Get("Origin") == s.origin(c) && validator.ValidateCSRF(c.Request(), principal(c)) == nil
	}
	// Explicit unauthenticated automation can omit Origin, but cannot use simple
	// form requests; hostile browser requests carry Origin/Sec-Fetch-Site and
	// cannot set application/json without a preflight (we install no CORS).
	return s.opts.AllowUnauthenticated && c.Request().Header.Get("Origin") == "" && c.Request().Header.Get("Sec-Fetch-Site") == "" && isJSON(c.Request())
}
func (s *server) setCookie(c echo.Context, id string, v browserSession) {
	path := s.mount(c)
	if path == "" {
		path = "/"
	} else {
		path += "/"
	}
	c.SetCookie(&http.Cookie{Name: cookieName, Value: id, Path: path, HttpOnly: true, Secure: strings.HasPrefix(s.origin(c), "https://"), SameSite: http.SameSiteStrictMode, Expires: v.expires, MaxAge: int(s.opts.SessionTTL.Seconds())})
}
func (s *server) authInfo(c echo.Context) error {
	if v, ok := c.Get("httpserver.session").(browserSession); ok {
		return c.JSON(200, map[string]string{"principal": v.principal, "csrfToken": v.csrf})
	}
	if principal(c) == "loopback" {
		// GET creates no agent-side state. Only same-origin browser reads can obtain
		// the token, and cookie login is protected against cross-site navigations.
		if c.Request().Header.Get("Sec-Fetch-Site") == "cross-site" {
			return s.fail(c, "forbidden")
		}
		id, v, ok := s.auth.create(principal(c))
		if !ok {
			return s.fail(c, "limit_exceeded")
		}
		s.setCookie(c, id, v)
		return c.JSON(200, map[string]string{"principal": v.principal, "csrfToken": v.csrf})
	}
	return c.JSON(200, map[string]string{"principal": principal(c), "csrfToken": ""})
}
func (s *server) login(c echo.Context) error {
	// Login CSRF: require same-origin Origin, not merely absent Origin.
	if c.Request().Header.Get("Origin") != s.origin(c) {
		return s.fail(c, "forbidden")
	}
	var in struct {
		Token string `json:"token"`
	}
	if err := s.decode(c, &in, false); err != nil {
		return err
	}
	if s.opts.Token == "" || !constantEqual(in.Token, s.opts.Token) {
		return s.fail(c, "unauthorized")
	}
	id, v, ok := s.auth.create("operator")
	if !ok {
		return s.fail(c, "limit_exceeded")
	}
	if old, err := c.Request().Cookie(cookieName); err == nil {
		s.auth.remove(old.Value)
	}
	s.setCookie(c, id, v)
	return c.JSON(200, map[string]string{"principal": v.principal, "csrfToken": v.csrf})
}
func (s *server) logout(c echo.Context) error {
	if err := s.decode(c, &struct{}{}, true); err != nil {
		return err
	}
	if old, err := c.Request().Cookie(cookieName); err == nil {
		s.auth.remove(old.Value)
	}
	path := s.mount(c)
	if path == "" {
		path = "/"
	} else {
		path += "/"
	}
	c.SetCookie(&http.Cookie{Name: cookieName, Value: "", Path: path, MaxAge: -1, Expires: time.Unix(1, 0), HttpOnly: true, Secure: strings.HasPrefix(s.origin(c), "https://"), SameSite: http.SameSiteStrictMode})
	return c.NoContent(204)
}
