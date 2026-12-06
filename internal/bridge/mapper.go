package bridge

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const (
	activityThinking   = "Thinking"
	activityResponding = "Responding"
)

type outcome int

const (
	outcomeComplete outcome = iota
	outcomeCancelled
	outcomeError
)

// Caps include pre-call progress and completed-call tombstones. Once full,
// ignore new IDs rather than evicting tombstones and accepting late progress.
const (
	maxTurnTools       = 256
	maxProgressSources = 64
	maxProgressBytes   = 16 << 10
)

type toolCall struct {
	name                 string
	started              bool
	ready                bool // only a committed tool_call can make a tool ready
	done                 bool
	progress             map[string]string
	rendered             string
	running              string
	finished             string // past-tense description
	status               string
	meta                 map[string]json.RawMessage
	childURI, childTitle string
	linkRendered         bool
}

// turnMapper translates one AHP turn's worth of zot events into chat
// actions. One zot `prompt` (from `prompt` until `done`) is one AHP turn,
// however many model calls and tool calls it contains.
//
// zot streams answer text with no part identity, so the mapper opens a new
// markdown (or reasoning) part whenever the kind of content changes or a tool
// call intervenes, and appends to it otherwise. `chat/delta` only appends to
// an existing part, so parts are created lazily with their first chunk.
type turnMapper struct {
	turnID    string
	startedAt time.Time
	cwd       string
	model     string

	partSeq  int
	partID   string
	partKind ahptypes.ResponsePartKind

	tools         map[string]*toolCall
	usage         ahptypes.UsageInfo
	hasUsage      bool
	usageReports  map[string]zotrpc.Event
	usageSeq      int
	contextTokens *int64
	contextWindow int64
	latestRoot    *zotrpc.Event
	runID         string

	result       outcome
	errMsg       string
	activity     *string
	hostActivity string
	finished     bool
}

func newTurnMapper(turnID string, startedAt time.Time, cwd, model string) *turnMapper {
	return &turnMapper{turnID: turnID, startedAt: startedAt, cwd: cwd, model: model, tools: map[string]*toolCall{}, usageReports: map[string]zotrpc.Event{}}
}

func act(v any) ahptypes.StateAction {
	// Every action struct pointer satisfies StateAction's marker interface.
	switch a := v.(type) {
	case *ahptypes.ChatResponsePartAction:
		a.Type = ahptypes.ActionTypeChatResponsePart
		return ahptypes.StateAction{Value: a}
	case *ahptypes.ChatDeltaAction:
		a.Type = ahptypes.ActionTypeChatDelta
		return ahptypes.StateAction{Value: a}
	case *ahptypes.ChatReasoningAction:
		a.Type = ahptypes.ActionTypeChatReasoning
		return ahptypes.StateAction{Value: a}
	case *ahptypes.ChatToolCallStartAction:
		a.Type = ahptypes.ActionTypeChatToolCallStart
		return ahptypes.StateAction{Value: a}
	case *ahptypes.ChatToolCallDeltaAction:
		a.Type = ahptypes.ActionTypeChatToolCallDelta
		return ahptypes.StateAction{Value: a}
	case *ahptypes.ChatToolCallReadyAction:
		a.Type = ahptypes.ActionTypeChatToolCallReady
		return ahptypes.StateAction{Value: a}
	case *ahptypes.ChatToolCallContentChangedAction:
		a.Type = ahptypes.ActionTypeChatToolCallContentChanged
		return ahptypes.StateAction{Value: a}
	case *ahptypes.ChatToolCallCompleteAction:
		a.Type = ahptypes.ActionTypeChatToolCallComplete
		return ahptypes.StateAction{Value: a}
	case *ahptypes.ChatUsageAction:
		a.Type = ahptypes.ActionTypeChatUsage
		return ahptypes.StateAction{Value: a}
	case *ahptypes.ChatActivityChangedAction:
		a.Type = ahptypes.ActionTypeChatActivityChanged
		return ahptypes.StateAction{Value: a}
	case *ahptypes.ChatTurnCompleteAction:
		a.Type = ahptypes.ActionTypeChatTurnComplete
		return ahptypes.StateAction{Value: a}
	case *ahptypes.ChatTurnCancelledAction:
		a.Type = ahptypes.ActionTypeChatTurnCancelled
		return ahptypes.StateAction{Value: a}
	case *ahptypes.ChatErrorAction:
		a.Type = ahptypes.ActionTypeChatError
		return ahptypes.StateAction{Value: a}
	case *ahptypes.ChatTurnStartedAction:
		a.Type = ahptypes.ActionTypeChatTurnStarted
		return ahptypes.StateAction{Value: a}
	case *ahptypes.ChatPendingMessageRemovedAction:
		a.Type = ahptypes.ActionTypeChatPendingMessageRemoved
		return ahptypes.StateAction{Value: a}
	case *ahptypes.ChatDraftChangedAction:
		a.Type = ahptypes.ActionTypeChatDraftChanged
		return ahptypes.StateAction{Value: a}
	case *ahptypes.SessionReadyAction:
		a.Type = ahptypes.ActionTypeSessionReady
		return ahptypes.StateAction{Value: a}
	case *ahptypes.SessionCreationFailedAction:
		a.Type = ahptypes.ActionTypeSessionCreationFailed
		return ahptypes.StateAction{Value: a}
	case *ahptypes.SessionChatAddedAction:
		a.Type = ahptypes.ActionTypeSessionChatAdded
		return ahptypes.StateAction{Value: a}
	case *ahptypes.SessionChatUpdatedAction:
		a.Type = ahptypes.ActionTypeSessionChatUpdated
		return ahptypes.StateAction{Value: a}
	case *ahptypes.SessionDefaultChatChangedAction:
		a.Type = ahptypes.ActionTypeSessionDefaultChatChanged
		return ahptypes.StateAction{Value: a}
	case *ahptypes.SessionTitleChangedAction:
		a.Type = ahptypes.ActionTypeSessionTitleChanged
		return ahptypes.StateAction{Value: a}
	case *ahptypes.RootActiveSessionsChangedAction:
		a.Type = ahptypes.ActionTypeRootActiveSessionsChanged
		return ahptypes.StateAction{Value: a}
	case *ahptypes.SessionChangesetsChangedAction:
		a.Type = ahptypes.ActionTypeSessionChangesetsChanged
		return ahptypes.StateAction{Value: a}
	case *ahptypes.ChatChangesetsChangedAction:
		a.Type = ahptypes.ActionTypeChatChangesetsChanged
		return ahptypes.StateAction{Value: a}
	case *ahptypes.ChangesetStatusChangedAction:
		a.Type = ahptypes.ActionTypeChangesetStatusChanged
		return ahptypes.StateAction{Value: a}
	case *ahptypes.ChangesetContentChangedAction:
		a.Type = ahptypes.ActionTypeChangesetContentChanged
		return ahptypes.StateAction{Value: a}
	}
	panic(fmt.Sprintf("bridge: unsupported action %T", v))
}

func (m *turnMapper) setActivity(text string) []ahptypes.StateAction {
	if (m.activity == nil && text == "") || (m.activity != nil && *m.activity == text) {
		return nil
	}
	a := &ahptypes.ChatActivityChangedAction{}
	if text == "" {
		m.activity = nil
	} else {
		t := text
		m.activity = &t
		a.Activity = &t
	}
	return []ahptypes.StateAction{act(a)}
}

// Lifecycle guesses must not replace the host's authoritative status.
func (m *turnMapper) fallbackActivity(text string) []ahptypes.StateAction {
	if m.hostActivity != "" {
		return nil
	}
	return m.setActivity(text)
}

func (m *turnMapper) textActivity(text string) []ahptypes.StateAction {
	switch m.hostActivity {
	case "", "Thinking", "Responding", "Working", "Executing tools":
		return m.setActivity(text)
	default:
		// Wait, approval, retry, recovery and other host blockers remain visible.
		return nil
	}
}

func (m *turnMapper) endPart() { m.partID = "" }

// appendText streams answer or reasoning text into the current part.
func (m *turnMapper) appendText(kind ahptypes.ResponsePartKind, text string) []ahptypes.StateAction {
	if text == "" {
		return nil
	}
	status := activityResponding
	if kind == ahptypes.ResponsePartKindReasoning {
		status = activityThinking
	}
	out := m.textActivity(status)
	if m.partID == "" || m.partKind != kind {
		m.partSeq++
		m.partID = fmt.Sprintf("%s:p%d", m.turnID, m.partSeq)
		m.partKind = kind
		var part ahptypes.ResponsePart
		if kind == ahptypes.ResponsePartKindReasoning {
			started := time.Now().UTC().Format(time.RFC3339Nano)
			part.Value = &ahptypes.ReasoningResponsePart{Kind: kind, Id: m.partID, Content: text, StartedAt: &started}
		} else {
			part.Value = &ahptypes.MarkdownResponsePart{Kind: kind, Id: m.partID, Content: text}
		}
		return append(out, act(&ahptypes.ChatResponsePartAction{TurnId: m.turnID, Part: part}))
	}
	if kind == ahptypes.ResponsePartKindReasoning {
		return append(out, act(&ahptypes.ChatReasoningAction{TurnId: m.turnID, PartId: m.partID, Content: text}))
	}
	return append(out, act(&ahptypes.ChatDeltaAction{TurnId: m.turnID, PartId: m.partID, Content: text}))
}

func (m *turnMapper) tool(id, name string) *toolCall {
	t := m.tools[id]
	if t == nil {
		if id == "" || len(m.tools) >= maxTurnTools {
			return nil
		}
		t = &toolCall{name: name, progress: map[string]string{}}
		m.tools[id] = t
	}
	if t.name == "" || t.name == "tool" {
		t.name = name
	}
	return t
}

func (m *turnMapper) startTool(id, name string) []ahptypes.StateAction {
	t := m.tool(id, name)
	if t == nil || t.started || t.done {
		return nil
	}
	t.started = true
	m.endPart()
	if t.name == "" {
		t.name = "tool"
	}
	return []ahptypes.StateAction{act(&ahptypes.ChatToolCallStartAction{
		TurnId: m.turnID, ToolCallId: id, ToolName: t.name, DisplayName: displayName(t.name),
	})}
}

func (m *turnMapper) readyTool(id, name string, args json.RawMessage) []ahptypes.StateAction {
	out := m.startTool(id, name)
	t := m.tools[id]
	if t == nil || t.ready || t.done {
		return out
	}
	t.ready = true
	running, finished := describeTool(t.name, args, m.cwd)
	t.running, t.finished = running, finished
	confirmed := ahptypes.ToolCallConfirmationReasonSetting
	ready := &ahptypes.ChatToolCallReadyAction{
		TurnId:            m.turnID,
		ToolCallId:        id,
		InvocationMessage: ahptypes.NewStringOrMarkdownPlain(running),
		// The continuous host owns execution/approval policy. The mapper
		// projects committed calls, not an approval broker.
		Confirmed: &confirmed,
		Meta:      t.meta,
	}
	if len(args) > 0 && string(args) != "null" {
		s := string(args)
		ready.ToolInput = &ahptypes.ToolInput{Inline: &s}
	}
	if t.status != "" {
		ready.InvocationMessage = ahptypes.NewStringOrMarkdownPlain(t.status)
	}
	out = append(out, act(ready))
	out = append(out, m.fallbackActivity(running)...)
	return append(out, m.flushProgress(id, t)...)
}

func textContent(text string) []ahptypes.ToolResultContent {
	return []ahptypes.ToolResultContent{{Value: &ahptypes.ToolResultTextContent{Type: ahptypes.ToolResultContentTypeText, Text: text}}}
}

func blocksText(blocks []zotrpc.ContentBlock) string {
	var parts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		case "image":
			parts = append(parts, fmt.Sprintf("[image %s, %d bytes]", b.MimeType, b.Bytes))
		case "tool_result":
			if t := blocksText(b.Content); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// flushProgress joins distinct sources, never individual delta chunks. The
// projection already labels nested text; IDs are only ordering/ownership keys.
func (m *turnMapper) flushProgress(id string, t *toolCall) []ahptypes.StateAction {
	if !t.ready || t.done {
		return nil
	}
	keys := make([]string, 0, len(t.progress))
	for source := range t.progress {
		keys = append(keys, source)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, source := range keys {
		parts = append(parts, t.progress[source])
	}
	joined := strings.Join(parts, "\n")
	text := tail(joined, maxProgressBytes)
	if len(joined) > maxProgressBytes {
		// Keep every source's state visible even when output tails overflow.
		var headings []string
		for _, part := range parts {
			headings = append(headings, firstLine(part))
		}
		header := tail(strings.Join(headings, "\n"), maxProgressBytes/3) + "\n…\n"
		text = header + tail(joined, maxProgressBytes-len(header))
	}
	if text == t.rendered && (t.childURI == "" || t.linkRendered) {
		return nil
	}
	t.rendered = text
	t.linkRendered = t.childURI != ""
	return []ahptypes.StateAction{act(&ahptypes.ChatToolCallContentChangedAction{
		TurnId: m.turnID, ToolCallId: id, Content: toolContent(t, textContent(text)), Meta: t.meta,
	})}
}

func (m *turnMapper) toolProgress(ev zotrpc.Event) []ahptypes.StateAction {
	if ev.ID == "" || (ev.Text == "" && m.tools[ev.ID] == nil) {
		return nil
	}
	t := m.tool(ev.ID, ev.Name)
	if t == nil || t.done {
		return nil
	}
	source := ev.ProgressSource
	if source == "" {
		source = ev.ID
	}
	if ev.Text == "" {
		if ev.ProgressSnapshot {
			delete(t.progress, source)
		}
	} else {
		previous, exists := t.progress[source]
		if !exists && len(t.progress) >= maxProgressSources {
			return nil
		}
		text := tail(ev.Text, maxProgressBytes)
		if !ev.ProgressSnapshot {
			text = tail(previous+ev.Text, maxProgressBytes)
		}
		t.progress[source] = text
	}
	if !t.started && len(t.progress) == 0 {
		delete(m.tools, ev.ID)
		return nil
	}
	return m.flushProgress(ev.ID, t)
}

func (m *turnMapper) toolFallback() []ahptypes.StateAction {
	ids := make([]string, 0)
	for id, t := range m.tools {
		if t.ready && !t.done {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if len(ids) > 0 {
		return m.fallbackActivity(m.tools[ids[0]].running)
	}
	return m.fallbackActivity(activityThinking)
}

// handle maps one zot event.
func (m *turnMapper) handle(ev zotrpc.Event) []ahptypes.StateAction {
	if m.finished {
		return nil
	}
	if ev.RunID != "" {
		m.runID = ev.RunID
	}
	switch ev.Type {
	case "activity":
		m.hostActivity = ev.Text
		return m.setActivity(ev.Text)
	case "turn_start":
		m.endPart()
		return m.fallbackActivity(activityThinking)
	case "assistant_start":
		m.endPart()
		return nil
	case "text_delta":
		return m.appendText(ahptypes.ResponsePartKindMarkdown, ev.Delta)
	case "reasoning_delta":
		return m.appendText(ahptypes.ResponsePartKindReasoning, ev.Delta)
	case "tool_use_start":
		if ev.ID == "" {
			return nil
		}
		return m.startTool(ev.ID, ev.Name)
	case "tool_use_args":
		t := m.tools[ev.ID]
		if t == nil || !t.started || t.ready || ev.Delta == "" {
			return nil
		}
		d := ev.Delta
		return []ahptypes.StateAction{act(&ahptypes.ChatToolCallDeltaAction{TurnId: m.turnID, ToolCallId: ev.ID, Content: &d})}
	case "tool_call":
		if ev.ID == "" {
			return nil
		}
		return m.readyTool(ev.ID, ev.Name, ev.Args)
	case "tool_link":
		return m.toolLink(ev)
	case "tool_status":
		return m.toolStatus(ev)
	case "tool_progress":
		return m.toolProgress(ev)
	case "tool_result":
		if ev.ID == "" {
			return nil
		}
		t := m.tools[ev.ID]
		if t == nil || !t.ready || t.done {
			return nil
		}
		var out []ahptypes.StateAction
		t.done = true
		t.progress, t.rendered = nil, ""
		text := blocksText(ev.Content)
		res := ahptypes.ToolCallResult{Success: !ev.IsError}
		if text != "" {
			res.Content = textContent(text)
		}
		if ev.IsError {
			res.PastTenseMessage = ahptypes.NewStringOrMarkdownPlain(t.finished + " failed")
			msg := firstLine(text)
			if msg == "" {
				msg = t.name + " failed"
			}
			raw, _ := json.Marshal(map[string]string{"message": msg})
			r := json.RawMessage(raw)
			res.Error = &r
		} else {
			res.PastTenseMessage = ahptypes.NewStringOrMarkdownPlain(t.finished)
		}
		res.Content = toolContent(t, res.Content)
		out = append(out, act(&ahptypes.ChatToolCallCompleteAction{TurnId: m.turnID, ToolCallId: ev.ID, Result: res, Meta: t.meta}))
		return append(out, m.toolFallback()...)
	case "usage":
		return m.reportUsage(ev)
	case "turn_end":
		switch ev.Stop {
		case "aborted":
			m.result = outcomeCancelled
		case "error":
			m.result = outcomeError
			if ev.Error != "" {
				m.errMsg = ev.Error
			}
		}
		m.endPart()
		return nil
	case "error":
		if ev.Message != "" {
			m.result = outcomeError
			m.errMsg = ev.Message
		}
		return nil
	}
	return nil
}

// finish closes the turn. Called on zot's `done`, or when the process dies.
func (m *turnMapper) finish() []ahptypes.StateAction {
	if m.finished {
		return nil
	}
	m.finished = true
	var out []ahptypes.StateAction
	// Tool calls that never reported a result would otherwise stay running.
	ids := make([]string, 0, len(m.tools))
	for id := range m.tools {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		t := m.tools[id]
		if t.started && !t.done {
			if t.finished == "" {
				_, t.finished = describeTool(t.name, nil, m.cwd)
			}
			res := ahptypes.ToolCallResult{Success: false, PastTenseMessage: ahptypes.NewStringOrMarkdownPlain(t.finished + " (interrupted)")}
			out = append(out, act(&ahptypes.ChatToolCallCompleteAction{TurnId: m.turnID, ToolCallId: id, Result: res}))
			t.done = true
		}
	}
	m.tools = nil
	m.hostActivity = ""
	// Nothing is happening once the turn is over.
	out = append(out, m.setActivity("")...)
	duration := time.Since(m.startedAt).Milliseconds()
	switch m.result {
	case outcomeCancelled:
		return append(out, act(&ahptypes.ChatTurnCancelledAction{TurnId: m.turnID, Duration: duration}))
	case outcomeError:
		msg := m.errMsg
		if msg == "" {
			msg = "The zot run failed"
		}
		return append(out, act(&ahptypes.ChatErrorAction{TurnId: m.turnID, Duration: duration, Part: ahptypes.ErrorResponsePart{
			Kind:  ahptypes.ResponsePartKindError,
			Error: ahptypes.ErrorInfo{ErrorType: "agentRunFailed", Message: msg},
		}}))
	}
	return append(out, act(&ahptypes.ChatTurnCompleteAction{TurnId: m.turnID, Duration: duration}))
}

// fail closes the turn with an error, whatever zot reported so far.
func (m *turnMapper) fail(msg string) []ahptypes.StateAction {
	m.result = outcomeError
	m.errMsg = msg
	return m.finish()
}

// ── Tool descriptions ───────────────────────────────────────────────────

func displayName(tool string) string {
	switch tool {
	case "read":
		return "Read"
	case "write":
		return "Write"
	case "edit":
		return "Edit"
	case "bash":
		return "Bash"
	case "glob":
		return "Glob"
	case "subagent":
		return "Subagent"
	case "web_search":
		return "Web Search"
	case "fetch_webpage":
		return "Fetch Webpage"
	case "skill":
		return "Skill"
	case "handoff":
		return "Handoff"
	}
	return statusText(tool)
}

// describeTool returns the running and finished descriptions of a call.
func describeTool(tool string, args json.RawMessage, cwd string) (string, string) {
	var a map[string]any
	_ = json.Unmarshal(args, &a)
	str := func(k string) string {
		if v, ok := a[k].(string); ok {
			return statusText(v)
		}
		return ""
	}
	rel := func(p string) string {
		if p == "" || cwd == "" || !filepath.IsAbs(p) {
			return p
		}
		if r, err := filepath.Rel(cwd, p); err == nil && !strings.HasPrefix(r, "..") {
			return r
		}
		return p
	}
	num := func(k string) string {
		if v, ok := a[k].(float64); ok {
			return fmt.Sprintf("%g", v)
		}
		return ""
	}
	switch tool {
	case "read":
		if p := rel(str("path")); p != "" {
			var detail []string
			if v := num("offset"); v != "" {
				detail = append(detail, "offset "+v)
			}
			if v := num("limit"); v != "" {
				detail = append(detail, "limit "+v)
			}
			if len(detail) > 0 {
				p += " (" + strings.Join(detail, ", ") + ")"
			}
			return "Reading " + p, "Read " + p
		}
	case "write":
		if p := rel(str("path")); p != "" {
			return "Writing " + p, "Wrote " + p
		}
	case "edit":
		if p := rel(str("path")); p != "" {
			return "Editing " + p, "Edited " + p
		}
	case "bash", "powershell":
		if c := firstLine(str("command")); c != "" {
			c = truncate(c, 80)
			return "Running `" + c + "`", "Ran `" + c + "`"
		}
	case "glob":
		if p := str("pattern"); p != "" {
			if dir := rel(str("path")); dir != "" {
				p += " in " + dir
			}
			return "Finding " + p, "Found " + p
		}
	case "subagent":
		if task := str("task"); task != "" {
			return "Delegating: " + task, "Delegated: " + task
		}
	case "web_search":
		if query := str("query"); query != "" {
			return "Searching web: " + query, "Searched web: " + query
		}
	case "fetch_webpage":
		if url := str("url"); url != "" {
			return "Fetching " + url, "Fetched " + url
		}
	case "skill":
		if name := str("name"); name != "" {
			return "Loading skill " + name, "Loaded skill " + name
		}
	case "handoff":
		return "Handing off context", "Handed off context"
	}
	tool = statusText(tool)
	if tool == "" {
		tool = "tool"
	}
	return "Running " + tool, "Ran " + tool
}

// Only concise, printable metadata goes into status; never edit/write bodies,
// handoff notes, raw JSON or full multi-line task prompts.
func statusText(s string) string {
	s = firstLine(s)
	s = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return ' '
		}
		return r
	}, s)
	return truncate(s, 120)
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// The ellipsis counts toward the byte cap; do not split UTF-8 runes.
	start := len(s) - (n - len("…"))
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return "…" + s[start:]
}
