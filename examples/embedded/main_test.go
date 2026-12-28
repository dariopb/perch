package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dariopb/perch/pkg/ahpclient"
	"github.com/dariopb/perch/pkg/httpserver"
	"github.com/dariopb/perch/pkg/service"
	"github.com/labstack/echo/v4"
)

func TestMountWithoutListener(t *testing.T) {
	svc, err := service.New(service.Options{Backend: ahpclient.New(ahpclient.Options{})})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Shutdown(context.Background())
	e := echo.New()
	if err := httpserver.Register(e.Group("/bridge/agents"), svc, httpserver.Options{AllowUnauthenticated: true}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://localhost/bridge/agents/", nil)
	res := httptest.NewRecorder()
	e.ServeHTTP(res, req)
	if res.Code != 200 || !strings.Contains(res.Body.String(), "/bridge/agents/assets/") {
		t.Fatalf("embedded mount failed: status %d", res.Code)
	}
	if res.Header().Get("Content-Security-Policy") == "" {
		t.Fatal("missing embedded UI security headers")
	}
}
