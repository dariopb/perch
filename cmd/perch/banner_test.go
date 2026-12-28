package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestStartupBanner(t *testing.T) {
	const listen = "127.0.0.1:8080"
	var out bytes.Buffer
	writeBanner(&out, "0.1.0", listen, "zot, copilot", true)
	color := out.String()
	for _, want := range []string{
		birdOrange + "          ▄████▄" + defaultFG,
		birdOrange + "       ▀▄ ▀▄" + defaultFG + "            Agents zot, copilot",
		perchBlue + "     ▀▀▀▀▀▀▀▀▀" + defaultFG,
		defaultFG + "     Perch v0.1.0",
		defaultFG + "         HTTP   " + listen,
		defaultFG + "           AHP    /ahp-bridge",
	} {
		if !strings.Contains(color, want) {
			t.Errorf("banner missing %q", want)
		}
	}
	out.Reset()
	logReady(t.Context(), &out, config{agents: []string{"copilot"}}, listen)
	plain := out.String()
	if !strings.HasPrefix(plain, "Perch v"+version+" | Agent Host Protocol") ||
		!strings.Contains(plain, "HTTP "+listen+" | AHP /ahp-bridge | Agents copilot | Ready to perch.") {
		t.Fatalf("unexpected plain banner: %q", plain)
	}
	assertASCII(t, plain)
}

func TestStructuredStartupBanner(t *testing.T) {
	var out bytes.Buffer
	logReady(t.Context(), &out, config{structuredStartup: true, logLevel: "info", agents: []string{"zot", "copilot"}}, "[::1]:8080")
	assertASCII(t, out.String())
	var entry map[string]string
	if err := json.Unmarshal(out.Bytes(), &entry); err != nil {
		t.Fatal(err)
	}
	if entry["msg"] != "Ready to perch." || entry["name"] != "Perch" || entry["version"] != version ||
		entry["http"] != "[::1]:8080" || entry["ahp"] != "/ahp-bridge" || entry["agents"] != "zot, copilot" {
		t.Fatalf("wrong startup metadata: %v", entry)
	}
}

func assertASCII(t *testing.T, s string) {
	t.Helper()
	for _, r := range s {
		if r > 126 || (r < 32 && r != '\n') {
			t.Fatalf("unexpected character %U in fallback", r)
		}
	}
}
