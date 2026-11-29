package bridge

import (
	"testing"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestAgentNameSurvivesModelRefresh(t *testing.T) {
	for _, name := range []string{"", "Lab zot"} {
		t.Run(name, func(t *testing.T) {
			h := ahphost.New(ahphost.Options{}, []ahptypes.AgentInfo{
				AgentInfo(zotrpc.State{}, nil),
				{Provider: "other", DisplayName: "Other agent"},
			})
			b := New(h, Options{AgentName: name})
			defer b.Shutdown()
			want := name
			if want == "" {
				want = "zot"
			}
			h.Do(func() {
				if h.RootLocked().Agents[0].DisplayName != want {
					t.Fatal("initial name not configured")
				}
				b.publishModelsLocked(&session{model: "m", models: []zotrpc.Model{{ID: "m"}}})
				if h.RootLocked().Agents[0].DisplayName != want || h.RootLocked().Agents[0].Provider != Provider {
					t.Fatal("model refresh changed display name or provider identity")
				}
				if h.RootLocked().Agents[1].DisplayName != "Other agent" {
					t.Fatal("unrelated agent renamed")
				}
			})
		})
	}
}
