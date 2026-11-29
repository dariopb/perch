package bridge

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func vision(v bool) *bool { return &v }

func TestModelCapabilitiesTriState(t *testing.T) {
	for _, tc := range []struct {
		name           string
		input          []string
		explicit, want *bool
	}{
		{name: "unknown"}, {name: "empty input", input: []string{}},
		{name: "text", input: []string{"text"}, want: vision(false)},
		{name: "image case insensitive", input: []string{"text", "IMAGE"}, want: vision(true)},
		{name: "other advertised input", input: []string{"audio"}, want: vision(false)},
		{name: "explicit false wins", input: []string{"image"}, explicit: vision(false), want: vision(false)},
		{name: "explicit true wins", input: []string{"text"}, explicit: vision(true), want: vision(true)},
		{name: "explicit false without input", explicit: vision(false), want: vision(false)},
		{name: "explicit true without input", explicit: vision(true), want: vision(true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := zotrpc.Model{ID: "m", Input: tc.input, SupportsVision: tc.explicit, Reasoning: true}
			caps := modelCapabilities(m)
			info := modelInfo(m, "high")
			if !reflect.DeepEqual(caps.SupportsVision, tc.want) || !reflect.DeepEqual(info.SupportsVision, tc.want) || !caps.SupportsReasoning {
				t.Fatalf("caps=%+v info=%+v", caps, info)
			}
			if !reflect.DeepEqual(caps.Input, append([]string(nil), tc.input...)) {
				t.Fatalf("input=%v", caps.Input)
			}
			for _, value := range []any{caps, info} {
				raw, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				var fields map[string]json.RawMessage
				json.Unmarshal(raw, &fields)
				v, ok := fields["supportsVision"]
				if tc.want == nil {
					if ok {
						t.Fatalf("unknown vision must be omitted: %s", raw)
					}
				} else if !ok || string(v) != map[bool]string{true: "true", false: "false"}[*tc.want] {
					t.Fatalf("vision wire value: %s", raw)
				}
			}
			if len(tc.input) > 0 {
				var input []string
				if err := json.Unmarshal(info.Meta["input"], &input); err != nil || !reflect.DeepEqual(input, tc.input) {
					t.Fatalf("input meta=%s err=%v", info.Meta["input"], err)
				}
			} else if len(info.Meta) != 0 {
				t.Fatalf("unexpected meta=%v", info.Meta)
			}
		})
	}
}

func TestCurrentModelLookup(t *testing.T) {
	b := &Bridge{}
	models := []zotrpc.Model{
		{ID: "shared", Provider: "wrong", DisplayName: "Wrong", Input: []string{"text"}},
		{ID: "shared", Provider: "right", DisplayName: "Right", Input: []string{"text", "image"}, Reasoning: true, ContextWindow: 123, MaxOutput: 45},
	}
	for _, tc := range []struct {
		name, model, provider string
		known                 bool
		vendor, nameWant      string
	}{
		{"provider match", "shared", "right", true, "right", "Right"},
		{"no provider uses first match", "shared", "", true, "wrong", "Wrong"},
		{"unknown ID", "missing", "right", false, "right", "missing"},
		{"wrong provider is unknown", "shared", "absent", false, "absent", "shared"},
		{"unknown provider omitted", "missing", "", false, "", "missing"},
		{"no running model", "", "right", false, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &session{model: tc.model, provider: tc.provider, reasoning: "high", draftModel: "unsent", models: models}
			info, caps := b.currentModelLocked(s)
			if tc.model == "" {
				if info != nil || caps != nil {
					t.Fatal("empty model must be absent")
				}
				return
			}
			if info == nil || info.Id != tc.model || info.Provider != Provider || info.Name != tc.nameWant || (caps != nil) != tc.known {
				t.Fatalf("info=%+v caps=%+v", info, caps)
			}
			if tc.vendor == "" {
				if info.Vendor != nil {
					t.Fatal("vendor should be omitted")
				}
			} else if info.Vendor == nil || *info.Vendor != tc.vendor {
				t.Fatalf("vendor=%v", info.Vendor)
			}
			if !tc.known && (info.SupportsVision != nil || info.ConfigSchema != nil || info.MaxContextWindow != nil) {
				t.Fatalf("guessed unknown metadata: %+v", info)
			}
			if tc.provider == "right" && tc.known {
				if *info.MaxContextWindow != 123 || *info.MaxOutputTokens != 45 || info.ConfigSchema == nil {
					t.Fatalf("missing limits/schema: %+v", info)
				}
				if got := string(*info.ConfigSchema.Properties[ReasoningKey].Default); got != `"high"` {
					t.Fatalf("reasoning default=%s", got)
				}
			}
		})
	}
}

func TestManagementModelSnapshotsDetachedAndStateMeta(t *testing.T) {
	h := ahphost.New(ahphost.Options{}, nil)
	b := New(h, Options{})
	s := &session{uri: ahphost.SessionURI("models"), chat: ahphost.ChatURI("models"), model: "m", provider: "p", reasoning: "low", draftModel: "unsent", models: []zotrpc.Model{{ID: "m", Provider: "p", Input: []string{"text", "image"}, SupportsVision: vision(true), Reasoning: true, ContextWindow: 100, MaxOutput: 10}}}
	h.Do(func() {
		h.CreateSessionLocked(s.uri, &ahptypes.SessionState{Meta: map[string]json.RawMessage{"other": json.RawMessage(`{"keep":true}`)}})
		h.CreateChatLocked(s.chat, &ahptypes.ChatState{})
		b.sessions[s.uri] = s
		b.publishModelStateLocked(s)
	})
	first, ok := b.ManagementSession("models")
	if !ok {
		t.Fatal("missing snapshot")
	}
	first.Capabilities.Input[0] = "mutated"
	*first.Capabilities.SupportsVision = false
	*first.Model.SupportsVision = false
	*first.Model.Vendor = "mutated"
	*first.Model.MaxContextWindow = 1
	*first.Model.MaxOutputTokens = 1
	first.Model.Meta["input"][0] = '!'
	first.Model.ConfigSchema.Properties[ReasoningKey] = ahptypes.ConfigPropertySchema{}
	list := b.ManagementSessions()
	if len(list) != 1 {
		t.Fatal("missing catalogue")
	}
	second := list[0]
	if second.Capabilities.Input[0] != "text" || !*second.Capabilities.SupportsVision || !*second.Model.SupportsVision || *second.Model.Vendor != "p" || *second.Model.MaxContextWindow != 100 || *second.Model.MaxOutputTokens != 10 || second.Model.ConfigSchema.Properties[ReasoningKey].Default == nil || !json.Valid(second.Model.Meta["input"]) {
		t.Fatalf("snapshot aliases mutated data: %+v", second)
	}
	second.Capabilities.Input[0] = "list mutation"
	h.Do(func() {
		st := h.SessionLocked(s.uri)
		var meta struct {
			Model        *ahptypes.SessionModelInfo `json:"model"`
			Capabilities *ModelCapabilities         `json:"capabilities"`
			Reasoning    string                     `json:"reasoning"`
		}
		check := func(wantModel, wantReason string, known bool) {
			t.Helper()
			if err := json.Unmarshal(st.Meta["zot"], &meta); err != nil {
				t.Fatal(err)
			}
			if meta.Model == nil || meta.Model.Id != wantModel || meta.Reasoning != wantReason || (meta.Capabilities != nil) != known {
				t.Fatalf("zot meta=%s", st.Meta["zot"])
			}
			if string(st.Meta["other"]) != `{"keep":true}` {
				t.Fatal("other metadata lost")
			}
		}
		check("m", "low", true)
		// An external state event changes the running model, not the unsent draft.
		b.onEventLocked(s, zotrpc.Event{Type: "state_changed", State: &zotrpc.State{Provider: "p", Model: "m", Reasoning: "high"}})
		check("m", "high", true)
		b.onEventLocked(s, zotrpc.Event{Type: "state_changed", State: &zotrpc.State{Provider: "p", Model: "unknown", Reasoning: "off"}})
		// Unmarshal into a fresh value because absent fields do not clear pointers.
		meta.Model = nil
		meta.Capabilities = nil
		check("unknown", "off", false)
		b.onEventLocked(s, zotrpc.Event{Type: "state_changed", State: &zotrpc.State{Provider: "p", Model: "m", Reasoning: "medium"}})
		check("m", "medium", true)
	})
	third, _ := b.ManagementSession("models")
	if third.Reasoning != "medium" || third.Capabilities.Input[0] != "text" {
		t.Fatalf("management not updated: %+v", third)
	}
}

func TestAgentInfoAdvertisesVisionWithoutGuessing(t *testing.T) {
	models := []zotrpc.Model{{ID: "text", Input: []string{"text"}}, {ID: "vision", Input: []string{"text", "image"}, Reasoning: true}, {ID: "unknown"}}
	info := AgentInfo(zotrpc.State{Model: "vision", Reasoning: "high"}, models)
	if len(info.Models) != 3 || info.Models[0].Id != "vision" || info.Models[0].SupportsVision == nil || !*info.Models[0].SupportsVision || info.Models[1].SupportsVision == nil || *info.Models[1].SupportsVision || info.Models[2].SupportsVision != nil {
		t.Fatalf("models=%+v", info.Models)
	}
	*info.Models[0].SupportsVision = false
	info.Models[0].Meta["input"][0] = '!'
	again := AgentInfo(zotrpc.State{Model: "vision"}, models)
	if !*again.Models[0].SupportsVision || !json.Valid(again.Models[0].Meta["input"]) {
		t.Fatal("agent info not detached")
	}
	fallback := AgentInfo(zotrpc.State{Provider: "p", Model: "unlisted"}, nil).Models[0]
	if fallback.SupportsVision != nil || fallback.Name != "unlisted" || *fallback.Vendor != "p" {
		t.Fatalf("fallback=%+v", fallback)
	}
}
