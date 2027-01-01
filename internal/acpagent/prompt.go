package acpagent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/dariopb/perch/internal/ahphost"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/service"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type turn struct {
	id     string
	ctx    context.Context
	cancel context.CancelFunc

	// Protected by server.mu.
	permissionRevision uint64
	confirmations      map[permissionKey]confirmation
}

type permissionKey struct {
	toolID string
	result bool
}

type confirmation struct {
	generation uint64
	seq        int64
}

// A chat snapshot can skip the transition between a confirmation and a new
// approval for the same tool call. Use the ordered action to mark that boundary.
func (s *server) recordConfirmation(u service.Update) {
	e := u.Envelope
	if e == nil || e.RejectionReason != nil {
		return
	}
	var turnID string
	var key permissionKey
	switch action := e.Action.Value.(type) {
	case *ahptypes.ChatToolCallConfirmedAction:
		turnID, key = action.TurnId, permissionKey{toolID: action.ToolCallId}
	case *ahptypes.ChatToolCallResultConfirmedAction:
		turnID, key = action.TurnId, permissionKey{toolID: action.ToolCallId, result: true}
	default:
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.sessions {
		if t := a.turn; a.chat == e.Channel && t != nil && t.id == turnID {
			next := confirmation{u.Generation, e.ServerSeq}
			prior, ok := t.confirmations[key]
			if ok && (next.generation < prior.generation || next.generation == prior.generation && next.seq <= prior.seq) {
				return
			}
			if t.confirmations == nil {
				t.confirmations = make(map[permissionKey]confirmation)
			}
			t.confirmations[key] = next
			t.permissionRevision++
			return
		}
	}
}

type block struct {
	Type, Text, Data, MIMEType, URI, Name string
	Resource                              *struct{ URI, Text, Blob, MIMEType string }
}

func message(blocks []block, attachmentRoot string) (ahptypes.Message, error) {
	msg := ahptypes.Message{Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}}
	var text []string
	total := 0
	for _, b := range blocks {
		if b.Type == "text" {
			text = append(text, b.Text)
			continue
		}
		if len(msg.Attachments) >= 32 {
			return msg, invalid("Too many attachments")
		}
		var a ahptypes.MessageAttachment
		mime, data, label := b.MIMEType, b.Data, b.Name
		switch b.Type {
		case "resource_link":
			u, err := url.Parse(b.URI)
			filename, pathErr := ahphost.FileURIToPath(b.URI)
			if err != nil || u.Scheme != "file" || u.Host != "" || pathErr != nil {
				return msg, invalid("Only local file links are supported")
			}
			if label == "" {
				label = path.Base(u.Path)
			}
			embedded, err := clientAttachment(attachmentRoot, filename, label, (16<<20)-total)
			if err != nil {
				return msg, err
			}
			if embedded != nil {
				total += len(embedded.Data)
				a.Value = embedded
				break
			}
			a.Value = &ahptypes.MessageResourceAttachment{Type: ahptypes.MessageAttachmentKindResource, Label: label, Uri: b.URI}
		case "resource", "image":
			if b.Type == "resource" {
				if b.Resource == nil {
					return msg, invalid("Missing embedded resource")
				}
				mime, data, label = b.Resource.MIMEType, b.Resource.Blob, path.Base(b.Resource.URI)
				if data == "" {
					data = base64.StdEncoding.EncodeToString([]byte(b.Resource.Text))
					if mime == "" {
						mime = "text/plain"
					}
				}
			} else if !strings.HasPrefix(mime, "image/") {
				return msg, invalid("Image must include an image MIME type")
			}
			total += len(data)
			if total > 16<<20 || mime == "" {
				return msg, invalid("Attachment size, count, or media type is not supported")
			}
			if _, err := base64.StdEncoding.DecodeString(data); err != nil {
				return msg, invalid("Invalid attachment encoding")
			}
			if label == "" {
				label = "attachment"
			}
			a.Value = &ahptypes.MessageEmbeddedResourceAttachment{Type: ahptypes.MessageAttachmentKindEmbeddedResource, Data: data, ContentType: mime, Label: label}
		default:
			return msg, invalid("Unsupported prompt content type")
		}
		msg.Attachments = append(msg.Attachments, a)
	}
	msg.Text = strings.Join(text, "\n")
	if strings.TrimSpace(msg.Text) == "" && len(msg.Attachments) == 0 {
		return msg, invalid("Prompt is empty")
	}
	return msg, nil
}

// turnMCP is an opt-in ACP extension. An explicit empty list removes the
// prior catalog; absence keeps the session's current MCP connections.
type turnMCP struct {
	MCPServers []mcpServer
}

func (s *server) startPrompt(p packet) {
	var in struct {
		SessionID string
		Prompt    []block
		Meta      struct {
			Tools *turnMCP `json:"perch.dev/turn-mcp"`
		} `json:"_meta"`
	}
	if !s.initialized || json.Unmarshal(p.Params, &in) != nil {
		s.reply(p.ID, nil, invalid("Invalid prompt"))
		return
	}
	if in.Meta.Tools != nil && in.Meta.Tools.MCPServers == nil {
		s.reply(p.ID, nil, invalid("Turn MCP configuration must contain a server list"))
		return
	}
	instructions := len(in.Prompt) > 0 && in.Prompt[0].Type == "text" && strings.HasPrefix(in.Prompt[0].Text, "<system_instructions>\n")
	msg, err := message(in.Prompt, s.clientAttachmentRoot)
	if err != nil {
		s.reply(p.ID, nil, err)
		return
	}
	s.mu.Lock()
	a := s.sessions[in.SessionID]
	if a == nil || a.probe || a.turn != nil {
		s.mu.Unlock()
		s.reply(p.ID, nil, invalid("Session must be an open and idle chat, not a model probe"))
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	t := &turn{id: model.NewID(), ctx: ctx, cancel: cancel}
	a.turn = t
	s.mu.Unlock()
	s.trace("session/prompt", a.id, object{"instructionBlock": instructions, "mcpSnapshot": in.Meta.Tools != nil})
	go func() {
		result, err := s.prompt(a, t, msg, in.Meta.Tools)
		cancel()
		s.mu.Lock()
		a.turn = nil
		s.mu.Unlock()
		s.reply(p.ID, result, err)
	}()
}

func (s *server) prompt(a *session, t *turn, msg ahptypes.Message, config *turnMCP) (object, error) {
	ctx := s.ctx
	if t.ctx.Err() != nil {
		return object{"stopReason": "cancelled"}, nil
	}
	refresh, cancel := context.WithTimeout(t.ctx, 20*time.Second)
	err := s.refreshTools(refresh, a, config)
	cancel()
	if t.ctx.Err() != nil {
		return object{"stopReason": "cancelled"}, nil
	}
	if err != nil {
		return nil, err
	}
	before, err := s.backend.Chat(ctx, hostID, a.chat)
	if err != nil {
		return nil, err
	}
	if before.ActiveTurn != nil {
		return nil, errors.New("Perch chat is already active")
	}
	if t.ctx.Err() != nil {
		return object{"stopReason": "cancelled"}, nil
	}
	err = s.dispatch(ctx, a.chat, &ahptypes.ChatTurnStartedAction{Type: ahptypes.ActionTypeChatTurnStarted,
		TurnId: t.id, StartedAt: time.Now().UTC().Format(time.RFC3339Nano), Message: msg})
	if err != nil {
		return nil, err
	}
	started := time.Now()
	var cancelled time.Time
	found := false
	shown := &renderState{}
	defer shown.close()
	for {
		s.mu.Lock()
		revision := t.permissionRevision
		s.mu.Unlock()
		chat, err := s.backend.Chat(ctx, hostID, a.chat)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		if revision != t.permissionRevision {
			// Read the snapshot again if a confirmation raced the read.
			s.mu.Unlock()
			continue
		}
		confirmed := maps.Clone(t.confirmations)
		s.mu.Unlock()
		for i := len(chat.Turns) - 1; i >= 0; i-- {
			done := chat.Turns[i]
			if done.Id != t.id {
				continue
			}
			if err := s.render(a, nil, done.ResponseParts, nil, shown); err != nil {
				return nil, err
			}
			usageCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			st, err := s.backend.Session(usageCtx, hostID, a.uri)
			cancel()
			if err == nil {
				s.emitSessionUsage(a, st)
			}
			result := object{"stopReason": "end_turn"}
			if usage := promptUsage(done.Usage); usage != nil {
				result["usage"] = usage
			}
			switch done.State {
			case ahptypes.TurnStateCancelled:
				result["stopReason"] = "cancelled"
			case ahptypes.TurnStateError:
				return nil, errors.New("Perch backend failed the turn")
			}
			return result, nil
		}
		if active := chat.ActiveTurn; active != nil && active.Id == t.id {
			found = true
			_ = s.render(a, t, active.ResponseParts, confirmed, shown)
			if t.ctx.Err() != nil && cancelled.IsZero() {
				cancelled = time.Now()
				err := s.dispatch(ctx, a.chat, &ahptypes.ChatTurnCancelledAction{Type: ahptypes.ActionTypeChatTurnCancelled, TurnId: t.id})
				if err != nil {
					return nil, err
				}
			}
		}
		if !found && time.Since(started) > 4*time.Second || !cancelled.IsZero() && time.Since(cancelled) > 12*time.Second {
			return nil, errors.New("Perch did not confirm turn admission or cancellation")
		}
		if err := wait(ctx, s.changed); err != nil {
			return nil, err
		}
	}
}

func (s *server) chunk(id, kind, text string) {
	s.update(id, object{"sessionUpdate": kind, "content": object{"type": "text", "text": text}})
}

func (s *server) replayMessage(id string, msg ahptypes.Message) {
	if msg.Text != "" {
		s.chunk(id, "user_message_chunk", msg.Text)
	}
	for _, attachment := range msg.Attachments {
		var content object
		switch a := attachment.Value.(type) {
		case *ahptypes.MessageEmbeddedResourceAttachment:
			if strings.HasPrefix(a.ContentType, "image/") {
				content = object{"type": "image", "data": a.Data, "mimeType": a.ContentType}
			} else {
				link := url.URL{Scheme: "perch", Path: "/" + a.Label}
				content = object{"type": "resource", "resource": object{"uri": link.String(), "blob": a.Data, "mimeType": a.ContentType}}
			}
		case *ahptypes.MessageResourceAttachment:
			content = object{"type": "resource_link", "uri": a.Uri, "name": a.Label}
		}
		if content != nil {
			s.update(id, object{"sessionUpdate": "user_message_chunk", "content": content})
		}
	}
}

type renderState struct {
	text        map[string]string
	tool        map[string]string
	permissions map[permissionKey]pendingPermission
}

type pendingPermission struct {
	after  confirmation
	cancel context.CancelFunc
}

func (r *renderState) close() {
	for _, p := range r.permissions {
		p.cancel()
	}
}

func (s *server) render(a *session, t *turn, parts []ahptypes.ResponsePart, confirmed map[permissionKey]confirmation, r *renderState) (turnErr error) {
	if r.text == nil {
		r.text, r.tool, r.permissions = map[string]string{}, map[string]string{}, map[permissionKey]pendingPermission{}
	}
	text := func(id, kind, content string) {
		prior := r.text[id]
		if content != prior && strings.HasPrefix(content, prior) {
			s.chunk(a.id, kind, strings.TrimPrefix(content, prior))
			r.text[id] = content
		}
	}
	pending := map[permissionKey]bool{}
	request := func(key permissionKey, call, permission object, choices []ahptypes.ConfirmationOption) {
		if t == nil {
			return
		}
		pending[key] = true
		after := confirmed[key]
		if prior, ok := r.permissions[key]; ok {
			if prior.after == after {
				return
			}
			prior.cancel()
		}
		s.emitTool(a, r, call)
		ctx, cancel := context.WithCancel(t.ctx)
		r.permissions[key] = pendingPermission{after: after, cancel: cancel}
		go s.requestPermission(ctx, a, t, key, after, permission, choices)
	}
	for _, part := range parts {
		switch v := part.Value.(type) {
		case *ahptypes.MarkdownResponsePart:
			text(v.Id, "agent_message_chunk", v.Content)
		case *ahptypes.ReasoningResponsePart:
			text(v.Id, "agent_thought_chunk", v.Content)
		case *ahptypes.ErrorResponsePart:
			turnErr = errors.New(v.Error.Message)
		case *ahptypes.ToolCallResponsePart:
			var call object
			switch tool := v.ToolCall.Value.(type) {
			case *ahptypes.ToolCallStreamingState:
				call = toolUpdate(tool.ToolCallId, tool.DisplayName, "pending", nil, nil)
			case *ahptypes.ToolCallPendingConfirmationState:
				call = toolUpdate(tool.ToolCallId, tool.DisplayName, "pending", tool.ToolInput, nil)
				request(permissionKey{toolID: tool.ToolCallId}, call, approvalToolCall(call, tool), tool.Options)
			case *ahptypes.ToolCallRunningState:
				call = toolUpdate(tool.ToolCallId, tool.DisplayName, "in_progress", tool.ToolInput, tool.Content)
			case *ahptypes.ToolCallPendingResultConfirmationState:
				call = toolUpdate(tool.ToolCallId, tool.DisplayName, "in_progress", tool.ToolInput, tool.Content)
				request(permissionKey{toolID: tool.ToolCallId, result: true}, call, call, nil)
			case *ahptypes.ToolCallCompletedState:
				status := "failed"
				if tool.Success {
					status = "completed"
				}
				call = toolUpdate(tool.ToolCallId, tool.DisplayName, status, tool.ToolInput, tool.Content)
			case *ahptypes.ToolCallCancelledState:
				call = toolUpdate(tool.ToolCallId, tool.DisplayName, "failed", nil, nil)
			}
			if call != nil {
				s.emitTool(a, r, call)
			}
		}
	}
	for id, p := range r.permissions {
		if !pending[id] {
			p.cancel()
			delete(r.permissions, id)
		}
	}
	return turnErr
}

func approvalToolCall(call object, tool *ahptypes.ToolCallPendingConfirmationState) object {
	var kind string
	_ = json.Unmarshal(tool.Meta[ahphost.ToolPermissionKindMetaKey], &kind)
	if kind != "fetch" && kind != "execute" {
		return call
	}
	approval := maps.Clone(call)
	approval["kind"] = kind
	if tool.ConfirmationTitle != nil {
		if label := strings.TrimSpace(tool.ConfirmationTitle.AsText()); label != "" {
			approval["content"] = []object{{"type": "content", "content": object{"type": "text", "text": label}}}
		}
	}
	return approval
}

func toolUpdate(id, title, status string, input *ahptypes.ToolInput, result []ahptypes.ToolResultContent) object {
	call := object{"toolCallId": id, "title": title, "kind": "other", "status": status}
	if input != nil && input.Inline != nil {
		if json.Valid([]byte(*input.Inline)) {
			call["rawInput"] = json.RawMessage(*input.Inline)
		} else {
			call["rawInput"] = *input.Inline
		}
	}
	var content []object
	for _, v := range result {
		if text, ok := v.Value.(*ahptypes.ToolResultTextContent); ok {
			content = append(content, object{"type": "content", "content": object{"type": "text", "text": text.Text}})
		}
	}
	if len(content) != 0 {
		call["content"] = content
	}
	return call
}

func (s *server) emitTool(a *session, r *renderState, call object) {
	id := call["toolCallId"].(string)
	encoded, _ := json.Marshal(call)
	prior := r.tool[id]
	if prior == string(encoded) {
		return
	}
	r.tool[id] = string(encoded)
	update := object{}
	for k, v := range call {
		update[k] = v
	}
	update["sessionUpdate"] = "tool_call"
	if prior != "" {
		update["sessionUpdate"] = "tool_call_update"
	}
	s.update(a.id, update)
}

func (s *server) requestPermission(ctx context.Context, a *session, t *turn, key permissionKey, after confirmation, call object, choices []ahptypes.ConfirmationOption) {
	options := []object{}
	allowed := map[string]bool{}
	if len(choices) == 0 {
		options = []object{{"optionId": "approve", "name": "Allow once", "kind": "allow_once"}, {"optionId": "deny", "name": "Reject", "kind": "reject_once"}}
		allowed["approve"] = true
	}
	for _, choice := range choices {
		approve := choice.Kind == ahptypes.ConfirmationOptionKindApprove
		kind := "reject_once"
		if approve {
			kind = "allow_once"
		}
		options = append(options, object{"optionId": choice.Id, "name": choice.Label, "kind": kind})
		allowed[choice.Id] = approve
	}
	id := `"permission-` + model.NewID() + `"`
	answer := make(chan packet, 1)
	s.mu.Lock()
	s.replies[id] = answer
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.replies, id)
		s.mu.Unlock()
	}()
	if ctx.Err() != nil {
		return
	}
	s.write(object{"jsonrpc": "2.0", "id": json.RawMessage(id), "method": "session/request_permission", "params": object{"sessionId": a.id, "toolCall": call, "options": options}})
	var selected string
	select {
	case <-ctx.Done():
		return
	case p := <-answer:
		var r struct {
			Outcome struct{ Outcome, OptionID string }
		}
		if p.Error == nil && json.Unmarshal(p.Result, &r) == nil && r.Outcome.Outcome == "selected" {
			selected = r.Outcome.OptionID
		}
	}
	approve, known := allowed[selected]
	action := object{"type": "chat/toolCallConfirmed", "turnId": t.id, "toolCallId": key.toolID, "approved": approve}
	if key.result {
		action["type"] = "chat/toolCallResultConfirmed"
	} else if known && len(choices) > 0 {
		action["selectedOptionId"] = selected
	}
	s.mu.Lock()
	current := t.confirmations[key]
	s.mu.Unlock()
	if ctx.Err() == nil && current == after {
		_ = s.dispatch(ctx, a.chat, action)
	}
}
