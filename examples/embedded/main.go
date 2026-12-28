// This example mounts the library under an existing Echo application's prefix.
// Run with: go run ./examples/embedded
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dariopb/perch/pkg/ahpclient"
	"github.com/dariopb/perch/pkg/httpserver"
	"github.com/dariopb/perch/pkg/service"
	"github.com/labstack/echo/v4"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	backend := ahpclient.New(ahpclient.Options{Logger: logger})
	svc, err := service.New(service.Options{Backend: backend, Logger: logger})
	if err != nil {
		logger.Error("service setup failed")
		return
	}
	e := echo.New()
	e.HideBanner = true
	// An embedding bridge supplies its own authorizer/authenticator here. This
	// example deliberately binds only loopback and allows local browser login.
	if err := httpserver.Register(e.Group("/agents"), svc, httpserver.Options{AllowUnauthenticated: true, Logger: logger}); err != nil {
		logger.Error("route registration failed")
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() { _ = svc.Run(ctx) }()
	done := make(chan error, 1)
	go func() { done <- e.Start("127.0.0.1:8081") }()
	select {
	case <-ctx.Done():
	case err := <-done:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("listener failed")
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = svc.Shutdown(shutdown)
	_ = e.Shutdown(shutdown)
}
