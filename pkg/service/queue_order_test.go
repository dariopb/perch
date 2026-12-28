package service

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func TestQueueOrderValidation(t *testing.T) {
	queue := `"queuedMessages":[{"id":"a"},{"id":"b","kind":"queued"}],"steeringMessage":{"id":"steer","kind":"steering"}`
	for _, tc := range []struct{ name, body, state, target, code string }{
		{"permutation", `{"order":["b","a"]}`, queue, "", ""},
		{"unchanged allowed", `{"order":["a","b"]}`, queue, "", ""},
		{"empty queue allowed", `{"order":[]}`, "", "", ""},
		{"missing order", `{}`, queue, "", "invalid_request"},
		{"null", `{"order":null}`, queue, "", "invalid_request"},
		{"wrong element", `{"order":[1]}`, queue, "", "invalid_request"},
		{"unknown field", `{"order":[],"force":true}`, queue, "", "invalid_request"},
		{"duplicate field", `{"order":[],"order":[]}`, queue, "", "invalid_request"},
		{"duplicate ID", `{"order":["a","a"]}`, queue, "", "invalid_request"},
		{"empty ID", `{"order":["a",""]}`, queue, "", "invalid_request"},
		{"unknown ID", `{"order":["a","unknown"]}`, queue, "", "conflict"},
		{"omitted ID", `{"order":["a"]}`, queue, "", "conflict"},
		{"empty order nonempty queue", `{"order":[]}`, queue, "", "conflict"},
		{"steering slot is not queued", `{"order":["a","b","steer"]}`, queue, "", "conflict"},
		{"legacy steering is not queued", `{"order":["a","steer"]}`, `"queuedMessages":[{"id":"a"},{"id":"steer","kind":"steering"}]`, "", "conflict"},
		{"legacy steering excluded", `{"order":["a"]}`, `"queuedMessages":[{"id":"a"},{"id":"steer","kind":"steering"}]`, "", ""},
		{"unexpected target", `{"order":["b","a"]}`, queue, "a", "invalid_request"},
		{"authoritative duplicate IDs", `{"order":["a"]}`, `"queuedMessages":[{"id":"a"},{"id":"a"}]`, "", "conflict"},
		{"read only", `{"order":["b","a"]}`, `"interactivity":"read-only",` + queue, "", "unsupported"},
		{"active turn allowed", `{"order":["b","a"]}`, `"status":8,"activeTurn":{"id":"running"},` + queue, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			validationChat(t, b, tc.state)
			c := testCommand("queue.order", tc.body)
			c.Target = tc.target
			p, err := s.prepare(context.Background(), c)
			if tc.code != "" {
				requireCode(t, err, tc.code)
				if len(p.actions) != 0 {
					t.Fatal("rejected order produced actions")
				}
			} else {
				if err != nil || len(p.actions) != 1 || p.channel != testChatURI {
					t.Fatalf("prepare = %+v, %v", p, err)
				}
				a, ok := p.actions[0].Value.(*ahptypes.ChatQueuedMessagesReorderedAction)
				var in struct {
					Order []string `json:"order"`
				}
				if err := json.Unmarshal(c.Body, &in); err != nil {
					t.Fatal(err)
				}
				if !ok || a.Type != ahptypes.ActionTypeChatQueuedMessagesReordered || !reflect.DeepEqual(a.Order, in.Order) {
					t.Fatalf("action = %#v", p.actions[0].Value)
				}
			}
			if len(b.matching("Dispatch")) != 0 {
				t.Fatal("prepare dispatched")
			}
		})
	}
}

func TestQueueOrderAuthoritativeAcceptanceAndIdempotency(t *testing.T) {
	for _, reject := range []bool{false, true} {
		name := "accepted"
		if reject {
			name = "rejected"
		}
		t.Run(name, func(t *testing.T) {
			b := newFakeBackend()
			s := testService(t, b, "one")
			validationChat(t, b, `"queuedMessages":[{"id":"a","message":{"text":"first"}},{"id":"b","kind":"queued","message":{"text":"second"}}],"steeringMessage":{"id":"steer","kind":"steering"}`)
			type delivery struct {
				host, uri string
				action    ahptypes.StateAction
				receipt   DispatchResult
			}
			writes := make(chan delivery, 1)
			b.dispatchHook = func(_ context.Context, host, uri string, a ahptypes.StateAction, r DispatchResult) error {
				writes <- delivery{host, uri, a, r}
				return nil // Dispatch alone must not confirm or reorder.
			}
			c := testCommand("queue.order", `{"order":["b","a"]}`)
			c.IdempotencyKey = "reorder"
			op, err := s.Execute(context.Background(), c)
			if err != nil {
				t.Fatal(err)
			}
			var d delivery
			select {
			case d = <-writes:
			case <-time.After(time.Second):
				t.Fatal("no dispatch")
			}
			a, ok := d.action.Value.(*ahptypes.ChatQueuedMessagesReorderedAction)
			if !ok || a.Type != ahptypes.ActionTypeChatQueuedMessagesReordered || !reflect.DeepEqual(a.Order, []string{"b", "a"}) || d.host != "one" || d.uri != testChatURI {
				t.Fatalf("dispatch = %+v", d)
			}
			pending, err := s.Operation(c.Principal, op.ID)
			if err != nil || pending.State != "pending" {
				t.Fatalf("before ack = %+v, %v", pending, err)
			}
			assertQueue := func(want []string) {
				t.Helper()
				chat, err := s.Chat(context.Background(), c.HostID, c.Session, c.Chat)
				if err != nil {
					t.Fatal(err)
				}
				var ids []string
				for _, m := range chat.QueuedMessages {
					ids = append(ids, m.Id)
				}
				if !reflect.DeepEqual(ids, want) || chat.SteeringMessage == nil || chat.SteeringMessage.Id != "steer" {
					t.Fatalf("chat = %+v, want %v", chat, want)
				}
			}
			assertQueue([]string{"a", "b"})
			retry, err := s.Execute(context.Background(), c)
			if err != nil || retry.ID != op.ID || len(b.matching("Dispatch")) != 1 {
				t.Fatalf("pending retry = %+v, %v", retry, err)
			}
			changed := c
			changed.Body = json.RawMessage(`{"order":["a","b"]}`)
			_, err = s.Execute(context.Background(), changed)
			requireCode(t, err, "conflict")
			state, code := "confirmed", ""
			if reject {
				reason := "private host refusal"
				b.ack(d.host, d.uri, d.action, d.receipt, &reason)
				state, code = "failed", "upstream_rejected"
			} else {
				// The fake host applies the official reducer, then publishes its state.
				b.mu.Lock()
				outcome := ahp.ApplyActionToChat(b.chats[d.host][d.uri], d.action)
				data, marshalErr := json.Marshal(b.chats[d.host][d.uri])
				b.mu.Unlock()
				if outcome != ahp.ReduceOutcomeApplied || marshalErr != nil {
					t.Fatalf("reduce = %v, %v", outcome, marshalErr)
				}
				b.emit(d.host, Update{Kind: "chat", URI: d.uri, Generation: 1, Revision: 1, State: data})
				b.ack(d.host, d.uri, d.action, d.receipt, nil)
			}
			awaitOperation(t, s, op, state, code)
			want := []string{"b", "a"}
			if reject {
				want = []string{"a", "b"}
			}
			assertQueue(want)
			retry, err = s.Execute(context.Background(), c)
			if err != nil || retry.ID != op.ID || retry.State != state || len(b.matching("Dispatch")) != 1 {
				t.Fatalf("settled retry = %+v, %v", retry, err)
			}
		})
	}
}
