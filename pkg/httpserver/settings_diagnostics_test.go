package httpserver

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/dariopb/perch/pkg/model"
)

func TestSettingsDiagnosticsOnlyExposeFieldNames(t *testing.T) {
	var logs bytes.Buffer
	store := &failingSettings{value: model.Settings{Theme: "system"}, putErr: errors.New("STORE_SECRET /private/path")}
	e := mountTest(t, newFake(), Options{Token: "bootstrap-secret", Settings: store, Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	for _, body := range []string{`{"theme":"CONTENT_SECRET"}`, `{"theme":"dark","UNKNOWN_SECRET":"VALUE_SECRET"}`, `{"theme":"dark"}`} {
		w := request(e, "PUT", settingsPath, body, bearer)
		if w.Code != 400 && w.Code != 503 {
			t.Fatal(w.Code, w.Body)
		}
		for _, secret := range []string{"STORE_SECRET", "/private/path", "CONTENT_SECRET", "UNKNOWN_SECRET", "VALUE_SECRET", "bootstrap-secret"} {
			if strings.Contains(logs.String()+w.Body.String(), secret) {
				t.Fatalf("leaked %s", secret)
			}
		}
	}
	if !strings.Contains(logs.String(), `"fields":["theme"]`) || !strings.Contains(logs.String(), `"reason":"persistence_failed"`) {
		t.Fatal(logs.String())
	}
}
