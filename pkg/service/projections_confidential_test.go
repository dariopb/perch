package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestConfidentialToolProjectionAllVariants(t *testing.T) {
	for _, status := range []string{"streaming", "pending-confirmation", "running", "auth-required", "pending-result-confirmation", "completed", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			// Include inline and referenced inputs in separate invocations; the
			// public API must preserve the SDK union and not flatten tool states.
			for _, input := range []string{`"{\"path\":\"public.txt\"}"`, `{"uri":"ahp-content:/input","contentType":"application/json","_meta":"PRIVATE_SENTINEL","future":"PRIVATE_SENTINEL"}`} {
				wire := `{"resource":"ahp-chat:/shared","turns":[{"id":"turn","message":{"text":"question","origin":{"kind":"user"}},"responseParts":[{"kind":"toolCall","toolCall":{"status":"` + status + `","toolCallId":"tool","toolName":"read","displayName":"Read","invocationMessage":"Reading","toolInput":` + input + `,"partialInput":"partial","confirmed":"not-needed","content":[{"type":"text","text":"public result"}],"success":true,"pastTenseMessage":"Read file","structuredContent":{"number":9007199254740993,"nested":{"_meta":"PRIVATE_SENTINEL","value":"public"}},"_meta":{"private":"PRIVATE_SENTINEL"},"resultMetadata":{"private":"PRIVATE_SENTINEL"},"auth":{"oauthClient":{"clientSecret":"PRIVATE_SENTINEL"}}}}]}]}`
				var state ahptypes.ChatState
				if err := json.Unmarshal([]byte(wire), &state); err != nil {
					t.Fatal(err)
				}
				before, _ := json.Marshal(state)
				p := chatProjection("one", "session", "ahp-chat:/shared", &state, 7)
				raw, err := json.Marshal(p)
				if err != nil {
					t.Fatal(err)
				}
				for _, private := range []string{"PRIVATE_SENTINEL", `"_meta"`, `"resultMetadata"`, `"oauthClient"`, `"future"`} {
					if strings.Contains(string(raw), private) {
						t.Fatalf("leaked %s: %s", private, raw)
					}
				}
				var object map[string]any
				_ = json.Unmarshal(raw, &object)
				tool := object["turns"].([]any)[0].(map[string]any)["responseParts"].([]any)[0].(map[string]any)["toolCall"].(map[string]any)
				if tool["status"] != status || tool["toolCallId"] != "tool" || tool["displayName"] != "Read" || p.Revision != 7 {
					t.Fatalf("lost public fields: %s", raw)
				}
				if status == "streaming" {
					if tool["partialInput"] != "partial" {
						t.Fatal("lost streaming input")
					}
				} else if !strings.Contains(string(raw), "public.txt") && !strings.Contains(string(raw), "ahp-content:/input") {
					t.Fatalf("lost toolInput: %s", raw)
				}
				if status == "completed" || status == "pending-result-confirmation" {
					if !strings.Contains(string(raw), "9007199254740993") || !strings.Contains(string(raw), "public result") {
						t.Fatalf("lost/changed structured or result content: %s", raw)
					}
				}
				after, _ := json.Marshal(state)
				if string(before) != string(after) {
					t.Fatal("projection mutated SDK tree")
				}
				p.Turns[0].Message.Text = "browser edit"
				if state.Turns[0].Message.Text != "question" {
					t.Fatal("projection retained backend aliases")
				}
			}
		})
	}
}
