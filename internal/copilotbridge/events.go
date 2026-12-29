package copilotbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/dariopb/perch/internal/agentusage"
	"github.com/dariopb/perch/internal/ahphost"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type configOption struct {
	Type         string          `json:"type"`
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Category     string          `json:"category"`
	CurrentValue json.RawMessage `json:"currentValue"`
	Options      []struct {
		Value string `json:"value"`
		Name  string `json:"name"`
	} `json:"options"`
}
type sessionResult struct {
	SessionID string `json:"sessionId"`
	Models    *struct {
		CurrentModelID  string `json:"currentModelId"`
		AvailableModels []struct {
			ModelID string `json:"modelId"`
			Name    string `json:"name"`
		} `json:"availableModels"`
	} `json:"models"`
	ConfigOptions []configOption `json:"configOptions"`
}
type update struct {
	SessionUpdate  string          `json:"sessionUpdate"`
	Content        historyContent  `json:"content"`
	ToolCallID     string          `json:"toolCallId"`
	Title          string          `json:"title"`
	Status         string          `json:"status"`
	RawInput       json.RawMessage `json:"rawInput"`
	RawOutput      json.RawMessage `json:"rawOutput"`
	ConfigOptions  []configOption  `json:"configOptions"`
	CurrentModelID string          `json:"currentModelId"`
}

func (b *Bridge) handle(s *session, ctx context.Context, method string, raw json.RawMessage) (any, error) {
	switch method {
	case "github.com/copilot/sessionEvent":
		return nil, b.usageEvent(s, raw)
	case "session/update":
		var p struct {
			SessionID string          `json:"sessionId"`
			Update    json.RawMessage `json:"update"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		// Content means a block for text updates but an array for tool updates.
		var u update
		var values map[string]json.RawMessage
		if err := json.Unmarshal(p.Update, &values); err != nil {
			return nil, err
		}
		var content []json.RawMessage
		if v := values["content"]; len(v) > 0 && v[0] == '[' {
			if err := json.Unmarshal(v, &content); err != nil {
				return nil, err
			}
			delete(values, "content")
			data, _ := json.Marshal(values)
			if err := json.Unmarshal(data, &u); err != nil {
				return nil, err
			}
		} else {
			if err := json.Unmarshal(p.Update, &u); err != nil {
				return nil, err
			}
		}
		b.host.Do(func() {
			if s.disposed || b.closing || (s.record.SessionID != "" && p.SessionID != s.record.SessionID) {
				return
			}
			b.update(s, u, content)
		})
		return nil, nil
	case "session/request_permission":
		return b.permission(s, ctx, raw)
	default:
		return nil, fmt.Errorf("unsupported client request")
	}
}
func (b *Bridge) update(s *session, u update, content []json.RawMessage) {
	switch u.SessionUpdate {
	case "config_option_update":
		b.catalog(s, sessionResult{ConfigOptions: u.ConfigOptions})
	case "current_model_update":
		if s.model != u.CurrentModelID {
			s.reasoning = nil
			s.contextUsage = nil
		}
		s.model = u.CurrentModelID
		b.catalog(s, sessionResult{})
	case "session_info_update":
		if u.Title != "" {
			s.record.Title = u.Title
			b.host.DispatchLocked(s.uri, action("session/titleChanged", map[string]any{"title": u.Title}))
			_ = b.saveRecord(s.record)
		}
	case "user_message_chunk":
		if !s.loading {
			return
		}
		if s.historyUser && s.history.ActiveTurn != nil {
			b.appendHistoryContent(s, u.Content)
			return
		}
		if s.turn != "" {
			b.finish(s, "", false)
		}
		s.historyUser = true
		s.historySeq++
		s.turn = fmt.Sprintf("history-%d", s.historySeq)
		s.started = time.Now()
		s.tools = map[string]*tool{}
		b.emit(s, "chat/turnStarted", map[string]any{"turnId": s.turn, "startedAt": s.record.CreatedAt, "message": map[string]any{"text": "", "origin": map[string]any{"kind": "user"}}})
		b.appendHistoryContent(s, u.Content)
	case "agent_message_chunk", "agent_thought_chunk":
		s.historyUser = false
		if s.turn == "" || (!s.loading && b.host.ChatLocked(s.chat).ActiveTurn == nil) || u.Content.Type != "text" || u.Content.Text == "" {
			return
		}
		kind := "markdown"
		if u.SessionUpdate == "agent_thought_chunk" {
			kind = "reasoning"
		}
		if s.part == "" || s.kind != kind {
			s.partSeq++
			s.part = fmt.Sprintf("%s:p%d", s.turn, s.partSeq)
			s.kind = kind
			b.emit(s, "chat/responsePart", map[string]any{"turnId": s.turn, "part": map[string]any{"kind": kind, "id": s.part, "content": u.Content.Text}})
		} else {
			typ := "chat/delta"
			if kind == "reasoning" {
				typ = "chat/reasoning"
			}
			b.emit(s, typ, map[string]any{"turnId": s.turn, "partId": s.part, "content": u.Content.Text})
		}
	case "tool_call", "tool_call_update":
		s.historyUser = false
		if s.turn == "" || (!s.loading && b.host.ChatLocked(s.chat).ActiveTurn == nil) || u.ToolCallID == "" {
			return
		}
		t := b.startTool(s, u.ToolCallID, u.Title)
		if t == nil || t.done {
			return
		}
		if u.Title != "" {
			t.title = u.Title
		}
		if len(u.RawInput) > 0 {
			t.input = string(u.RawInput)
		}
		if !t.ready && (u.Status == "in_progress" || u.Status == "completed" || u.Status == "failed") {
			t.ready = true
			b.emit(s, "chat/toolCallReady", map[string]any{"turnId": s.turn, "toolCallId": u.ToolCallID, "invocationMessage": t.title, "toolInput": t.input, "confirmed": "not-needed"})
		}
		var outputs []any
		for _, block := range content {
			var v struct {
				Type    string `json:"type"`
				Content struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				Path    string  `json:"path"`
				OldText *string `json:"oldText"`
				NewText string  `json:"newText"`
			}
			if json.Unmarshal(block, &v) != nil {
				continue
			}
			if v.Type == "content" && v.Content.Type == "text" {
				outputs = append(outputs, map[string]any{"type": "text", "text": v.Content.Text})
			}
			if v.Type == "diff" {
				text := "File: " + v.Path + "\n"
				if v.OldText != nil {
					text += "Before:\n" + *v.OldText + "\n"
				}
				text += "After:\n" + v.NewText
				outputs = append(outputs, map[string]any{"type": "text", "text": text})
			}
		}
		if len(outputs) == 0 && len(u.RawOutput) > 0 && string(u.RawOutput) != "null" {
			outputs = append(outputs, map[string]any{"type": "text", "text": string(u.RawOutput)})
		}
		if len(outputs) > 0 {
			t.content = outputs
		}
		if u.Status == "in_progress" && len(outputs) > 0 && s.permissions[u.ToolCallID] == nil {
			b.emit(s, "chat/toolCallContentChanged", map[string]any{"turnId": s.turn, "toolCallId": u.ToolCallID, "content": outputs})
		}
		if u.Status == "completed" || u.Status == "failed" {
			t.done = true
			b.emit(s, "chat/toolCallComplete", map[string]any{"turnId": s.turn, "toolCallId": u.ToolCallID, "result": map[string]any{"success": u.Status == "completed", "pastTenseMessage": t.title, "content": t.content}})
		}
	}
	if !s.loading {
		b.publish(s)
	}
}
func (b *Bridge) startTool(s *session, id, title string) *tool {
	t := s.tools[id]
	if t != nil {
		return t
	}
	if len(s.tools) >= 256 {
		return nil
	}
	if title == "" {
		title = "Copilot tool"
	}
	t = &tool{title: title}
	s.tools[id] = t
	s.part = ""
	b.emit(s, "chat/toolCallStart", map[string]any{"turnId": s.turn, "toolCallId": id, "toolName": "copilot", "displayName": title})
	return t
}
func (b *Bridge) permission(s *session, ctx context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			ToolCallID string          `json:"toolCallId"`
			Title      string          `json:"title"`
			Kind       string          `json:"kind"`
			RawInput   json.RawMessage `json:"rawInput"`
		} `json:"toolCall"`
		Options []struct {
			OptionID string `json:"optionId"`
			Name     string `json:"name"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	pending := &permission{options: map[string]string{}, reply: make(chan string, 1)}
	accepted := false
	b.host.Do(func() {
		if s.disposed || b.closing || s.loading || s.turn == "" || p.ToolCall.ToolCallID == "" || p.SessionID != s.record.SessionID || s.permissions[p.ToolCall.ToolCallID] != nil {
			return
		}
		chat := b.host.ChatLocked(s.chat)
		if chat.ActiveTurn == nil {
			return
		}
		t := b.startTool(s, p.ToolCall.ToolCallID, p.ToolCall.Title)
		if t == nil || t.done {
			return
		}
		options := []any{}
		for _, o := range p.Options {
			if o.OptionID == "" {
				continue
			}
			kind := "deny"
			if o.Kind == "allow_once" || o.Kind == "allow_always" {
				kind = "approve"
			} else if o.Kind != "reject_once" && o.Kind != "reject_always" {
				continue
			}
			pending.options[o.OptionID] = o.Kind
			options = append(options, map[string]any{"id": o.OptionID, "label": o.Name, "kind": kind})
		}
		if len(options) == 0 {
			return
		}
		s.permissions[p.ToolCall.ToolCallID] = pending
		if len(p.ToolCall.RawInput) > 0 {
			t.input = string(p.ToolCall.RawInput)
		}
		accepted = true
		t.ready = true
		ready := map[string]any{"turnId": s.turn, "toolCallId": p.ToolCall.ToolCallID, "invocationMessage": t.title, "toolInput": t.input, "options": options}
		var label string
		switch p.ToolCall.Kind {
		case "fetch":
			label = "Allow network access?"
		case "execute":
			label = "Allow shell execution?"
		}
		if label != "" {
			ready["confirmationTitle"] = label
			ready["_meta"] = map[string]string{ahphost.ToolPermissionKindMetaKey: p.ToolCall.Kind}
		}
		b.emit(s, "chat/toolCallReady", ready)
		b.publish(s)
	})
	selected := ""
	if accepted {
		select {
		case selected = <-pending.reply:
		case <-ctx.Done():
		case <-s.ctx.Done():
		}
	}
	b.host.Do(func() {
		if s.permissions[p.ToolCall.ToolCallID] == pending {
			delete(s.permissions, p.ToolCall.ToolCallID)
		}
	})
	if selected == "" {
		return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}, nil
	}
	return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": selected}}, nil
}
func (b *Bridge) catalog(s *session, r sessionResult) {
	previousModel, previousTier := s.model, s.contextTier
	models := []ahptypes.SessionModelInfo{}
	if r.Models != nil {
		s.model = r.Models.CurrentModelID
		for _, m := range r.Models.AvailableModels {
			models = append(models, ahptypes.SessionModelInfo{Id: m.ModelID, Provider: Provider, Name: m.Name})
		}
	}
	if r.ConfigOptions != nil {
		s.modelConfigID = ""
		s.reasoning = nil
		s.permissionPolicy = nil
		s.contextTier = ""
		for _, o := range r.ConfigOptions {
			if o.ID == "contextTier" {
				_ = json.Unmarshal(o.CurrentValue, &s.contextTier)
			}
			if o.Type == "select" && o.ID == "allow_all" {
				copy := o
				s.permissionPolicy = &copy
			}
			if o.Type == "select" && (o.ID == "reasoning_effort" || o.Category == "thought_level") {
				copy := o
				s.reasoning = &copy
			}
			if o.Category == "model" || o.ID == "model" {
				if o.Type == "select" && len(o.Options) > 0 {
					s.modelConfigID = o.ID
				}
				_ = json.Unmarshal(o.CurrentValue, &s.model)
				for _, m := range o.Options {
					if m.Value != "" {
						models = append(models, ahptypes.SessionModelInfo{Id: m.Value, Provider: Provider, Name: m.Name})
					}
				}
			}
		}
	}
	if len(models) > 0 {
		s.models = models
	}
	if previousModel != "" && previousModel != s.model || previousTier != "" && previousTier != s.contextTier {
		s.contextUsage = nil
	}
	if s.model != "" {
		ch := b.host.ChatLocked(s.chat)
		if ch.Draft == nil {
			b.host.DispatchLocked(s.chat, action("chat/draftChanged", map[string]any{"draft": map[string]any{"text": "", "origin": map[string]any{"kind": "user"}, "model": map[string]any{"id": s.model}}}))
		}
	}
	root := b.host.RootLocked()
	agents := append([]ahptypes.AgentInfo(nil), root.Agents...)
	for i := range agents {
		if agents[i].Provider == Provider {
			all := []ahptypes.SessionModelInfo{}
			seen := map[string]bool{}
			for _, owner := range b.sessions {
				for _, m := range owner.models {
					if !seen[m.Id] {
						all = append(all, m)
						seen[m.Id] = true
					}
				}
			}
			sort.Slice(all, func(i, j int) bool { return all[i].Id < all[j].Id })
			agents[i].Models = all
		}
	}
	b.host.DispatchLocked("ahp-root://", action("root/agentsChanged", map[string]any{"agents": agents}))
	b.publishMetadata(s)
}

func (b *Bridge) publishMetadata(s *session) {
	// Only safe, display-ready metadata; never ACP authMethods or credentials.
	value, schema, known := reasoningState(s)
	meta := map[string]any{"copilot.acp": true, "copilot.model": s.model}
	if s.contextUsage != nil {
		meta["copilot.context"] = s.contextUsage
		meta[agentusage.ContextKey] = agentusage.ContextUsage{
			UsedTokens: s.contextUsage.UsedTokens, MaxTokens: s.contextUsage.MaxTokens,
			Scope: agentusage.RootConversation, Measurement: agentusage.CurrentContext, Model: s.model,
		}
	}
	if known {
		meta["copilot.reasoning"] = map[string]any{"value": value, "schema": schema}
	}
	if value, schema, known := selectState(s.permissionPolicy); known {
		meta["copilot.permissions"] = map[string]any{"value": value, "schema": schema}
	}
	b.host.DispatchLocked(s.uri, action("session/metaChanged", map[string]any{"_meta": meta}))
}

func reasoningState(s *session) (string, *ahptypes.ConfigPropertySchema, bool) {
	return selectState(s.reasoning)
}

func selectState(option *configOption) (string, *ahptypes.ConfigPropertySchema, bool) {
	if option == nil {
		return "", nil, false
	}
	var value string
	if json.Unmarshal(option.CurrentValue, &value) != nil {
		return "", nil, false
	}
	schema := &ahptypes.ConfigPropertySchema{Type: "string", Title: option.Name}
	for _, option := range option.Options {
		raw, _ := json.Marshal(option.Value)
		schema.Enum = append(schema.Enum, raw)
		schema.EnumLabels = append(schema.EnumLabels, option.Name)
	}
	return value, schema, true
}
