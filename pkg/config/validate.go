package config

import (
	"crypto/tls"
	"errors"
	"math"
	"net"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/dariopb/perch/pkg/model"
)

// Validate normalizes options and loads their token files. It is also usable by
// embedders constructing Options directly (start with Defaults). Validation is
// transactional: options are unchanged on error. Host tokens are preserved
// unless overridden by TokenFile; HTTPToken is resolved from the chosen auth source.
func Validate(options *Options) error {
	if options == nil {
		return errors.New("config: missing options")
	}
	o := *options
	o.Hosts = append([]Host(nil), options.Hosts...)
	o.HTTPToken = ""
	switch o.Settings.Theme {
	case "":
		o.Settings.Theme = "system"
	case "system", "light", "dark":
	default:
		return bad("settings")
	}
	if o.StateDir != "" {
		return errors.New("config: state-dir is reserved; use the configuration file")
	}
	if o.DialTimeout <= 0 {
		return bad("dial-timeout")
	}
	if o.RequestTimeout <= 0 {
		return bad("request-timeout")
	}
	if o.ShutdownTimeout <= 0 {
		return bad("shutdown-timeout")
	}
	if err := ValidateLogging(o.LogLevel, o.LogFormat); err != nil {
		return err
	}
	switch o.TraceExporter {
	case "none", "stdout", "otlp":
	default:
		return bad("trace-exporter")
	}
	if math.IsNaN(o.TraceSampleRatio) || math.IsInf(o.TraceSampleRatio, 0) || o.TraceSampleRatio < 0 || o.TraceSampleRatio > 1 {
		return bad("trace-sample-ratio")
	}
	if o.OTelEndpoint != "" {
		u, err := safeURL(o.OTelEndpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return bad("otel-endpoint")
		}
	}
	if o.BasePath == "" || !strings.HasPrefix(o.BasePath, "/") || strings.ContainsAny(o.BasePath, "?#%\\") || hasControl(o.BasePath) {
		return bad("base-path")
	}
	for _, part := range strings.Split(o.BasePath, "/") {
		if part == "." || part == ".." {
			return bad("base-path")
		}
	}
	o.BasePath = path.Clean(o.BasePath)
	if (o.TLSCert == "") != (o.TLSKey == "") {
		return errors.New("config: tls-cert and tls-key must be supplied together")
	}
	if o.TLSCert != "" {
		if _, err := tls.LoadX509KeyPair(o.TLSCert, o.TLSKey); err != nil {
			return errors.New("config: cannot load TLS certificate/key pair")
		}
	}
	host, _, err := ParseListen(o.Listen)
	if err != nil {
		return err
	}
	o.HTTPToken, err = ResolveHTTPToken(o.AuthToken, o.AuthTokenFile)
	if err != nil {
		return err
	}
	if !IsLoopbackHost(host) {
		if o.HTTPToken == "" {
			return errors.New("config: non-loopback listen requires authentication")
		}
		if o.TLSCert == "" && !o.AllowInsecureListen {
			return errors.New("config: non-loopback listen requires TLS or allow-insecure-listen")
		}
	}
	seen := map[string]bool{}
	for i := range o.Hosts {
		h := &o.Hosts[i]
		if !model.ValidHostID(h.ID) {
			return errors.New("config: invalid host ID")
		}
		if seen[h.ID] {
			return errors.New("config: duplicate host ID")
		}
		seen[h.ID] = true
		u, err := safeURL(h.Endpoint)
		if err != nil || (u.Scheme != "ws" && u.Scheme != "wss") {
			return errors.New("config: invalid host endpoint")
		}
		if u.Scheme == "ws" && !IsLoopbackHost(u.Hostname()) && !o.AllowInsecureUpstream {
			return errors.New("config: non-loopback ws requires allow-insecure-upstream")
		}
		h.Endpoint = u.String()
		if len(h.Token) > 64<<10 || strings.ContainsAny(h.Token, "\r\n\x00") {
			return errors.New("config: invalid host token")
		}
		if h.TokenFile != "" {
			token, err := ReadTokenFile(h.TokenFile)
			if err != nil {
				return errors.New("config: invalid host token file")
			}
			h.Token = token
		}
	}
	*options = o
	return nil
}

func ValidateLogging(level, format string) error {
	switch level {
	case "debug", "info", "warn", "error":
	default:
		return bad("log-level")
	}
	switch format {
	case "json", "text":
		return nil
	default:
		return bad("log-format")
	}
}

// ParseListen accepts literal IPs, localhost and wildcard binds, never DNS-derived loopback.
func ParseListen(addr string) (string, string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || !validPort(port, true) || (host != "" && !strings.EqualFold(host, "localhost") && net.ParseIP(host) == nil) {
		return "", "", bad("listen")
	}
	return host, port, nil
}

func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validPort(port string, allowZero bool) bool {
	if port == "" {
		return false
	}
	for _, c := range port {
		if c < '0' || c > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(port)
	return err == nil && n <= 65535 && (n > 0 || allowZero && n == 0)
}

func hasControl(s string) bool {
	for _, c := range s {
		if c < 32 || c == 127 {
			return true
		}
	}
	return false
}

// safeURL rejects credentials rather than silently stripping them. Unknown
// query parameters are preserved; known secret keys are matched case-insensitively.
func safeURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Scheme == "" || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || strings.Contains(raw, "#") || hasControl(raw) || strings.ContainsAny(raw, "\\ ") {
		return nil, errors.New("invalid URL")
	}
	if strings.Contains(u.Hostname(), "%") {
		return nil, errors.New("invalid URL")
	}
	// url.Parse accepts unbracketed IPv6 and empty explicit ports; reject both.
	if strings.HasSuffix(u.Host, ":") || (strings.Count(u.Host, ":") > 1 && !strings.HasPrefix(u.Host, "[")) {
		return nil, errors.New("invalid URL")
	}
	if strings.HasPrefix(u.Host, "[") && net.ParseIP(u.Hostname()) == nil {
		return nil, errors.New("invalid URL")
	}
	if p := u.Port(); p != "" && !validPort(p, false) {
		return nil, errors.New("invalid URL")
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, errors.New("invalid URL query")
	}
	for key := range query {
		key = strings.ToLower(key)
		key = strings.NewReplacer("-", "", "_", "", ".", "").Replace(key)
		if strings.HasSuffix(key, "token") || strings.HasSuffix(key, "secret") || strings.HasSuffix(key, "password") {
			return nil, errors.New("credential-bearing URL")
		}
		switch key {
		case "tkn", "token", "accesstoken", "authtoken", "bearer", "bearertoken", "authorization", "auth", "apikey", "key", "password", "passwd", "secret", "clientsecret", "credential", "credentials":
			return nil, errors.New("credential-bearing URL")
		}
	}
	return u, nil
}
