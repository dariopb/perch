package ahpclient

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/dariopb/perch/pkg/service"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// Hold a response, not a write: other RPCs can still flow on this connection.
type responseReviewTransport struct {
	*resourceTransport
	hold    atomic.Bool
	started chan ahptypes.JsonRpcRequest
}

func (f *responseReviewTransport) Send(ctx context.Context, m ahp.TransportMessage) error {
	parsed, err := m.IntoParsed()
	if err != nil {
		return err
	}
	if parsed.Request != nil {
		r := *parsed.Request
		if r.Method == "listSessions" && f.hold.Load() {
			f.started <- r
			return nil
		}
		if r.Method == "disposeSession" {
			return f.reply(ctx, r, struct{}{})
		}
	}
	return f.resourceTransport.Send(ctx, m)
}

func (f *responseReviewTransport) reply(ctx context.Context, r ahptypes.JsonRpcRequest, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return f.enqueue(ctx, ahp.NewParsedMessage(ahptypes.JsonRpcMessage{SuccessResponse: &ahptypes.JsonRpcSuccessResponse{JsonRpc: ahptypes.JsonRpcV2, ID: r.ID, Result: data}}))
}

func TestAsyncRequestIngestsActionAndServesReadWhileRPCPending(t *testing.T) {
	f := &responseReviewTransport{resourceTransport: &resourceTransport{fakeTransport: newFakeTransport("async", 0)}, started: make(chan ahptypes.JsonRpcRequest, 1)}
	b := testBackend(t, func(context.Context, string) (ahp.Transport, error) { return f, nil })
	log := newUpdateLog()
	connectTestHost(t, b, "a", log.emit)
	ctx := testContext(t)
	if _, err := b.Chat(ctx, "a", testChatURI); err != nil {
		t.Fatal(err)
	}
	f.hold.Store(true)
	done := make(chan error, 1)
	limit := int64(200)
	var out ahptypes.ListSessionsResult
	go func() {
		done <- b.Request(ctx, "a", "listSessions", ahptypes.ListSessionsParams{Channel: ahptypes.RootResourceURI, Limit: &limit}, &out)
	}()
	var request ahptypes.JsonRpcRequest
	select {
	case request = <-f.started:
	case <-ctx.Done():
		t.Fatal("RPC did not start")
	}
	f.notify(t, "action", testAction(t, testChatURI, 1, `{"type":"chat/activityChanged","activity":"streaming during RPC"}`))
	log.wait(t, func(u service.Update) bool { return u.Kind == "action" && u.URI == testChatURI })
	chat, err := b.Chat(ctx, "a", testChatURI)
	if err != nil || chat.Activity == nil || *chat.Activity != "streaming during RPC" {
		t.Fatalf("read/action blocked by pending RPC: %+v %v", chat, err)
	}
	select {
	case err := <-done:
		t.Fatalf("RPC finished before response: %v", err)
	default:
	}
	if err := f.reply(ctx, request, ahptypes.ListSessionsResult{Items: []ahptypes.SessionSummary{{Title: "reply"}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("completion not committed")
	}
	if len(out.Items) != 1 || out.Items[0].Title != "reply" {
		t.Fatal(out)
	}
}

func TestDisposeRequestRetiresWatchedResourcesWithoutHostFailure(t *testing.T) {
	f := &responseReviewTransport{resourceTransport: &resourceTransport{fakeTransport: newFakeTransport("dispose", 0)}}
	b := testBackend(t, func(context.Context, string) (ahp.Transport, error) { return f, nil })
	log := newUpdateLog()
	connectTestHost(t, b, "a", log.emit)
	ctx := testContext(t)
	if _, err := b.Session(ctx, "a", testSessionURI); err != nil {
		t.Fatal(err)
	}
	for _, uri := range []string{testChatURI, unrelatedChatURI} {
		if _, err := b.Chat(ctx, "a", uri); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Request(ctx, "a", "disposeSession", ahptypes.DisposeSessionParams{Channel: testSessionURI}, nil); err != nil {
		t.Fatal(err)
	}
	_, err := b.invoke(ctx, "a", func(h *host) (any, error) {
		assertRetired(t, h, testSessionURI, testChatURI)
		if !h.desired[unrelatedChatURI] {
			t.Error("unrelated chat retired")
		}
		return nil, h.restoreDesired()
	})
	if err != nil {
		t.Fatal(err)
	}
	if f.count("subscribe", testSessionURI) != 1 || f.count("subscribe", testChatURI) != 1 {
		t.Fatal("disposed resource resubscribed")
	}
	f.notify(t, "action", testAction(t, unrelatedChatURI, 1, `{"type":"chat/activityChanged","activity":"alive"}`))
	log.wait(t, func(u service.Update) bool { return u.Kind == "action" && u.URI == unrelatedChatURI })
	chat, err := b.Chat(ctx, "a", unrelatedChatURI)
	if err != nil || chat.Activity == nil || *chat.Activity != "alive" {
		t.Fatalf("other chat disturbed: %+v %v", chat, err)
	}
}
