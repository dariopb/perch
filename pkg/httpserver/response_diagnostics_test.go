package httpserver

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func TestResponseDiagnosticsDistinguishStaleCatalogFromConnection(t *testing.T) {
	var logs bytes.Buffer
	f := newFake()
	defer f.hub.Close()
	f.hosts[0].Status = "disconnected"
	f.hosts[0].Generation = 3
	f.hosts[0].HasCredential = true
	f.hosts[0].Label = "PRIVATE_HOST_LABEL"
	f.catalog.Stale = true
	f.catalog.Sessions[0].Title = "PRIVATE_SESSION_TITLE"
	e := mountTest(t, f, Options{Token: "HTTP_SECRET", Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	headers := map[string]string{"Authorization": "Bearer HTTP_SECRET"}
	res := request(e, "GET", "/mount/api/v1/hosts/h/sessions", "", headers)
	if res.Code != 200 {
		t.Fatal("cached catalog was not returned")
	}
	request(e, "GET", "/mount/api/v1/hosts", "", headers)
	request(e, "POST", "/mount/api/v1/hosts/h/connect", `{}`, headers)
	request(e, "POST", "/mount/api/v1/hosts/h/disconnect", `{}`, headers)
	var sawCatalog, sawConnection, sawBefore, sawAfter bool
	dec := json.NewDecoder(strings.NewReader(logs.String()))
	for dec.More() {
		var record map[string]any
		if err := dec.Decode(&record); err != nil {
			t.Fatal(err)
		}
		switch record["msg"] {
		case "http.response.catalog":
			sawCatalog = true
			if record["session_count"] != float64(1) || record["source"] != "stale_cache" || record["stale"] != true {
				t.Fatalf("missing cache freshness: %v", record)
			}
		case "http.response.connection":
			sawConnection = true
			host := record["host"].(map[string]any)
			if host["status"] != "disconnected" || host["generation"] != float64(3) || host["has_credential"] != true || host["host_id"] != diagnosticID("h") {
				t.Fatalf("missing actual connection state: %v", host)
			}
		case "http.host.command.before":
			sawBefore = true
		case "http.host.command.after":
			sawAfter = true
		}
	}
	if !sawCatalog || !sawConnection || !sawBefore || !sawAfter {
		t.Fatalf("missing connection/response diagnostics: %s", logs.String())
	}
	for _, forbidden := range []string{"PRIVATE_HOST_LABEL", "PRIVATE_SESSION_TITLE", "HTTP_SECRET"} {
		if strings.Contains(logs.String(), forbidden) {
			t.Fatal("response content/credential leaked")
		}
	}
}

func TestDiagnosticCategoriesFailClosed(t *testing.T) {
	if lifecycleSummary("ready") != "ready" || lifecycleSummary("PRIVATE_VALUE") != "unknown" {
		t.Fatal("unsafe lifecycle category")
	}
	f := newFake()
	defer f.hub.Close()
	f.hosts[0].Status = "PRIVATE_STATUS"
	if hostStateSummary(f.hosts[0])["status"] != "unknown" {
		t.Fatal("unsafe host category")
	}
}
