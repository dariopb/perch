package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/ahpclient"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/service"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
)

func TestInitialTransientBackendFailureKeepsRetryLifetime(t *testing.T) {
	// Exercise the real backend's readiness-error/reconnect contract without
	// opening a socket or needing a live endpoint.
	dials := make(chan struct{}, 8)
	b := ahpclient.New(ahpclient.Options{TransportFactory: func(ctx context.Context, _ string) (ahp.Transport, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dials <- struct{}{}
		return nil, errors.New("simulated unavailable transport")
	}})
	s, err := service.New(service.Options{Backend: b, RequestTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	disabled := false
	_, err = s.Register(context.Background(), model.HostInput{ID: "one", Endpoint: "wss://unused.invalid/ahp", Enabled: &disabled})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err = s.Connect(ctx, "one")
	if model.ErrorCode(err) != "host_unavailable" {
		t.Fatalf("first readiness error: %v", err)
	}
	if got := s.Hosts()[0].Status; got != "reconnecting" {
		t.Fatalf("backend retry status overwritten: %s", got)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-dials:
		case <-time.After(2 * time.Second):
			t.Fatal("service canceled the backend's transient-failure retry lifetime")
		}
	}
	if err := s.Disconnect(context.Background(), "one"); err != nil {
		t.Fatal(err)
	}
	if got := s.Hosts()[0].Status; got != "disconnected" {
		t.Fatalf("disconnect status: %s", got)
	}
}
