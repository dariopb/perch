// Package webhead mounts the optional browser UI alongside the AHP host.
package webhead

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/dariopb/perch/pkg/config"
)

const prefix = "/ui"

// Head owns the browser API service, not the listener or the AHP host.
type Head interface {
	http.Handler
	URL() string
	Start(context.Context)
	Close() error
}

type Options struct {
	Enabled               bool
	AuthToken             string
	AuthTokenFile         string
	AllowInsecureListen   bool
	AllowInsecureUpstream bool
	Logger                *slog.Logger
}

func (o Options) Validate(noToken bool) error {
	switch {
	case !o.Enabled && (o.AuthToken != "" || o.AuthTokenFile != "" || o.AllowInsecureListen || o.AllowInsecureUpstream):
		return errors.New("web UI authorization and insecure transport options require --web-ui")
	case o.Enabled && o.AuthToken == "" && o.AuthTokenFile == "":
		return errors.New("--web-ui requires --auth-token or --auth-token-file")
	case o.AuthToken != "" && o.AuthTokenFile != "":
		return errors.New("--auth-token and --auth-token-file are mutually exclusive")
	case o.Enabled && noToken:
		return errors.New("--web-ui requires AHP connection authentication")
	}
	return nil
}

func (o Options) ValidateListen(addr string) error {
	host, _, err := config.ParseListen(addr)
	if err != nil {
		return err
	}
	if !config.IsLoopbackHost(host) && !o.AllowInsecureListen {
		return errors.New("--web-ui on a non-loopback listener requires --allow-insecure-listen")
	}
	return nil
}

func (o Options) ReadToken(bridgeToken string) (string, error) {
	if bridgeToken == "" {
		return "", errors.New("--web-ui requires AHP connection authentication")
	}
	token, err := config.ResolveHTTPToken(o.AuthToken, o.AuthTokenFile)
	if err != nil {
		return "", err
	}
	if token == "" || token == bridgeToken {
		return "", errors.New("web UI login token must be set and differ from the AHP connection token")
	}
	return token, nil
}

// Mount reserves /ui and the conventional root favicon path. Requests to
// the fallback and their response writers remain untouched.
func Mount(fallback, ui http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/favicon.ico" && r.Method == http.MethodGet {
			icon := r.Clone(r.Context())
			icon.URL.Path = prefix + "/favicon.ico"
			icon.URL.RawPath = ""
			ui.ServeHTTP(w, icon)
			return
		}
		if r.URL.Path == prefix || strings.HasPrefix(r.URL.Path, prefix+"/") {
			ui.ServeHTTP(w, r)
			return
		}
		fallback.ServeHTTP(w, r)
	})
}
