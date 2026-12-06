package bridge

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/microsoft/agent-host-protocol/clients/go/ahpws"
)

func TestNativeChildChatWireDiscoveryStreamingReadonlyAndReconnect(t *testing.T) {
	b, s := childFixture(t)
	server := &ahphost.WebSocketServer{Host: b.host, Token: "test-token"}
	ln, err := server.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	transport, err := ahpws.Connect(ctx, "ws://"+ln.Addr().String()+"/ahp-bridge?tkn=test-token")
	if err != nil {
		t.Fatal(err)
	}
	client, err := ahp.Connect(ctx, transport, ahp.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Shutdown(context.Background()) })
	if _, err := client.Initialize(ctx, "child-wire-client", ahptypes.SupportedProtocolVersions(), nil); err != nil {
		t.Fatal(err)
	}
	rootSnap, rootSub, err := client.Subscribe(ctx, s.chat)
	if err != nil {
		t.Fatal(err)
	}
	before := rootSnap.Snapshot.FromSeq
	b.host.Do(func() { b.onEventLocked(s, zotrpc.Event{Type: "child_chat", Child: childInfo()}) })
	root := rootSnap.Snapshot.State.Chat
	for {
		select {
		case ev := <-rootSub.Events():
			if a, ok := ev.(ahp.SubscriptionEventAction); ok {
				ahp.ApplyActionToChat(root, a.Envelope.Action)
			}
			card := spawningCard(root, nil, "run", "parent-call")
			if card != nil && cardChildURI(card) != "" {
				goto linked
			}
		case <-ctx.Done():
			t.Fatal("native child metadata did not reach client")
		}
	}
linked:
	uri := cardChildURI(spawningCard(root, nil, "run", "parent-call"))
	snap, sub, err := client.Subscribe(ctx, uri)
	if err != nil {
		t.Fatalf("linked chat not subscribable: %v", err)
	}
	child := snap.Snapshot.State.Chat
	if child == nil || child.Interactivity == nil || *child.Interactivity != ahptypes.ChatInteractivityReadOnly || child.Origin.Value.(*ahptypes.ChatToolOrigin).Chat != s.chat {
		t.Fatalf("wire child %+v", child)
	}
	b.host.Do(func() {
		update := *childInfo()
		update.Snapshot = false
		update.Events = []zotrpc.Event{{Type: "text_delta", Delta: "wire child output"}}
		b.onEventLocked(s, zotrpc.Event{Type: "child_chat", Child: &update})
	})
	for {
		select {
		case ev := <-sub.Events():
			if a, ok := ev.(ahp.SubscriptionEventAction); ok {
				ahp.ApplyActionToChat(child, a.Envelope.Action)
			}
			raw, _ := json.Marshal(child)
			if strings.Contains(string(raw), "wire child output") {
				goto streamed
			}
		case <-ctx.Done():
			t.Fatal("child live timeline did not reach client")
		}
	}
streamed:
	if _, err := client.Dispatch(ctx, uri, act(&ahptypes.ChatTurnStartedAction{TurnId: "unauthorized", StartedAt: now()})); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case ev := <-sub.Events():
			if a, ok := ev.(ahp.SubscriptionEventAction); ok && a.Envelope.RejectionReason != nil {
				goto rejected
			}
		case <-ctx.Done():
			t.Fatal("read-only mutation was not rejected on wire")
		}
	}
rejected:
	b.host.Do(func() { b.onEventLocked(s, zotrpc.Event{Type: "child_chat", Child: childInfo()}) })
	// The pinned SDK's generic event fan-out doesn't expose channel/snapshot.
	// Its reconnect path must still reload replacements rather than replay old
	// deltas into a rebuilt timeline. VS Code consumes the snapshot notification.
	tr, err := ahpws.Connect(ctx, "ws://"+ln.Addr().String()+"/ahp-bridge?tkn=test-token")
	if err != nil {
		t.Fatal(err)
	}
	reconnected, err := ahp.Connect(ctx, tr, ahp.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reconnected.Shutdown(context.Background()) })
	result, err := reconnected.Reconnect(ctx, "child-wire-client", before, []string{s.chat, uri, s.uri})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(result)
	if !strings.Contains(string(raw), `"type":"snapshot"`) || !strings.Contains(string(raw), uri) {
		t.Fatalf("replacement was replayed as stale actions: %s", raw)
	}
	latest, _, err := reconnected.Subscribe(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	state := latest.Snapshot.State.Chat
	if len(state.Turns) != 0 || state.ActiveTurn == nil || len(state.ActiveTurn.ResponseParts) != 3 {
		t.Fatalf("resnapshot duplicated child timeline %+v", state)
	}
}
