package httpserver

import (
	"net/http"
	"testing"
)

func TestAuthorizationHeaderMutationCSRF(t *testing.T) {
	for _, auth := range []struct {
		name          string
		options       Options
		authorization string
		custom        bool
		bearer        bool
	}{
		{
			name:          "custom nonbearer",
			options:       Options{Authorizer: customPolicy{}},
			authorization: "Embedding valid",
			custom:        true,
		},
		{
			name:          "custom bearer",
			options:       Options{Authorizer: customPolicy{}},
			authorization: "Bearer embedding-token",
			custom:        true,
			bearer:        true,
		},
		{
			name:          "built-in bearer",
			options:       Options{Token: "bootstrap-secret"},
			authorization: "Bearer bootstrap-secret",
			bearer:        true,
		},
	} {
		t.Run(auth.name, func(t *testing.T) {
			e := mountTest(t, newFake(), auth.options)
			for _, tc := range []struct {
				name   string
				origin string
				csrf   string
				status int
			}{
				{"valid CSRF and Origin", "http://localhost", "embedding-csrf", http.StatusNoContent},
				{"invalid CSRF", "http://localhost", "invalid", http.StatusForbidden},
				{"missing CSRF", "http://localhost", "", http.StatusForbidden},
				{"missing Origin", "", "embedding-csrf", http.StatusForbidden},
				{"missing Origin and CSRF", "", "", http.StatusForbidden},
				{"wrong Origin", "http://evil.test", "embedding-csrf", http.StatusForbidden},
			} {
				t.Run(tc.name, func(t *testing.T) {
					headers := map[string]string{"Authorization": auth.authorization}
					if auth.custom {
						headers["X-Embedding-Identity"] = "valid"
					}
					if tc.origin != "" {
						headers["Origin"] = tc.origin
					}
					if tc.csrf != "" {
						headers["X-CSRF-Token"] = tc.csrf
					}
					status := tc.status
					// Bearer authentication bypasses CSRF, but the mutation's
					// same-origin guard still rejects an explicit wrong Origin.
					if auth.bearer && tc.origin != "http://evil.test" {
						status = http.StatusNoContent
					}
					requireStatus(t, request(e, http.MethodPost, "/mount/api/v1/hosts/h/connect", "{}", headers), status)
				})
			}
		})
	}
}
