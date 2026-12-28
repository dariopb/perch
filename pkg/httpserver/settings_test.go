package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/dariopb/perch/pkg/model"
)

const settingsPath = "/mount/api/v1/settings"

func TestSettingsDefaultValidationAndIsolation(t *testing.T) {
	e := mountTest(t, newFake(), Options{Token: "bootstrap-secret"})
	requireStatus(t, request(e, "GET", settingsPath, "", nil), 401)
	requireStatus(t, request(e, "PUT", settingsPath, `{"theme":"dark"}`, nil), 401)
	if w := request(e, "GET", settingsPath, "", bearer); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"theme":"system"}` {
		t.Fatal(w.Code, w.Body)
	}
	for _, body := range []string{`null`, `[]`, `{}`, `{"theme":null}`, `{"theme":false}`, `{"theme":3}`, `{"theme":""}`, `{"theme":"DARK"}`, `{"theme":"secret-token"}`, `{"theme":"dark","token":"secret-token"}`, `{"theme":"dark","listen":"0.0.0.0"}`, `{"theme":"dark"} {}`} {
		t.Run(body, func(t *testing.T) {
			w := request(e, "PUT", settingsPath, body, bearer)
			requireStatus(t, w, 400)
			if strings.Contains(w.Body.String(), "secret-token") {
				t.Fatal(w.Body)
			}
		})
	}
	for _, theme := range []string{"dark", "light", "system"} {
		body := `{"theme":"` + theme + `"}`
		w := request(e, "PUT", settingsPath, body, bearer)
		requireStatus(t, w, 200)
		if strings.TrimSpace(w.Body.String()) != body {
			t.Fatal(w.Body)
		}
		if got := request(e, "GET", settingsPath, "", bearer); strings.TrimSpace(got.Body.String()) != body {
			t.Fatal(got.Body)
		}
	}
	requireStatus(t, request(e, "PUT", settingsPath, `{"theme":"dark"}`, bearer), 200)
	other := mountTest(t, newFake(), Options{Token: "bootstrap-secret"})
	if w := request(other, "GET", settingsPath, "", bearer); !strings.Contains(w.Body.String(), `"system"`) {
		t.Fatal("default store leaked across registrations", w.Body)
	}
}

func TestSettingsAuthorizationAndCSRF(t *testing.T) {
	for _, action := range []string{"settings.read", "settings.update"} {
		e := mountTest(t, newFake(), Options{Token: "bootstrap-secret", Authorizer: policy(func(r Resource) bool { return r.Action != action })})
		method, body := "GET", ""
		if action == "settings.update" {
			method, body = "PUT", `{"theme":"dark"}`
		}
		requireStatus(t, request(e, method, settingsPath, body, bearer), 403)
	}
	e := mountTest(t, newFake(), Options{Token: "bootstrap-secret"})
	login := request(e, "POST", "/mount/api/v1/login", `{"token":"bootstrap-secret"}`, map[string]string{"Origin": "http://localhost"})
	requireStatus(t, login, 200)
	var auth map[string]string
	if err := json.Unmarshal(login.Body.Bytes(), &auth); err != nil {
		t.Fatal(err)
	}
	cookie := login.Result().Cookies()[0]
	h := map[string]string{"Cookie": cookie.Name + "=" + cookie.Value, "Origin": "http://localhost"}
	requireStatus(t, request(e, "GET", settingsPath, "", h), 200)
	requireStatus(t, request(e, "PUT", settingsPath, `{"theme":"dark"}`, h), 403)
	h["X-CSRF-Token"] = auth["csrfToken"]
	requireStatus(t, request(e, "PUT", settingsPath, `{"theme":"dark"}`, h), 200)
	h["Origin"] = "http://evil.test"
	requireStatus(t, request(e, "PUT", settingsPath, `{"theme":"light"}`, h), 403)
}

type failingSettings struct {
	value          model.Settings
	getErr, putErr error
}

func (f *failingSettings) GetSettings(context.Context) (model.Settings, error) {
	return f.value, f.getErr
}
func (f *failingSettings) PutSettings(_ context.Context, value model.Settings) error {
	if f.putErr != nil {
		return f.putErr
	}
	f.value = value
	return nil
}

func TestSettingsInjectedStoreRestartAndFailures(t *testing.T) {
	store := &failingSettings{value: model.Settings{Theme: "system"}}
	e := mountTest(t, newFake(), Options{Token: "bootstrap-secret", Settings: store})
	requireStatus(t, request(e, "PUT", settingsPath, `{"theme":"dark"}`, bearer), 200)
	restarted := mountTest(t, newFake(), Options{Token: "bootstrap-secret", Settings: store})
	if w := request(restarted, "GET", settingsPath, "", bearer); !strings.Contains(w.Body.String(), `"dark"`) {
		t.Fatal(w.Body)
	}
	store.putErr = errors.New("private-path secret-token")
	w := request(restarted, "PUT", settingsPath, `{"theme":"light"}`, bearer)
	requireStatus(t, w, 503)
	if strings.Contains(w.Body.String(), "secret-token") || !strings.Contains(w.Body.String(), `"reason":"persistence_failed"`) || !strings.Contains(w.Body.String(), w.Header().Get("X-Request-ID")) {
		t.Fatal(w.Body)
	}
	if store.value.Theme != "dark" {
		t.Fatal("failed save changed value")
	}
	store.getErr = model.Err("persistence_failed", "private-path secret-token")
	w = request(restarted, "GET", settingsPath, "", bearer)
	requireStatus(t, w, 503)
	if strings.Contains(w.Body.String(), "secret-token") {
		t.Fatal(w.Body)
	}
	// Persistence failures from the existing service API use the same safe mapping.
	fake := newFake()
	fake.err = store.getErr
	hostServer := mountTest(t, fake, Options{Token: "bootstrap-secret"})
	w = request(hostServer, "PUT", "/mount/api/v1/hosts/h", `{"endpoint":"ws://localhost"}`, bearer)
	requireStatus(t, w, 503)
	if !strings.Contains(w.Body.String(), `"reason":"persistence_failed"`) || strings.Contains(w.Body.String(), "secret-token") {
		t.Fatal(w.Body)
	}
}

func TestSettingsMemoryConcurrent(t *testing.T) {
	e := mountTest(t, newFake(), Options{Token: "bootstrap-secret"})
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			requireStatus(t, request(e, "PUT", settingsPath, `{"theme":"dark"}`, bearer), 200)
			requireStatus(t, request(e, "GET", settingsPath, "", bearer), 200)
		}()
	}
	wg.Wait()
}
