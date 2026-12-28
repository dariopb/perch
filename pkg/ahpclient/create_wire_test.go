package ahpclient

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type creationWireTransport struct {
	*fakeTransport
	captured chan ahptypes.CreateSessionParams
}

func (f *creationWireTransport) Send(ctx context.Context, message ahp.TransportMessage) error {
	parsed, err := message.IntoParsed()
	if err != nil {
		return err
	}
	if parsed.Request == nil || parsed.Request.Method != "createSession" {
		return f.fakeTransport.Send(ctx, message)
	}
	// Inspect actual serialized JSON, not the service's pre-serialization DTO.
	data, _, err := message.Bytes()
	if err != nil {
		return err
	}
	var packet struct {
		Method string                       `json:"method"`
		Params ahptypes.CreateSessionParams `json:"params"`
	}
	if err = json.Unmarshal(data, &packet); err != nil {
		return err
	}
	if packet.Method != "createSession" || !strings.HasPrefix(packet.Params.Channel, "ahp-session:/") {
		return fmt.Errorf("invalid creation channel on serialized request")
	}
	f.captured <- packet.Params
	return f.enqueue(ctx, ahp.NewParsedMessage(ahptypes.JsonRpcMessage{SuccessResponse: &ahptypes.JsonRpcSuccessResponse{JsonRpc: ahptypes.JsonRpcV2, ID: parsed.Request.ID, Result: json.RawMessage(`null`)}}))
}
func TestCreateSessionPreservesSessionChannelOnWire(t *testing.T) {
	f := &creationWireTransport{fakeTransport: newFakeTransport("creation-wire", 0), captured: make(chan ahptypes.CreateSessionParams, 4)}
	b := testBackend(t, func(context.Context, string) (ahp.Transport, error) { return f, nil })
	connectTestHost(t, b, "wire", nil)
	for _, provider := range []string{"zot", "copilot"} {
		for _, pointer := range []bool{false, true} {
			p := ahptypes.CreateSessionParams{Channel: "ahp-session:/fixture-new-session", Provider: &provider, WorkingDirectories: []string{"file:///fixture/project"}}
			var params any = p
			if pointer {
				params = &p
			}
			var out struct{}
			if err := b.Request(testContext(t), "wire", "createSession", params, &out); err != nil {
				t.Fatal("serialized creation request failed", err)
			}
			got := <-f.captured
			if got.Channel != p.Channel || got.Provider == nil || *got.Provider != provider || len(got.WorkingDirectories) != 1 || got.WorkingDirectories[0] != p.WorkingDirectories[0] {
				t.Fatal("creation target changed during SDK serialization")
			}
		}
	}
}
