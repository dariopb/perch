package webhead

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/dariopb/perch/pkg/ahpclient"
	"github.com/dariopb/perch/pkg/config"
	"github.com/dariopb/perch/pkg/credentials"
	"github.com/dariopb/perch/pkg/httpserver"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/registry"
	"github.com/dariopb/perch/pkg/service"
	"github.com/labstack/echo/v4"
)

const hostID = "local"

type localPolicy struct{}

func (localPolicy) Authorize(_ context.Context, _ string, r httpserver.Resource) error {
	switch r.Action {
	case "host.list", "host.read", "host.connect", "host.disconnect":
	default:
		if strings.HasPrefix(r.Action, "host.") {
			return errors.New("the embedded host is managed by perch")
		}
	}
	if r.HostID != "" && r.HostID != hostID {
		return errors.New("only the embedded host is available")
	}
	return nil
}

type head struct {
	handler      http.Handler
	service      *service.Service
	started      atomic.Bool
	browserURL   string
	loopbackOnly bool
	logger       *slog.Logger
}

func New(addr net.Addr, bridgeToken, browserToken string, opts Options) (Head, error) {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok || tcp.Port == 0 {
		return nil, errors.New("--web-ui requires a bound TCP listener")
	}
	if err := opts.ValidateListen(tcp.String()); err != nil {
		return nil, err
	}
	if bridgeToken == "" || browserToken == "" || bridgeToken == browserToken {
		return nil, errors.New("--web-ui requires distinct AHP and browser login tokens")
	}
	upstream := *tcp
	if upstream.IP.IsUnspecified() {
		if upstream.IP.To4() != nil {
			upstream.IP = net.IPv4(127, 0, 0, 1)
		} else {
			upstream.IP = net.IPv6loopback
		}
	}
	if !upstream.IP.IsLoopback() && !opts.AllowInsecureUpstream {
		return nil, errors.New("--web-ui over a non-loopback AHP upstream requires --allow-insecure-upstream")
	}
	ctx := context.Background()
	endpoint := url.URL{Scheme: "ws", Host: upstream.String(), Path: "/ahp-bridge"}
	hosts, secrets := registry.NewMemory(), credentials.NewMemory()
	if err := hosts.Put(ctx, model.Host{ID: hostID, Label: "Perch", Endpoint: endpoint.String(), Enabled: true}); err != nil {
		return nil, err
	}
	if err := secrets.Set(ctx, hostID, bridgeToken); err != nil {
		return nil, err
	}
	svc, err := service.New(service.Options{
		Backend:  ahpclient.New(ahpclient.Options{Logger: opts.Logger, DisableProxy: true}),
		Registry: hosts, Secrets: secrets, MaxHosts: 1, Logger: opts.Logger,
		AllowInsecureUpstream: opts.AllowInsecureUpstream,
	})
	if err != nil {
		return nil, err
	}
	e := echo.New()
	browserURL := url.URL{Scheme: "http", Host: endpoint.Host, Path: prefix + "/"}
	h := &head{handler: e, service: svc, browserURL: browserURL.String(), loopbackOnly: tcp.IP.IsLoopback(), logger: opts.Logger}
	if err := httpserver.Register(e.Group(prefix), svc, httpserver.Options{Token: browserToken, Authorizer: localPolicy{}, Logger: opts.Logger}); err != nil {
		_ = h.Close()
		return nil, err
	}
	return h, nil
}

func (h *head) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = strings.Trim(r.Host, "[]")
	}
	if h.loopbackOnly && !config.IsLoopbackHost(host) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if !h.started.Load() {
		http.Error(w, "web UI unavailable", http.StatusServiceUnavailable)
		return
	}
	h.handler.ServeHTTP(w, r)
}

func (h *head) URL() string { return h.browserURL }

func (h *head) Start(ctx context.Context) {
	h.started.Store(true)
	if h.logger != nil {
		if !h.loopbackOnly {
			h.logger.Warn("plaintext web UI listener explicitly enabled; use only on a trusted network")
		}
		h.logger.Info("web UI started", "base_path", prefix)
	}
	go func() {
		if err := h.service.Connect(ctx, hostID); err != nil && ctx.Err() == nil && h.logger != nil {
			h.logger.Warn("web UI could not connect to the local AHP host", "error_code", model.ErrorCode(err))
		}
	}()
}

func (h *head) Close() error {
	h.started.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return h.service.Shutdown(ctx)
}
