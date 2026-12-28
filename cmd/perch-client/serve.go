package main

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/dariopb/perch/pkg/ahpclient"
	"github.com/dariopb/perch/pkg/config"
	"github.com/dariopb/perch/pkg/credentials"
	"github.com/dariopb/perch/pkg/httpserver"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/observability"
	"github.com/dariopb/perch/pkg/persistence"
	"github.com/dariopb/perch/pkg/registry"
	"github.com/dariopb/perch/pkg/service"
	"github.com/labstack/echo/v4"
)

func serve(ctx context.Context, o config.Options, output, traceOutput io.Writer) error {
	logger := observability.NewLogger(output, o.LogLevel, o.LogFormat)
	setupCtx, setupCancel := context.WithTimeout(ctx, o.DialTimeout)
	tp, flush, err := newTelemetry(setupCtx, o, traceOutput)
	setupCancel()
	if err != nil {
		return err
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.Background(), o.ShutdownTimeout)
		defer cancel()
		if err := flush(flushCtx); err != nil {
			logger.Warn("telemetry shutdown failed")
		}
	}()

	// The CLI always resolves ConfigPath. Embedders/tests that leave it empty
	// explicitly get memory-only stores and no filesystem side effects.
	var file *persistence.File
	var hosts service.Registry = registry.NewMemory()
	var secrets service.SecretStore = credentials.NewMemory()
	if o.ConfigPath != "" {
		file, err = persistence.New(o.ConfigPath, o)
		if err != nil {
			return safeError("perch-client: persistence setup failed")
		}
		hosts, secrets = file.Registry(), file.Secrets()
	}
	backend := ahpclient.New(ahpclient.Options{DialTimeout: o.DialTimeout, RequestTimeout: o.RequestTimeout, Logger: logger, TracerProvider: tp})
	svc, err := service.New(service.Options{
		Backend: backend, Registry: hosts, Secrets: secrets,
		Logger: logger, TracerProvider: tp, AllowInsecureUpstream: o.AllowInsecureUpstream, RequestTimeout: o.RequestTimeout,
	})
	if err != nil {
		return safeError("perch-client: service setup failed")
	}
	// Setup failures still close service/backend resources. Shutdown never sends
	// upstream turn cancellation or disposal actions.
	serviceStopped := false
	defer func() {
		if serviceStopped {
			return
		}
		shutdown, cancel := context.WithTimeout(context.Background(), o.ShutdownTimeout)
		defer cancel()
		_ = svc.Shutdown(shutdown)
	}()
	// File is already seeded from validated options; service.New loads its list.
	// Re-registering here would write before listen and discard enabled state.
	if file == nil {
		for _, h := range o.Hosts {
			in := model.HostInput{ID: h.ID, Label: h.Label, Endpoint: h.Endpoint, Enabled: h.Enabled}
			if h.Token != "" {
				token := h.Token
				in.Token = &token
			}
			if _, err := svc.Register(ctx, in); err != nil {
				return safeError("perch-client: host registration failed")
			}
		}
	}

	e := echo.New()
	e.HideBanner, e.HidePort = true, true
	var stopping atomic.Bool
	e.Pre(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if stopping.Load() {
				return c.NoContent(http.StatusServiceUnavailable)
			}
			return next(c)
		}
	})
	httpOptions := httpserver.Options{
		Token: o.HTTPToken, AllowUnauthenticated: o.HTTPToken == "", Logger: logger,
		TracerProvider: tp, BasePath: o.BasePath,
	}
	if file != nil {
		httpOptions.Settings = file
	} else {
		settings := o.Settings
		if settings.Theme == "" {
			settings.Theme = "system"
		}
		httpOptions.Settings = &memorySettings{value: settings}
	}
	if err := httpserver.Register(e.Group(strings.TrimRight(o.BasePath, "/")), svc, httpOptions); err != nil {
		return safeError("perch-client: HTTP setup failed")
	}
	listener, err := net.Listen("tcp", o.Listen)
	if err != nil {
		return safeError("perch-client: listener setup failed")
	}
	defer listener.Close()
	if o.TLSCert != "" {
		pair, err := tls.LoadX509KeyPair(o.TLSCert, o.TLSKey)
		if err != nil {
			return safeError("perch-client: TLS setup failed")
		}
		listener = tls.NewListener(listener, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}})
	}
	// Commit effective flags/environment and initial state only after listener
	// and TLS setup succeed, and before either service or HTTP goroutines run.
	if file != nil {
		if err := file.Save(ctx); err != nil {
			return safeError("perch-client: persistence save failed")
		}
	}
	server := &http.Server{
		Handler: e, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second,
		MaxHeaderBytes: 1 << 20, ErrorLog: log.New(io.Discard, "", 0),
		// No WriteTimeout: event streams are intentionally long-lived.
	}
	e.Server = server
	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	serviceDone := make(chan error, 1)
	listenerDone := make(chan error, 1)
	go func() { serviceDone <- svc.Run(runCtx) }()
	go func() { listenerDone <- server.Serve(listener) }()
	if o.AllowInsecureListen && o.TLSCert == "" {
		logger.Warn("plaintext listener explicitly enabled; use only on a trusted network")
	}
	logger.Info("HTTP server started", "listen", listener.Addr().String(), "base_path", o.BasePath, "tls", o.TLSCert != "")
	var result error
	runFinished := false
	select {
	case <-ctx.Done():
	case err := <-listenerDone:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			result = safeError("perch-client: HTTP listener failed")
		}
	case err := <-serviceDone:
		runFinished = true
		if err != nil {
			result = safeError("perch-client: service stopped unexpectedly")
		}
	}
	stopping.Store(true)
	logger.Info("HTTP server stopping")
	shutdown, cancel := context.WithTimeout(context.Background(), o.ShutdownTimeout)
	defer cancel()
	// Close subscriptions/host supervisors first so SSE handlers can finish,
	// then drain HTTP. Do not tie browser request contexts to the signal context.
	if err := svc.Shutdown(shutdown); err != nil && result == nil {
		result = safeError("perch-client: service shutdown failed")
	}
	serviceStopped = true
	cancelRun()
	if !runFinished {
		select {
		case <-serviceDone:
		case <-shutdown.Done():
			if result == nil {
				result = safeError("perch-client: service shutdown deadline exceeded")
			}
		}
	}
	if err := e.Shutdown(shutdown); err != nil {
		_ = e.Close()
		if result == nil {
			result = safeError("perch-client: HTTP shutdown deadline exceeded")
		}
	}
	return result
}
