package ahpclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dariopb/perch/pkg/model"
)

func managementTestBackend(t *testing.T, server string) (*Backend, *host) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	b := New(Options{RequestTimeout: time.Second})
	h := &host{ctx: ctx, config: model.Host{Endpoint: strings.Replace(server, "http://", "ws://", 1) + "/ahp-bridge?region=private"}, token: "TEST_PRIVATE_TOKEN"}
	b.hosts["one"] = h
	return b, h
}

func TestManagementDetectionAndSingleTypedPatch(t *testing.T) {
	var reads, writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/api/sessions/session%2Fpart/config" || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "Bearer TEST_PRIVATE_TOKEN" || r.Header.Get("Origin") != "" || r.Header.Get("Cookie") != "" {
			t.Error("unsafe target or credential forwarding")
		}
		if r.Method == http.MethodGet {
			reads.Add(1)
			w.Header().Set("Allow", "OPTIONS, PATCH, PUT")
			w.WriteHeader(405)
			return
		}
		if r.Method != http.MethodPatch {
			t.Error("unexpected method")
			w.WriteHeader(500)
			return
		}
		writes.Add(1)
		var patch map[string]string
		if json.NewDecoder(r.Body).Decode(&patch) != nil || len(patch) != 1 || patch["model"] != "next" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("untyped or expanded patch")
		}
		_, _ = w.Write([]byte(`{"model":{"id":"next"},"reasoning":"medium"}`))
	}))
	defer srv.Close()
	b, _ := managementTestBackend(t, srv.URL)
	for i := 0; i < 2; i++ {
		yes, err := b.InferenceSupported(context.Background(), "one", "ahp-session:/session/part")
		if err != nil || !yes {
			t.Fatalf("read-only detection: %v", err)
		}
	}
	if reads.Load() != 1 || writes.Load() != 0 {
		t.Fatal("discovery wrote or ignored bounded cache")
	}
	selected := "next"
	if err := b.ConfigureInference(context.Background(), "one", "ahp-session:/session/part", model.InferenceConfig{Model: &selected}); err != nil {
		t.Fatal(err)
	}
	if writes.Load() != 1 {
		t.Fatal("patch repeated")
	}
}

func TestManagementMissingAuthOrRedirectNeverEnablesWrites(t *testing.T) {
	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked.Add(1) }))
	defer other.Close()
	for _, status := range []int{404, 401, 403, 302, 405} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var writes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					writes.Add(1)
				}
				w.Header().Set("Location", other.URL)
				w.Header().Set("Allow", "GET, OPTIONS")
				w.WriteHeader(status)
			}))
			defer srv.Close()
			b, _ := managementTestBackend(t, srv.URL)
			yes, err := b.InferenceSupported(context.Background(), "one", "ahp-session:/one")
			if err != nil || yes {
				t.Fatal("false capability detected")
			}
			value := "high"
			err = b.ConfigureInference(context.Background(), "one", "ahp-session:/one", model.InferenceConfig{Reasoning: &value})
			if model.ErrorCode(err) != "unsupported" || writes.Load() != 0 {
				t.Fatal("unsupported endpoint written")
			}
		})
	}
	if leaked.Load() != 0 {
		t.Fatal("redirect followed with credentials")
	}
}

func TestManagementFailuresAreSanitizedAndNeverRetried(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body, code string
	}{
		{"busy", 409, `{"message":"PRIVATE_UPSTREAM"}`, "conflict"},
		{"unauthorized", 403, `{"message":"PRIVATE_UPSTREAM"}`, "forbidden"},
		{"bad ack", 200, `{"model":{"id":"other"},"reasoning":"high","secret":"PRIVATE_UPSTREAM"}`, "timeout"},
		{"empty ack", 200, `{}`, "timeout"},
		{"server error", 500, `PRIVATE_UPSTREAM`, "timeout"},
		{"oversized", 200, strings.Repeat("x", (1<<20)+1), "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.Header().Set("Allow", "PATCH, PUT")
					w.WriteHeader(405)
					return
				}
				writes.Add(1)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			b, _ := managementTestBackend(t, srv.URL)
			value := "next"
			err := b.ConfigureInference(context.Background(), "one", "ahp-session:/one", model.InferenceConfig{Model: &value})
			if model.ErrorCode(err) != tc.code || strings.Contains(err.Error(), "PRIVATE") || strings.Contains(err.Error(), srv.URL) || writes.Load() != 1 {
				t.Fatal("wrong failure category, leaked detail or retry")
			}
		})
	}
}

func TestManagementHostCancellationAndNonCanonicalEndpoint(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Allow", "PATCH")
		w.WriteHeader(405)
	}))
	defer srv.Close()
	b, h := managementTestBackend(t, srv.URL)
	h.config.Endpoint = strings.Replace(srv.URL, "http://", "ws://", 1) + "/different"
	if yes, _ := b.InferenceSupported(context.Background(), "one", "ahp-session:/one"); yes || hits.Load() != 0 {
		t.Fatal("guessed management endpoint")
	}
	h.config.Endpoint = strings.Replace(srv.URL, "http://", "ws://", 1) + "/ahp-bridge"
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h.ctx = ctx
	if _, err := b.InferenceSupported(context.Background(), "one", "ahp-session:/one"); err == nil || hits.Load() != 0 {
		t.Fatal("retired host contacted")
	}
}

func TestManagementPermissionPolicyRequiresExactAcknowledgement(t *testing.T) {
	for _, body := range []string{`{"permissions":"on"}`, `{"permissions":"off"}`, `{"model":{"id":"next"},"reasoning":"high"}`} {
		t.Run(body, func(t *testing.T) {
			writes := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.Header().Set("Allow", "PATCH")
					w.WriteHeader(405)
					return
				}
				writes++
				var patch map[string]string
				if json.NewDecoder(r.Body).Decode(&patch) != nil || len(patch) != 1 || patch["permissions"] != "on" {
					t.Error("permissions patch expanded")
				}
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()
			b, _ := managementTestBackend(t, srv.URL)
			on := "on"
			err := b.ConfigureInference(context.Background(), "one", "ahp-session:/one", model.InferenceConfig{Permissions: &on})
			if body == `{"permissions":"on"}` {
				if err != nil {
					t.Fatal(err)
				}
			} else if model.ErrorCode(err) != "timeout" {
				t.Fatal("unconfirmed policy accepted", err)
			}
			if writes != 1 {
				t.Fatal("permission change retried")
			}
		})
	}
}
