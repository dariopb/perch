package copilotbridge

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/copilotacp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
)

func TestMalformedTurnStartRejectedBeforeCopilotPrompt(t *testing.T) {
	cwd := t.TempDir()
	b, h, c := setup(t, Options{ACP: copilotacp.Options{Binary: fake(t)}, DefaultCWD: cwd, SessionsDir: t.TempDir()})
	create(t, b, h, c, "validation", cwd)
	_, subscription, err := c.Subscribe(context.Background(), ahphost.ChatURI("validation"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	for _, timestamp := range []string{"", "invalid"} {
		dispatch(t, c, "validation", action("chat/turnStarted", map[string]any{
			"turnId": "bad", "startedAt": timestamp,
			"message": map[string]any{"text": "must not run", "origin": map[string]any{"kind": "user"}},
		}))
		select {
		case event := <-subscription.Events():
			a, ok := event.(ahp.SubscriptionEventAction)
			if !ok || a.Envelope.RejectionReason == nil || !strings.Contains(*a.Envelope.RejectionReason, "startedAt") {
				t.Fatalf("expected timestamp rejection, got %+v", event)
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for rejection")
		}
		h.Do(func() {
			s := b.sessions[ahphost.SessionURI("validation")]
			chat := h.ChatLocked(s.chat)
			if s.busy || s.turn != "" || chat.ActiveTurn != nil || len(chat.Turns) != 0 {
				t.Error("malformed action reached Copilot or mutated chat")
			}
		})
	}
	start(t, c, "validation", "good", "hello", nil)
	wait(t, h, func() bool { return len(h.ChatLocked(ahphost.ChatURI("validation")).Turns) == 1 })
	settled(t, b, h, "validation")
	if !strings.Contains(chatJSON(h, "validation"), "reply:hello") {
		t.Fatal("valid turn failed after malformed actions")
	}
}
