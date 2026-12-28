package agentrouter

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/dariopb/zot-ahp/internal/copilotacp"
	"github.com/dariopb/zot-ahp/internal/copilotbridge"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func build(t *testing.T, name string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), name)
	if out, err := exec.Command("go", "build", "-o", bin, "../testdata/"+name).CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v %s", name, err, out)
	}
	return bin
}
func TestMixedAgentsShareOneCatalogueAndRouteByOwner(t *testing.T) {
	cwd := t.TempDir()
	host := ahphost.New(ahphost.Options{}, []ahptypes.AgentInfo{bridge.AgentInfo(zotrpc.State{}, nil), copilotbridge.AgentInfo()})
	zot := bridge.New(host, bridge.Options{Zot: zotrpc.Options{Binary: build(t, "fakezot")}, DefaultCWD: cwd, LegacyRPC: true})
	copilot := copilotbridge.New(host, copilotbridge.Options{ACP: copilotacp.Options{Binary: build(t, "fakecopilot")}, DefaultCWD: cwd})
	router := New(host, map[string]Backend{"zot": zot, "copilot": copilot}, "zot")
	defer router.Shutdown()
	host.Do(func() {
		if err := router.CreateSession(ahptypes.CreateSessionParams{Channel: ahphost.SessionURI("z")}); err != nil {
			t.Error(err)
		}
		provider := "copilot"
		if err := router.CreateSession(ahptypes.CreateSessionParams{Channel: ahphost.SessionURI("c"), Provider: &provider}); err != nil {
			t.Error(err)
		}
		if *host.RootLocked().ActiveSessions != 2 {
			t.Error("root count only includes one backend")
		}
		if router.owner(ahphost.ChatURI("z")) != zot || router.owner(ahphost.ChatURI("c")) != copilot {
			t.Error("wrong chat owner")
		}
		if len(router.ListSessions()) != 2 {
			t.Error("catalogue not aggregated")
		}
		provider = "unknown"
		if err := router.CreateSession(ahptypes.CreateSessionParams{Channel: ahphost.SessionURI("new"), Provider: &provider}); err == nil {
			t.Error("unknown provider accepted")
		}
		provider = "copilot"
		if err := router.CreateSession(ahptypes.CreateSessionParams{Channel: ahphost.SessionURI("z"), Provider: &provider}); err == nil {
			t.Error("cross-agent duplicate session accepted")
		}
	})
	until := time.Now().Add(5 * time.Second)
	for time.Now().Before(until) {
		s, ok := router.ManagementSession("c")
		if ok && s.Connected {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	sessions := router.ManagementSessions()
	if len(sessions) != 2 {
		t.Fatal("management omitted an agent")
	}
	for _, s := range sessions {
		if s.ID == "c" && s.Agent != "copilot" {
			t.Error("management agent identity incorrect")
		}
	}
	if _, err := router.ConfigureManagementSession(context.Background(), "c", bridge.SessionConfig{}); err == nil {
		t.Error("unsupported Copilot atomic configuration pretended to succeed")
	}
	host.Do(func() {
		if err := router.DisposeSession(ahphost.SessionURI("c"), false); err != nil {
			t.Error(err)
		}
		if *host.RootLocked().ActiveSessions != 1 {
			t.Error("remaining zot not counted")
		}
		if router.owner(ahphost.ChatURI("z")) != zot {
			t.Error("disposal affected other backend")
		}
	})
}
