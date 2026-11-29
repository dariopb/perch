package bridge_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func activityToolText(t *testing.T, content []ahptypes.ToolResultContent) string {
	t.Helper()
	var text []string
	for _, block := range content {
		v, ok := block.Value.(*ahptypes.ToolResultTextContent)
		if !ok {
			t.Fatalf("expected text tool content, got %T", block.Value)
		}
		text = append(text, v.Text)
	}
	return strings.Join(text, "\n")
}

// Observe real WebSocket actions, not just the final snapshot: a mapper that
// drops progress or appends cumulative tails can still produce a correct final
// tool result. Apply each action with the official reducer and inspect it live.
func TestContinuousActivityProgress(t *testing.T) {
	e, _ := continuousEnv(t, bridge.Options{})
	c := e.connect("activity-client", true)
	_, chat, sub, mirror := c.newSession("activity", e.workdir)
	startTurn(t, c, chat, "activity-turn", "exercise activity-progress", nil)

	var activities, progress []string
	var starts, ready, completed int
	end := waitAction(t, sub, func(envelope ahptypes.ActionEnvelope) bool {
		if envelope.RejectionReason != nil {
			t.Fatalf("rejected pipeline action: %+v", envelope)
		}
		// Check every live state, including transient child cards/foreign text
		// which could disappear before the terminal snapshot.
		if strings.Contains(canonical(t, mirror), "FOREIGN PROGRESS") {
			t.Fatal("foreign-conversation progress became visible")
		}
		var tools []*ahptypes.ToolCallResponsePart
		if mirror.ActiveTurn != nil {
			for _, part := range mirror.ActiveTurn.ResponseParts {
				if tool, ok := part.Value.(*ahptypes.ToolCallResponsePart); ok {
					tools = append(tools, tool)
				}
			}
		}
		if len(tools) > 1 {
			t.Fatalf("orphan nested tool card: %s", canonical(t, tools))
		}
		switch a := envelope.Action.Value.(type) {
		case *ahptypes.ChatActivityChangedAction:
			status := ""
			if a.Activity != nil {
				status = *a.Activity
			}
			activities = append(activities, status)
			if !reflect.DeepEqual(mirror.Activity, a.Activity) {
				t.Fatalf("activity reducer did not apply %q", status)
			}
		case *ahptypes.ChatToolCallStartAction:
			starts++
			if a.ToolCallId != "activity_parent" || a.ToolName != "bash" {
				t.Fatalf("unexpected child/foreign tool start: %+v", a)
			}
		case *ahptypes.ChatToolCallReadyAction:
			ready++
			if a.ToolCallId != "activity_parent" || a.ToolInput == nil || a.ToolInput.Inline == nil || !strings.Contains(*a.ToolInput.Inline, "activity-command") {
				t.Fatalf("committed bash call not ready: %+v", a)
			}
		case *ahptypes.ChatToolCallContentChangedAction:
			if a.ToolCallId != "activity_parent" || a.TurnId != "activity-turn" {
				t.Fatalf("progress routed to wrong tool/turn: %+v", a)
			}
			text := activityToolText(t, a.Content)
			progress = append(progress, text)
			if len(tools) != 1 {
				t.Fatalf("live progress has %d tool cards", len(tools))
			}
			running, ok := tools[0].ToolCall.Value.(*ahptypes.ToolCallRunningState)
			if !ok || activityToolText(t, running.Content) != text {
				t.Fatalf("live mirror failed to replace progress: %s", canonical(t, tools))
			}
		case *ahptypes.ChatToolCallCompleteAction:
			completed++
			if a.ToolCallId != "activity_parent" || !a.Result.Success || activityToolText(t, a.Result.Content) != "final tool output" {
				t.Fatalf("terminal tool result: %+v", a)
			}
		}
		return turnEnded(envelope)
	}, mirror)
	if !isType[*ahptypes.ChatTurnCompleteAction](end) {
		t.Fatalf("pipeline did not complete: %s", canonical(t, end.Action))
	}
	if starts != 1 || ready != 1 || completed != 1 {
		t.Fatalf("tool lifecycle counts: start=%d ready=%d complete=%d", starts, ready, completed)
	}
	wantProgress := []string{
		"direct one",
		"direct one\ndirect two",
		"direct one\ndirect two\n[activity_parent/n/child] nested one",
		"direct one\ndirect two\n[activity_parent/n/child] nested one\nnested two",
	}
	if !reflect.DeepEqual(progress, wantProgress) {
		t.Fatalf("toolCallContentChanged must replace snapshots, dedupe repeats, and merge nested output\n got: %q\nwant: %q", progress, wantProgress)
	}
	// Other text-driven activity (Responding) is legitimate; require the host
	// pipeline's statuses in order, including both explicit resume transitions.
	wantActivity := []string{"Thinking", "Executing tools", "Awaiting approval", "Executing tools", "Waiting to retry", "Executing tools", ""}
	next := 0
	for _, status := range activities {
		if next < len(wantActivity) && status == wantActivity[next] {
			next++
		}
	}
	if next != len(wantActivity) || len(activities) == 0 || activities[len(activities)-1] != "" {
		t.Fatalf("missing waiting/resume/terminal activity: got %q, require %q", activities, wantActivity)
	}
	if mirror.ActiveTurn != nil || mirror.Activity != nil || len(mirror.Turns) != 1 || mirror.Turns[0].State != ahptypes.TurnStateComplete {
		t.Fatalf("terminal state not idle: %s", canonical(t, mirror))
	}
	var answer strings.Builder
	toolCount := 0
	for _, part := range mirror.Turns[0].ResponseParts {
		switch p := part.Value.(type) {
		case *ahptypes.MarkdownResponsePart:
			answer.WriteString(p.Content)
		case *ahptypes.ToolCallResponsePart:
			toolCount++
			done, ok := p.ToolCall.Value.(*ahptypes.ToolCallCompletedState)
			if !ok || done.ToolCallId != "activity_parent" || !done.Success || activityToolText(t, done.Content) != "final tool output" {
				t.Fatalf("terminal result failed to replace progress: %s", canonical(t, p))
			}
		}
	}
	if answer.String() != "Hello activity." || toolCount != 1 {
		t.Fatalf("partial/committed answer duplicated or orphan tool: answer=%q tools=%d", answer.String(), toolCount)
	}
	assertConverged(t, c, chat, mirror)
}
