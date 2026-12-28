package management

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dariopb/zot-ahp/internal/bridge"
)

type configBackend struct {
	*fakeBackend
	patch  bridge.SessionConfig
	id     string
	writes int
	err    error
}

func (b *configBackend) ConfigureManagementSession(_ context.Context, id string, p bridge.SessionConfig) (bridge.ManagedSession, error) {
	b.writes++
	b.id = id
	b.patch = p
	return bridge.ManagedSession{ID: id, Reasoning: "high"}, b.err
}
func configRequest(h http.Handler, method, body, contentType, auth string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/sessions/owned/config", strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}
func TestConfigurationRouteStrictValidationAndAuthentication(t *testing.T) {
	for _, tc := range []struct {
		name, body, media, auth string
		code                    int
	}{
		{"model and reasoning", `{"model":"example","reasoning":"high"}`, "application/json", "Bearer secret", 200},
		{"reasoning off", `{"reasoning":"off"}`, "application/json; charset=utf-8", "Bearer secret", 200},
		{"Copilot minimal reasoning", `{"reasoning":"minimal"}`, "application/json", "Bearer secret", 200},
		{"Copilot no reasoning", `{"reasoning":"none"}`, "application/json", "Bearer secret", 200},
		{"permission policy", `{"permissions":"on"}`, "application/json", "Bearer secret", 200},
		{"null permission policy", `{"permissions":null}`, "application/json", "Bearer secret", 400},
		{"combined permission policy", `{"permissions":"on","reasoning":"high"}`, "application/json", "Bearer secret", 400},
		{"empty permission policy", `{"permissions":""}`, "application/json", "Bearer secret", 400},
		{"explicit empty reasoning", `{"reasoning":""}`, "application/json", "Bearer secret", 200},
		{"provider and model", `{"provider":"example","model":"example"}`, "application/json", "Bearer secret", 200},
		{"no auth", `{"reasoning":"high"}`, "application/json", "", 401},
		{"wrong auth", `{"reasoning":"high"}`, "application/json", "Bearer wrong", 401},
		{"no media", `{"reasoning":"high"}`, "", "Bearer secret", 415},
		{"form", `reasoning=high`, "application/x-www-form-urlencoded", "Bearer secret", 415},
		{"empty", `{}`, "application/json", "Bearer secret", 400},
		{"null", `null`, "application/json", "Bearer secret", 400},
		{"null field", `{"reasoning":null}`, "application/json", "Bearer secret", 400},
		{"wrong type", `{"model":123}`, "application/json", "Bearer secret", 400},
		{"unknown", `{"cwd":"/tmp"}`, "application/json", "Bearer secret", 400},
		{"field case", `{"Model":"x"}`, "application/json", "Bearer secret", 400},
		{"duplicate", `{"model":"x","model":"y"}`, "application/json", "Bearer secret", 400},
		{"trailing", `{"model":"x"}{}`, "application/json", "Bearer secret", 400},
		{"empty model", `{"model":""}`, "application/json", "Bearer secret", 400},
		{"provider alone", `{"provider":"x"}`, "application/json", "Bearer secret", 400},
		{"bad reasoning", `{"reasoning":"unlimited"}`, "application/json", "Bearer secret", 400},
		{"size", `{"model":"` + strings.Repeat("x", 9000) + `"}`, "application/json", "Bearer secret", 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &configBackend{fakeBackend: fixture(t)}
			w := configRequest(New(b, noWebSocket(t), "secret"), http.MethodPut, tc.body, tc.media, tc.auth)
			checkAPIResponse(t, w, tc.code)
			if tc.code == 200 {
				if b.writes != 1 || b.id != "owned" {
					t.Fatal("wrong config target")
				}
			} else if b.writes != 0 {
				t.Fatal("invalid request reached backend")
			}
		})
	}
	b := &configBackend{fakeBackend: fixture(t)}
	w := configRequest(New(b, noWebSocket(t), "secret"), http.MethodPatch, `{"reasoning":"high"}`, "application/json", "Bearer secret")
	checkAPIResponse(t, w, 200)
	if b.patch.Model != nil || b.patch.Reasoning == nil || *b.patch.Reasoning != "high" {
		t.Fatal("partial update lost presence")
	}
}
func TestConfigurationRouteErrorMappingAndNoTokenOriginGuard(t *testing.T) {
	for category, code := range map[string]int{"invalid_config": 400, "not_found": 404, "conflict": 409, "unavailable": 503, "forbidden": 403, "unsupported": 501, "timeout": 504, "upstream_error": 502} {
		b := &configBackend{fakeBackend: fixture(t), err: &bridge.ConfigurationError{Code: category, Message: "Safe error"}}
		w := configRequest(New(b, noWebSocket(t), "secret"), http.MethodPut, `{"model":"x"}`, "application/json", "Bearer secret")
		checkAPIResponse(t, w, code)
	}
	b := &configBackend{fakeBackend: fixture(t), err: errors.New("SECRET upstream credential")}
	w := configRequest(New(b, noWebSocket(t), "secret"), http.MethodPut, `{"model":"x"}`, "application/json", "Bearer secret")
	checkAPIResponse(t, w, 502)
	if strings.Contains(w.Body.String(), "SECRET") {
		t.Fatal("upstream error leaked")
	}
	h := New(b, noWebSocket(t), "")
	r := httptest.NewRequest(http.MethodPut, "/api/sessions/owned/config", strings.NewReader(`{"model":"x"}`))
	r.Header.Set("Origin", "https://evil.example")
	r.Header.Set("Content-Type", "application/json")
	before := b.writes
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	checkAPIResponse(t, rec, 403)
	if b.writes != before {
		t.Fatal("origin reached backend")
	}
	checkAPIResponse(t, request(h, http.MethodOptions, "/api/sessions/owned/config", nil), 405)
	checkAPIResponse(t, configRequest(New(fixture(t), noWebSocket(t), "secret"), http.MethodPut, `{"model":"x"}`, "application/json", "Bearer secret"), 501)
}
