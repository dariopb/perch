package ahpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/service"
	"github.com/dariopb/perch/pkg/state"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const unrelatedChatURI = "ahp-chat:/unrelated"

// Ordinary subscriptions can return their authoritative snapshot separately.
type snapshotNotificationTransport struct{ *fakeTransport }

func (f *snapshotNotificationTransport) Send(ctx context.Context, m ahp.TransportMessage) error {
	parsed, err := m.IntoParsed()
	if err != nil {
		return err
	}
	if parsed.Request == nil || parsed.Request.Method != "subscribe" {
		return f.fakeTransport.Send(ctx, m)
	}
	r := *parsed.Request
	var params ahptypes.SubscribeParams
	if err := json.Unmarshal(r.Params, &params); err != nil {
		return err
	}
	if params.Channel != testChatURI {
		return f.fakeTransport.Send(ctx, m)
	}
	f.mu.Lock()
	f.requests = append(f.requests, r)
	f.mu.Unlock()
	if params.FlowControl != nil || params.View != nil {
		return fmt.Errorf("recovery must request full ordinary snapshots")
	}
	if err := f.enqueue(ctx, ahp.NewParsedMessage(ahptypes.JsonRpcMessage{SuccessResponse: &ahptypes.JsonRpcSuccessResponse{
		JsonRpc: ahptypes.JsonRpcV2, ID: r.ID, Result: json.RawMessage(`{}`),
	}})); err != nil {
		return err
	}
	var before, after ahptypes.StateAction
	_ = json.Unmarshal([]byte(`{"type":"chat/activityChanged","activity":"obsolete"}`), &before)
	_ = json.Unmarshal([]byte(`{"type":"chat/activityChanged","activity":"live"}`), &after)
	for _, item := range []struct {
		method string
		params any
	}{
		{"action", ahptypes.ActionEnvelope{Channel: testChatURI, ServerSeq: 9, Action: before}},
		{"channel/snapshot", ahptypes.ChannelSnapshotParams{Channel: testChatURI, Snapshot: ahptypes.Snapshot{
			Resource: testChatURI, FromSeq: 10, State: ahptypes.SnapshotState{Chat: &ahptypes.ChatState{Resource: testChatURI, Title: "Restored"}},
		}}},
		{"action", ahptypes.ActionEnvelope{Channel: testChatURI, ServerSeq: 11, Action: after}},
	} {
		raw, err := json.Marshal(item.params)
		if err != nil {
			return err
		}
		if err := f.enqueue(ctx, ahp.NewParsedMessage(ahptypes.JsonRpcMessage{Notification: &ahptypes.JsonRpcNotification{
			JsonRpc: ahptypes.JsonRpcV2, Method: item.method, Params: raw,
		}})); err != nil {
			return err
		}
	}
	return nil
}

func TestSubscribeSnapshotNotificationInstallsBeforeQueuedActions(t *testing.T) {
	f := &snapshotNotificationTransport{newFakeTransport("snapshot", 0)}
	b := testBackend(t, func(context.Context, string) (ahp.Transport, error) { return f, nil })
	log := newUpdateLog()
	connectTestHost(t, b, "a", log.emit)
	if _, err := b.Chat(testContext(t), "a", testChatURI); err != nil {
		t.Fatal(err)
	}
	log.wait(t, func(u service.Update) bool {
		return u.Kind == "action" && u.URI == testChatURI && u.Envelope.ServerSeq == 11
	})
	chat, err := b.Chat(testContext(t), "a", testChatURI)
	if err != nil || chat.Title != "Restored" || chat.Activity == nil || *chat.Activity != "live" {
		t.Fatalf("snapshot/action ordering: %+v %v", chat, err)
	}
	if f.count("initialize", "") != 1 || f.count("subscribe", testChatURI) != 1 {
		t.Fatal("snapshot notification caused a reconnect")
	}
}

func TestSnapshotReplacesHistoryWithoutReplayingStaleActions(t *testing.T) {
	h, _ := resourceHost(t, nil)
	if err := h.establish(); err != nil {
		t.Fatal(err)
	}
	cacheResource(t, h, testChatURI, ahptypes.SnapshotState{Chat: &ahptypes.ChatState{Resource: testChatURI}})
	log := newUpdateLog()
	h.emit = log.emit
	notification := func(method string, params any) ahptypes.JsonRpcNotification {
		t.Helper()
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		return ahptypes.JsonRpcNotification{Method: method, Params: raw}
	}
	restored := &ahptypes.ChatState{Resource: testChatURI, Title: "Restored history"}
	for i := 0; i < 21; i++ {
		turn := ahptypes.Turn{Id: fmt.Sprint(i), State: ahptypes.TurnStateComplete}
		for j := 0; j < 23; j++ {
			turn.ResponseParts = append(turn.ResponseParts, ahptypes.ResponsePart{Value: &ahptypes.MarkdownResponsePart{
				Kind: ahptypes.ResponsePartKindMarkdown, Id: fmt.Sprint(j), Content: strings.Repeat("x", 5500),
			}})
		}
		restored.Turns = append(restored.Turns, turn)
	}
	replacement := notification("channel/snapshot", ahptypes.ChannelSnapshotParams{
		Channel: testChatURI, Snapshot: ahptypes.Snapshot{Resource: testChatURI, FromSeq: 500, State: ahptypes.SnapshotState{Chat: restored}},
	})
	var pending []ahptypes.JsonRpcNotification
	for seq := int64(1); seq <= 500; seq++ {
		if seq == 251 {
			pending = append(pending, replacement)
		}
		pending = append(pending, notification("action", testAction(t, testChatURI, seq, `{"type":"chat/activityChanged","activity":"historical"}`)))
	}
	if err := h.notifications(pending); err != nil {
		t.Fatal(err)
	}
	if len(log.updates) != 501 || log.updates[0].Kind != "chat" || !log.updates[0].Snapshot {
		t.Fatalf("history should publish one snapshot plus acknowledgements, got %d updates", len(log.updates))
	}
	chat, err := h.store.Chat(testChatURI)
	if err != nil || len(chat.Turns) != 21 || chat.ActiveTurn != nil || chat.Activity != nil {
		t.Fatal("stale replay changed restored idle history", err)
	}
	// A replacement may reset a checkpoint after the upstream restarts.
	if err := h.notification(notification("channel/snapshot", ahptypes.ChannelSnapshotParams{
		Channel: testChatURI, Snapshot: ahptypes.Snapshot{Resource: testChatURI, FromSeq: 2, State: ahptypes.SnapshotState{Chat: &ahptypes.ChatState{Resource: testChatURI, Title: "Restarted"}}},
	})); err != nil {
		t.Fatal(err)
	}
	if err := h.notification(notification("action", testAction(t, testChatURI, 3, `{"type":"chat/activityChanged","activity":"current"}`))); err != nil {
		t.Fatal(err)
	}
	chat, err = h.store.Chat(testChatURI)
	if err != nil || chat.Title != "Restarted" || len(chat.Turns) != 0 || chat.Activity == nil || *chat.Activity != "current" {
		t.Fatal("lower-checkpoint authoritative replacement did not win", err)
	}
}

func TestActionBurstCoalescesProjectionsButPreservesEnvelopeOrder(t *testing.T) {
	h, _ := resourceHost(t, nil)
	if err := h.establish(); err != nil {
		t.Fatal(err)
	}
	cacheResource(t, h, testChatURI, ahptypes.SnapshotState{Chat: &ahptypes.ChatState{Resource: testChatURI}})
	cacheResource(t, h, testSessionURI, ahptypes.SnapshotState{Session: &ahptypes.SessionState{Title: "Before"}})
	log := newUpdateLog()
	h.emit = log.emit
	var pending []ahptypes.JsonRpcNotification
	for seq := int64(1); seq <= 256; seq++ {
		env := testAction(t, testChatURI, seq, fmt.Sprintf(`{"type":"chat/activityChanged","activity":"%d"}`, seq))
		if seq%2 == 0 {
			env = testAction(t, testSessionURI, seq, fmt.Sprintf(`{"type":"session/titleChanged","title":"%d"}`, seq))
		}
		if seq == 255 {
			reason := "rejected"
			env.RejectionReason = &reason
		}
		raw, _ := json.Marshal(env)
		pending = append(pending, ahptypes.JsonRpcNotification{Method: "action", Params: raw})
	}
	if err := h.notifications(pending); err != nil {
		t.Fatal(err)
	}
	if len(log.updates) != 258 {
		t.Fatalf("expected 2 projections and 256 envelopes, got %d", len(log.updates))
	}
	for i, u := range log.updates[2:] {
		if u.Kind != "action" || u.Envelope.ServerSeq != int64(i+1) || (i == 254 && u.Envelope.RejectionReason == nil) {
			t.Fatal("coalescing lost/reordered an action or rejection")
		}
	}
	chat, _ := h.store.Chat(testChatURI)
	session, _ := h.store.Session(testSessionURI)
	if chat.Activity == nil || *chat.Activity != "253" || session.Title != "256" {
		t.Fatal("batched reducers diverged")
	}
	// Replaying the same burst must not publish any large state again.
	start := len(log.updates)
	if err := h.notifications(pending); err != nil {
		t.Fatal(err)
	}
	for _, u := range log.updates[start:] {
		if u.Kind != "action" {
			t.Fatal("duplicate replay republished unchanged state")
		}
	}
}

func TestSnapshotNotificationsRejectMismatchesAndIgnoreUnselected(t *testing.T) {
	h, _ := resourceHost(t, nil)
	if err := h.establish(); err != nil {
		t.Fatal(err)
	}
	cacheResource(t, h, testChatURI, ahptypes.SnapshotState{Chat: &ahptypes.ChatState{Resource: testChatURI, Title: "Original"}})
	original, revision, _ := h.store.Snapshot(testChatURI)
	for _, snapshot := range []ahptypes.Snapshot{
		{Resource: unrelatedChatURI, State: ahptypes.SnapshotState{Chat: &ahptypes.ChatState{Resource: unrelatedChatURI}}},
		{Resource: testChatURI, State: ahptypes.SnapshotState{Session: &ahptypes.SessionState{Title: "Wrong kind"}}},
		{Resource: testChatURI, FromSeq: -1, State: ahptypes.SnapshotState{Chat: &ahptypes.ChatState{Resource: testChatURI}}},
		{Resource: testChatURI, State: ahptypes.SnapshotState{Chat: &ahptypes.ChatState{Resource: unrelatedChatURI}}},
	} {
		raw, _ := json.Marshal(ahptypes.ChannelSnapshotParams{Channel: testChatURI, Snapshot: snapshot})
		if err := h.notification(ahptypes.JsonRpcNotification{Method: "channel/snapshot", Params: raw}); !errors.Is(err, errProtocol) {
			t.Fatalf("invalid snapshot accepted: %v", err)
		}
	}
	raw, _ := json.Marshal(ahptypes.ChannelSnapshotParams{Channel: unrelatedChatURI, Snapshot: ahptypes.Snapshot{
		Resource: unrelatedChatURI, State: ahptypes.SnapshotState{Chat: &ahptypes.ChatState{Resource: unrelatedChatURI}},
	}})
	if err := h.notification(ahptypes.JsonRpcNotification{Method: "channel/snapshot", Params: raw}); err != nil {
		t.Fatal(err)
	}
	after, rev, _ := h.store.Snapshot(testChatURI)
	if rev != revision || string(after) != string(original) || h.store.Revision(unrelatedChatURI) != 0 {
		t.Fatal("invalid/unselected notification changed cached resources")
	}
}

// Inject typed subscribe failures without a socket or a live host.
type resourceTransport struct {
	*fakeTransport
	missing map[string]int32
}

func (f *resourceTransport) Send(ctx context.Context, m ahp.TransportMessage) error {
	parsed, err := m.IntoParsed()
	if err != nil {
		return err
	}
	if parsed.Request == nil || parsed.Request.Method != "subscribe" {
		return f.fakeTransport.Send(ctx, m)
	}
	r := *parsed.Request
	var p ahptypes.SubscribeParams
	if err := json.Unmarshal(r.Params, &p); err != nil {
		return err
	}
	code, missing := f.missing[p.Channel]
	if !missing && p.Channel != unrelatedChatURI {
		return f.fakeTransport.Send(ctx, m)
	}
	f.mu.Lock()
	f.requests = append(f.requests, r)
	f.mu.Unlock()
	if missing {
		return f.enqueue(ctx, ahp.NewParsedMessage(ahptypes.JsonRpcMessage{ErrorResponse: &ahptypes.JsonRpcErrorResponse{
			JsonRpc: ahptypes.JsonRpcV2, ID: r.ID, Error: ahptypes.JsonRpcError{Code: code, Message: "missing"},
		}}))
	}
	out := ahptypes.SubscribeResult{Snapshot: &ahptypes.Snapshot{Resource: p.Channel, State: ahptypes.SnapshotState{Chat: &ahptypes.ChatState{Resource: p.Channel, Title: "Unrelated"}}}}
	raw, err := json.Marshal(out)
	if err != nil {
		return err
	}
	return f.enqueue(ctx, ahp.NewParsedMessage(ahptypes.JsonRpcMessage{SuccessResponse: &ahptypes.JsonRpcSuccessResponse{JsonRpc: ahptypes.JsonRpcV2, ID: r.ID, Result: raw}}))
}

func resourceHost(t *testing.T, missing map[string]int32) (*host, *resourceTransport) {
	t.Helper()
	f := &resourceTransport{fakeTransport: newFakeTransport("resources", 0), missing: missing}
	b := New(Options{TransportFactory: func(context.Context, string) (ahp.Transport, error) { return f, nil }, DialTimeout: testWait, RequestTimeout: testWait})
	h := &host{b: b, config: model.Host{ID: "resources", Endpoint: "ws://resources/rpc"}, ctx: testContext(t), clientID: "resource-test", store: state.New(), desired: map[string]bool{ahptypes.RootResourceURI: true}, refresh: make(chan struct{}, 1)}
	b.hosts[h.config.ID] = h
	t.Cleanup(h.closeClient)
	return h, f
}

func cacheResource(t *testing.T, h *host, uri string, value ahptypes.SnapshotState) {
	t.Helper()
	if _, _, err := h.store.Replace(uri, ahptypes.Snapshot{Resource: uri, State: value}); err != nil {
		t.Fatal(err)
	}
	h.desired[uri] = true
}

func cacheSessionAndChats(t *testing.T, h *host) {
	t.Helper()
	// The associated chat deliberately does not share the session URI suffix.
	cacheResource(t, h, testSessionURI, ahptypes.SnapshotState{Session: &ahptypes.SessionState{Chats: []ahptypes.ChatSummary{{Resource: "ahp-chat:/associated"}}}})
	cacheResource(t, h, "ahp-chat:/associated", ahptypes.SnapshotState{Chat: &ahptypes.ChatState{Resource: "ahp-chat:/associated"}})
	// A matching suffix is NOT proof of ownership.
	cacheResource(t, h, testChatURI, ahptypes.SnapshotState{Chat: &ahptypes.ChatState{Resource: testChatURI}})
	cacheResource(t, h, unrelatedChatURI, ahptypes.SnapshotState{Chat: &ahptypes.ChatState{Resource: unrelatedChatURI}})
}

func assertRetired(t *testing.T, h *host, uris ...string) {
	t.Helper()
	for _, uri := range uris {
		if h.desired[uri] {
			t.Errorf("%s remains desired", uri)
		}
		if _, _, err := h.store.Snapshot(uri); !errors.Is(err, state.ErrNotFound) {
			t.Errorf("%s remains cached: %v", uri, err)
		}
	}
}

func assertUnrelatedSurvives(t *testing.T, h *host) {
	t.Helper()
	for _, uri := range []string{testChatURI, unrelatedChatURI} {
		if !h.desired[uri] {
			t.Errorf("unrelated %s retired", uri)
		}
		if _, err := h.store.Chat(uri); err != nil {
			t.Errorf("unrelated %s lost: %v", uri, err)
		}
	}
	if !h.desired[ahptypes.RootResourceURI] {
		t.Error("root retired")
	}
}

func TestWatchedSessionRetirement(t *testing.T) {
	for _, notification := range []bool{false, true} {
		t.Run(fmt.Sprintf("notification=%t", notification), func(t *testing.T) {
			h, f := resourceHost(t, nil)
			if err := h.establish(); err != nil {
				t.Fatal(err)
			}
			cacheSessionAndChats(t, h)
			if notification {
				raw, _ := json.Marshal(ahptypes.SessionRemovedParams{Channel: ahptypes.RootResourceURI, Session: testSessionURI})
				if err := h.notification(ahptypes.JsonRpcNotification{Method: "root/sessionRemoved", Params: raw}); err != nil {
					t.Fatal(err)
				}
				if len(h.refresh) != 1 {
					t.Error("removal did not schedule catalog refresh")
				}
			} else {
				// The dispose completion path calls this actor-owned hook.
				h.retireSession(testSessionURI)
			}
			h.retireSession(testSessionURI) // idempotent
			assertRetired(t, h, testSessionURI, "ahp-chat:/associated")
			assertUnrelatedSurvives(t, h)
			// Late actions for retired channels are ignored, not host failures.
			env := testAction(t, testSessionURI, 1, `{"type":"session/ready"}`)
			raw, _ := json.Marshal(env)
			if err := h.notification(ahptypes.JsonRpcNotification{Method: "action", Params: raw}); err != nil {
				t.Fatal(err)
			}
			if err := h.restoreDesired(); err != nil {
				t.Fatal(err)
			}
			if f.count("subscribe", testSessionURI) != 0 || f.count("subscribe", "ahp-chat:/associated") != 0 {
				t.Error("retired resources resubscribed")
			}
		})
	}
}

func TestMissingResourceOnRestore(t *testing.T) {
	for _, code := range []int32{ahptypes.ErrorCodeNotFound, ahptypes.ErrorCodeSessionNotFound} {
		for _, uri := range []string{testSessionURI, "ahp-chat:/associated"} {
			t.Run(fmt.Sprintf("%d/%s", code, uri), func(t *testing.T) {
				h, f := resourceHost(t, map[string]int32{uri: code})
				cacheSessionAndChats(t, h)
				if err := h.establish(); err != nil {
					t.Fatalf("missing nonroot failed establishment: %v", err)
				}
				assertRetired(t, h, uri)
				if uri == testSessionURI {
					assertRetired(t, h, "ahp-chat:/associated")
					if f.count("subscribe", "ahp-chat:/associated") != 0 {
						t.Error("associated chat subscribed before missing session retired")
					}
				} else {
					if _, err := h.store.Session(testSessionURI); err != nil || !h.desired[testSessionURI] {
						t.Fatalf("missing chat retired session: %v", err)
					}
				}
				assertUnrelatedSurvives(t, h)
				if err := h.restoreDesired(); err != nil {
					t.Fatal(err)
				}
				if f.count("subscribe", uri) != 1 {
					t.Error("periodic reconciliation retried retired resource")
				}
			})
		}
	}
}

func TestMissingSessionDuringPeriodicReconciliation(t *testing.T) {
	h, f := resourceHost(t, map[string]int32{testSessionURI: ahptypes.ErrorCodeNotFound})
	if err := h.establish(); err != nil {
		t.Fatal(err)
	}
	cacheSessionAndChats(t, h)
	// Exercise the same reconciliation entry point used by the serve ticker.
	if err := h.restoreDesired(); err != nil {
		t.Fatal(err)
	}
	assertRetired(t, h, testSessionURI, "ahp-chat:/associated")
	assertUnrelatedSurvives(t, h)
	if err := h.restoreDesired(); err != nil {
		t.Fatal(err)
	}
	if f.count("subscribe", testSessionURI) != 1 || f.count("subscribe", "ahp-chat:/associated") != 0 {
		t.Error("periodic reconciliation restored retired resources")
	}
}

func TestRestoreDoesNotSwallowOtherErrors(t *testing.T) {
	for _, tc := range []struct {
		uri  string
		code int32
	}{
		{ahptypes.RootResourceURI, ahptypes.ErrorCodeNotFound},
		{testSessionURI, ahptypes.ErrorCodeProviderNotFound},
	} {
		t.Run(tc.uri, func(t *testing.T) {
			h, _ := resourceHost(t, map[string]int32{tc.uri: tc.code})
			cacheSessionAndChats(t, h)
			var rpc *ahp.RPCError
			if err := h.establish(); !errors.As(err, &rpc) || rpc.Code != tc.code {
				t.Fatalf("expected upstream error %d, got %v", tc.code, err)
			}
			if !h.desired[tc.uri] {
				t.Error("non-retirable error removed desired resource")
			}
		})
	}
}
