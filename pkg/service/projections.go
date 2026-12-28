package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strings"
	"unicode/utf16"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func detached[T any](v T) T {
	raw, _ := json.Marshal(v)
	var out T
	_ = json.Unmarshal(raw, &out)
	return out
}

// publicProjection is the confidential boundary, not merely a JSON clone.
// Build a separate, sanitized typed tree BEFORE invoking SDK marshal methods:
// those methods intentionally round-trip Extra and unknown union variants.
// Keep SDK types in the public model so existing consumers retain their API.
func publicProjection[T any](v T) T {
	return detached(publicValue(reflect.ValueOf(v)).Interface().(T))
}

func publicToolField(name string) bool {
	switch name {
	case "ToolCallId", "ToolName", "DisplayName", "Intention", "Contributor",
		"Status", "PartialInput", "InvocationMessage", "ToolInput",
		"ConfirmationTitle", "RiskAssessment", "Edits", "Editable", "Options",
		"Confirmed", "SelectedOption", "Content", "Success", "PastTenseMessage",
		"StructuredContent", "Error", "Reason", "ReasonMessage", "UserSuggestion":
		return true
	}
	return false
}

func toolVariant(t reflect.Type) bool {
	switch t.Name() {
	case "ToolCallStreamingState", "ToolCallPendingConfirmationState",
		"ToolCallRunningState", "ToolCallAuthRequiredState",
		"ToolCallPendingResultConfirmationState", "ToolCallCompletedState",
		"ToolCallCancelledState":
		return t.PkgPath() == reflect.TypeOf(ahptypes.ToolCallState{}).PkgPath()
	}
	return false
}

// publicValue recursively copies the typed SDK tree. Extension members and
// protocol metadata are never public, including on nested attachments, content
// references, queued/steering messages and result blocks. Unknown variants keep
// only their discriminator, never their opaque wire payload.
func publicValue(v reflect.Value) reflect.Value {
	t := v.Type()
	out := reflect.New(t).Elem()
	if t == reflect.TypeOf(json.RawMessage{}) {
		if v.IsNil() {
			return out
		}
		var data any
		decoder := json.NewDecoder(bytes.NewReader(v.Bytes()))
		decoder.UseNumber() // Public structured results must not lose integer precision.
		if decoder.Decode(&data) == nil {
			raw, err := json.Marshal(publicJSON(data))
			if err == nil {
				out.SetBytes(raw)
			}
		}
		return out
	}
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			out.Set(reflect.New(t.Elem()))
			out.Elem().Set(publicValue(v.Elem()))
		}
	case reflect.Interface:
		if !v.IsNil() {
			out.Set(publicValue(v.Elem()))
		}
	case reflect.Struct:
		unknown := t.PkgPath() == reflect.TypeOf(ahptypes.ToolCallState{}).PkgPath() && strings.HasSuffix(t.Name(), "Unknown")
		for i := 0; i < v.NumField(); i++ {
			f := t.Field(i)
			if !out.Field(i).CanSet() || f.PkgPath != "" {
				continue
			}
			switch f.Name {
			case "Extra", "Meta", "ResultMetadata", "Auth", "OAuthClient", "ClientSecret":
				continue
			}
			if toolVariant(t) && !publicToolField(f.Name) {
				continue
			}
			if unknown && f.Name == "Raw" {
				var wire map[string]json.RawMessage
				_ = json.Unmarshal(v.Field(i).Bytes(), &wire)
				disc := map[string]json.RawMessage{}
				// MCP image blocks are not a generated AHP v1.1 variant. Admit
				// only bounded inline raster data, never URLs or unknown fields.
				if t.Name() == "ToolResultContentUnknown" {
					var kind, mimeType, data string
					_ = json.Unmarshal(wire["type"], &kind)
					_ = json.Unmarshal(wire["mimeType"], &mimeType)
					_ = json.Unmarshal(wire["data"], &data)
					if kind == "image" && (mimeType == "image/png" || mimeType == "image/jpeg" || mimeType == "image/gif" || mimeType == "image/webp") && len(data) <= base64.StdEncoding.EncodedLen(maxToolContentBytes) {
						if _, err := base64.StdEncoding.DecodeString(data); err == nil {
							disc["data"], _ = json.Marshal(data)
							disc["mimeType"], _ = json.Marshal(mimeType)
						}
					}
				}
				for _, key := range []string{"kind", "status", "type"} {
					var value string
					if json.Unmarshal(wire[key], &value) == nil {
						disc[key], _ = json.Marshal(value)
					}
				}
				raw, _ := json.Marshal(disc)
				out.Field(i).SetBytes(raw)
				continue
			}
			out.Field(i).Set(publicValue(v.Field(i)))
		}
	case reflect.Slice:
		if !v.IsNil() {
			out.Set(reflect.MakeSlice(t, v.Len(), v.Len()))
			for i := 0; i < v.Len(); i++ {
				out.Index(i).Set(publicValue(v.Index(i)))
			}
		}
	case reflect.Map:
		if !v.IsNil() {
			out.Set(reflect.MakeMapWithSize(t, v.Len()))
			iter := v.MapRange()
			for iter.Next() {
				if iter.Key().Kind() == reflect.String && privateJSONKey(iter.Key().String()) {
					continue
				}
				out.SetMapIndex(iter.Key(), publicValue(iter.Value()))
			}
		}
	default:
		out.Set(v)
	}
	return out
}

func privateJSONKey(key string) bool {
	switch key {
	case "_meta", "resultMetadata", "oauthClient", "clientSecret":
		return true
	}
	return false
}

// Raw JSON is allowed only in declared public fields (e.g. structured results),
// never Extra. Remove reserved protocol-private members inside those fields too.
func publicJSON(v any) any {
	switch data := v.(type) {
	case map[string]any:
		for key, value := range data {
			if privateJSONKey(key) {
				delete(data, key)
			} else {
				data[key] = publicJSON(value)
			}
		}
	case []any:
		for i, value := range data {
			data[i] = publicJSON(value)
		}
	}
	return v
}

func catalogProjection(id string, list []ahptypes.SessionSummary) model.Catalog {
	c := model.Catalog{HostID: id, Sessions: []model.SessionSummary{}}
	for _, v := range list {
		uri := string(v.Resource)
		if _, err := model.URI(model.Handle(uri), "ahp-session"); err != nil {
			continue
		}
		p := model.SessionSummary{Provider: v.Provider, Handle: model.Handle(uri), URI: uri, Title: v.Title, Status: v.Status, ModifiedAt: v.ModifiedAt}
		if len(v.WorkingDirectories) > 0 {
			p.WorkingDirectory = string(v.WorkingDirectories[0])
		}
		c.Sessions = append(c.Sessions, p)
	}
	return c
}
func sessionProjection(id, uri string, v *ahptypes.SessionState, rev uint64, catalogs ...map[string][]model.SessionModelInfo) model.Session {
	var catalog map[string][]model.SessionModelInfo
	if len(catalogs) > 0 {
		catalog = catalogs[0]
	}
	p := model.Session{Provider: v.Provider, HostID: id, URI: uri, Handle: model.Handle(uri), Title: v.Title, Status: v.Status, Lifecycle: v.Lifecycle, Config: v.Config, ModelState: runningModelState(v, catalog), Revision: rev, Chats: []model.ChatSummary{}}
	p.Changesets = v.Changesets
	p.ContextUsage = publicContextUsage(v)
	for _, d := range v.WorkingDirectories {
		p.WorkingDirectories = append(p.WorkingDirectories, string(d))
	}
	for _, c := range v.Chats {
		u := string(c.Resource)
		if _, err := model.URI(model.Handle(u), "ahp-chat"); err == nil {
			p.Chats = append(p.Chats, model.ChatSummary{Handle: model.Handle(u), URI: u, Title: c.Title})
		}
	}
	if v.DefaultChat != nil {
		for _, c := range p.Chats {
			if c.URI == string(*v.DefaultChat) {
				p.DefaultChat = c.Handle
			}
		}
	}
	return publicProjection(p)
}
func chatProjection(id, session, uri string, v *ahptypes.ChatState, rev uint64) model.Chat {
	return publicProjection(model.Chat{HostID: id, Session: session, Handle: model.Handle(uri), URI: uri, Title: v.Title, Turns: v.Turns, TurnsNextCursor: v.TurnsNextCursor, ActiveTurn: v.ActiveTurn, QueuedMessages: v.QueuedMessages, SteeringMessage: v.SteeringMessage, Revision: rev, UsageByTurn: chatTokenUsage(v)})
}
func association(h *hostState, uri string) string {
	if h == nil {
		return ""
	}
	for handle, p := range h.sessions {
		pending := make([]string, 0, len(p.Chats))
		for _, chat := range p.Chats {
			pending = append(pending, chat.URI)
		}
		seen := map[string]bool{}
		for len(pending) > 0 {
			current := pending[0]
			pending = pending[1:]
			if seen[current] {
				continue
			}
			seen[current] = true
			if current == uri {
				return handle
			}
			chat := h.chats[model.Handle(current)]
			if chat.Session != handle {
				continue
			}
			for _, turn := range chat.Turns {
				pending = append(pending, subagentResources(turn.ResponseParts)...)
			}
			if chat.ActiveTurn != nil {
				pending = append(pending, subagentResources(chat.ActiveTurn.ResponseParts)...)
			}
		}
	}
	return ""
}

func subagentResources(parts []ahptypes.ResponsePart) []string {
	var resources []string
	for _, part := range parts {
		tool, ok := part.Value.(*ahptypes.ToolCallResponsePart)
		if !ok {
			continue
		}
		var content []ahptypes.ToolResultContent
		switch v := tool.ToolCall.Value.(type) {
		case *ahptypes.ToolCallRunningState:
			content = v.Content
		case *ahptypes.ToolCallAuthRequiredState:
			content = v.Content
		case *ahptypes.ToolCallPendingResultConfirmationState:
			content = v.Content
		case *ahptypes.ToolCallCompletedState:
			content = v.Content
		}
		for _, block := range content {
			if child, ok := block.Value.(*ahptypes.ToolResultSubagentContent); ok {
				uri := string(child.Resource)
				if _, err := model.URI(model.Handle(uri), "ahp-chat"); err == nil {
					resources = append(resources, uri)
				}
			}
		}
	}
	return resources
}
func (s *Service) applyUpdate(id string, epoch uint64, u Update) {
	s.mu.Lock()
	defer s.unlockAndEmit()
	h := s.hosts[id]
	if s.closed || h == nil || h.epoch != epoch || u.HostID != "" && u.HostID != id {
		return
	}
	if u.Generation < h.host.Generation {
		return
	}
	ctx := s.transitionContextLocked(id, epoch, u)
	add := s.recorderLocked(ctx, id)
	if u.Generation > h.host.Generation {
		if h.host.Generation != 0 {
			add("state.invalidated", "from", "current", "to", "stale")
			s.invalidateOperationsLocked(id)
			s.staleLocked(h)
		}
		h.host.Generation = u.Generation
		h.fresh = map[string]bool{}
		h.sourceRevisions = map[string]uint64{}
		h.connectionRevision = 0
		h.models = nil
		h.inferenceSupported = false
	}
	switch u.Kind {
	case "root":
		if u.Revision < h.sourceRevisions["root"] {
			return
		}
		var root ahptypes.RootState
		if json.Unmarshal(u.State, &root) != nil {
			return
		}
		h.sourceRevisions["root"] = u.Revision
		h.models = modelCatalog(&root)
		for handle, session := range h.sessions {
			if state := session.ModelState; state != nil {
				provider := session.Provider
				if provider == "" && state.Model != nil {
					provider = state.Model.Provider
				}
				state.Models = append([]model.SessionModelInfo{}, h.models[provider]...)
				session.Revision++
				h.sessions[handle] = session
				s.publishLocked("session.updated", id, handle, "", session)
			}
		}
	case "connection":
		switch u.Status {
		case "connecting", "connected", "disconnected", "reconnecting", "failed":
		default:
			return
		}
		if u.Revision < h.connectionRevision {
			return
		}
		h.connectionRevision = u.Revision
		if u.Status == "reconnecting" && h.attempt != nil {
			h.attempt.retrying = true
		}
		if h.host.Status != u.Status {
			add("host.status", "from", h.host.Status, "to", u.Status)
		}
		h.host.Status = u.Status
		if u.Status == "failed" && h.attempt != nil {
			h.attempt.cancel()
			h.attempt = nil
		}
		h.host.ErrorCode = safeCategory(u.ErrorCode)
		h.host.Protocol = safeProtocol(u.Protocol)
		if u.Status != "connected" {
			h.fresh = map[string]bool{}
			s.invalidateOperationsLocked(id)
			s.staleLocked(h)
		} else {
			if h.fresh["catalog"] && h.catalog.Stale {
				h.catalog.Stale = false
				s.publishLocked("catalog.updated", id, "", "", h.catalog)
			}
			for handle, v := range h.sessions {
				if h.fresh[v.URI] && v.Stale {
					v.Stale = false
					h.sessions[handle] = v
					s.publishLocked("session.updated", id, handle, "", v)
				}
			}
			for handle, v := range h.chats {
				if h.fresh[v.URI] && v.Stale {
					v.Stale = false
					h.chats[handle] = v
					s.publishLocked("chat.updated", id, handle, "", v)
				}
			}
		}
		s.publishLocked("host.updated", id, "", "", h.host)
	case "invalidated":
		if len(h.fresh) > 0 {
			add("state.invalidated", "from", "current", "to", "stale", "sessions_count", len(h.sessions), "chats_count", len(h.chats))
		}
		s.invalidateOperationsLocked(id)
		h.fresh = map[string]bool{}
		s.staleLocked(h)
		s.publishLocked("catalog.updated", id, "", "", h.catalog)
		for handle, v := range h.sessions {
			s.publishLocked("session.updated", id, handle, "", v)
		}
		for handle, v := range h.chats {
			s.publishLocked("chat.updated", id, handle, "", v)
		}
	case "catalog":
		if u.Revision < h.sourceRevisions["catalog"] {
			return
		}
		var list []ahptypes.SessionSummary
		if json.Unmarshal(u.State, &list) != nil {
			return
		}
		h.sourceRevisions["catalog"] = u.Revision
		next := catalogProjection(id, list)
		s.catalogTransitionsLocked(ctx, h, next)
		h.catalog = next
		h.catalogRevision++
		h.fresh["catalog"] = true
		h.catalog.Stale = h.host.Status != "connected"
		present := map[string]bool{}
		for _, v := range h.catalog.Sessions {
			present[v.Handle] = true
		}
		for handle := range h.sessions {
			if !present[handle] {
				delete(h.sessions, handle)
				for chat, v := range h.chats {
					if v.Session == handle {
						delete(h.chats, chat)
					}
				}
				s.publishLocked("session.removed", id, handle, "", struct {
					Handle string `json:"handle"`
				}{handle})
			}
		}
		s.publishLocked("catalog.updated", id, "", "", h.catalog)
	case "session":
		if _, err := model.URI(model.Handle(u.URI), "ahp-session"); err != nil {
			return
		}
		var v ahptypes.SessionState
		if json.Unmarshal(u.State, &v) != nil {
			return
		}
		handle := model.Handle(u.URI)
		previous := h.sessions[handle]
		if u.Revision < h.sourceRevisions[u.URI] {
			return
		}
		h.sourceRevisions[u.URI] = u.Revision
		// UI revision ordering spans reconnects; protocol revisions do not.
		revision := max(u.Revision, previous.Revision+1)
		p := sessionProjection(id, u.URI, &v, revision, h.models)
		if p.ModelState != nil {
			p.ModelState.CanConfigure = canConfigureInference(p.ModelState, h.inferenceSupported)
		}
		p.Stale = h.host.Status != "connected"
		s.sessionTransitionsLocked(ctx, h, previous, p)
		h.sessions[handle] = p
		h.fresh[u.URI] = true
		for chat, c := range h.chats {
			if c.Session == handle && association(h, c.URI) != handle {
				delete(h.chats, chat)
			}
		}
		s.publishLocked("session.updated", id, handle, "", p)
		s.creationReadyLocked(id, p)
	case "chat":
		if _, err := model.URI(model.Handle(u.URI), "ahp-chat"); err != nil {
			return
		}
		var v ahptypes.ChatState
		if json.Unmarshal(u.State, &v) != nil || string(v.Resource) != u.URI {
			return
		}
		session := association(h, u.URI)
		if session == "" {
			return
		}
		handle := model.Handle(u.URI)
		previous := h.chats[handle]
		if u.Revision < h.sourceRevisions[u.URI] {
			return
		}
		h.sourceRevisions[u.URI] = u.Revision
		revision := max(u.Revision, previous.Revision+1)
		p := chatProjection(id, session, u.URI, &v, revision)
		p.Stale = h.host.Status != "connected"
		if u.Snapshot {
			s.recorderLocked(ctx, id)("state.snapshot_replaced", "resource_kind", "chat")
		} else {
			s.chatTransitionsLocked(ctx, h, previous, p)
		}
		h.chats[handle] = p
		h.fresh[u.URI] = true
		s.publishLocked("chat.updated", id, handle, "", p)
	case "action":
		if u.Envelope != nil {
			s.ackLocked(id, u.Generation, u.Envelope)
		}
	}
}
func safeCategory(code string) string {
	switch code {
	case "", "timeout", "host_unavailable", "unsupported", "upstream_error", "protocol_error", "authentication_failed", "invalid_request":
		return code
	}
	return "upstream_error"
}
func safeProtocol(protocol string) string {
	if len(protocol) > 32 {
		return ""
	}
	for _, r := range protocol {
		if r != '.' && r != '-' && (r < '0' || r > '9') {
			return ""
		}
	}
	return protocol
}

func (s *Service) Sessions(ctx context.Context, id string) (model.Catalog, error) {
	s.mu.Lock()
	h := s.hosts[id]
	if h == nil {
		s.unlockAndEmit()
		return model.Catalog{}, model.Err("not_found", "Host not found")
	}
	if s.closed || h.host.Status != "connected" {
		out := detached(h.catalog)
		out.Stale = true
		s.unlockAndEmit()
		return out, nil
	}
	epoch := h.epoch
	generation := h.host.Generation
	catalogRevision := h.catalogRevision
	s.unlockAndEmit()
	request, cancel := s.requestContext(ctx)
	defer cancel()
	list, err := s.opts.Backend.Sessions(request, id)
	if err != nil {
		s.mu.Lock()
		if s.hosts[id] == h && h.epoch == epoch && h.host.Generation == generation {
			s.staleLocked(h)
		}
		s.unlockAndEmit()
		return model.Catalog{}, safe(err)
	}
	s.mu.Lock()
	defer s.unlockAndEmit()
	if s.hosts[id] != h || h.epoch != epoch || h.host.Generation != generation || h.host.Status != "connected" {
		return model.Catalog{}, model.Err("host_unavailable", "Host changed")
	}
	if h.catalogRevision != catalogRevision {
		return detached(h.catalog), nil
	}
	next := catalogProjection(id, list)
	s.catalogTransitionsLocked(ctx, h, next)
	h.catalog = next
	h.catalogRevision++
	h.fresh["catalog"] = true
	s.publishLocked("catalog.updated", id, "", "", h.catalog)
	return detached(h.catalog), nil
}
func (s *Service) Session(ctx context.Context, id, handle string) (model.Session, error) {
	uri, err := model.URI(handle, "ahp-session")
	if err != nil {
		return model.Session{}, err
	}
	s.mu.Lock()
	h, err := s.availableLocked(id)
	if err != nil {
		if h = s.hosts[id]; h != nil {
			if v, ok := h.sessions[handle]; ok {
				v.Stale = true
				s.unlockAndEmit()
				return detached(v), nil
			}
		}
		s.unlockAndEmit()
		return model.Session{}, err
	}
	epoch := h.epoch
	generation := h.host.Generation
	oldrev := h.sessions[handle].Revision
	s.unlockAndEmit()
	request, cancel := s.requestContext(ctx)
	defer cancel()
	v, err := s.opts.Backend.Session(request, id, uri)
	if err != nil {
		return model.Session{}, safe(err)
	}
	if v == nil {
		return model.Session{}, model.Err("not_found", "Session not found")
	}
	// Root() is an SDK-owned snapshot read, not a provider request or a turn.
	// The model catalogue is independent of the session config schema.
	var root *ahptypes.RootState
	var supported *bool
	if len(v.Meta["zot"]) > 0 || v.Provider == "copilot" {
		root, _ = s.opts.Backend.Root(request, id)
		if backend, ok := s.opts.Backend.(InferenceBackend); ok {
			if value, err := backend.InferenceSupported(request, id, uri); err == nil {
				supported = &value
			}
		}
	}
	s.mu.Lock()
	defer s.unlockAndEmit()
	if s.hosts[id] != h || h.epoch != epoch || h.host.Generation != generation || h.host.Status != "connected" {
		return model.Session{}, model.Err("host_unavailable", "Host changed")
	}
	if supported != nil {
		h.inferenceSupported = *supported
	}
	if latest, ok := h.sessions[handle]; ok && latest.Revision != oldrev && !latest.Stale {
		if latest.ModelState != nil && latest.ModelState.CanConfigure != canConfigureInference(latest.ModelState, h.inferenceSupported) {
			latest.ModelState.CanConfigure = canConfigureInference(latest.ModelState, h.inferenceSupported)
			latest.Revision++
			h.sessions[handle] = latest
			s.publishLocked("session.updated", id, handle, "", latest)
		}
		return detached(latest), nil
	}
	if root != nil {
		h.models = modelCatalog(root)
	}
	p := sessionProjection(id, uri, v, oldrev, h.models)
	if p.ModelState != nil {
		p.ModelState.CanConfigure = canConfigureInference(p.ModelState, h.inferenceSupported)
	}
	s.sessionTransitionsLocked(ctx, h, h.sessions[handle], p)
	h.sessions[handle] = p
	h.fresh[uri] = true
	s.publishLocked("session.updated", id, handle, "", p)
	s.creationReadyLocked(id, p)
	return detached(p), nil
}
func (s *Service) Chat(ctx context.Context, id, sessionHandle, chatHandle string) (model.Chat, error) {
	uri, err := model.URI(chatHandle, "ahp-chat")
	if err != nil {
		return model.Chat{}, err
	}
	_, err = s.Session(ctx, id, sessionHandle)
	if err != nil {
		return model.Chat{}, err
	}
	s.mu.Lock()
	if association(s.hosts[id], uri) != sessionHandle {
		s.unlockAndEmit()
		return model.Chat{}, model.Err("not_found", "Chat does not belong to session")
	}
	h, err := s.availableLocked(id)
	if err != nil {
		if h = s.hosts[id]; h != nil {
			if v, ok := h.chats[chatHandle]; ok && v.Session == sessionHandle {
				v.Stale = true
				s.unlockAndEmit()
				return detached(v), nil
			}
		}
		s.unlockAndEmit()
		return model.Chat{}, err
	}
	epoch := h.epoch
	generation := h.host.Generation
	oldrev := h.chats[chatHandle].Revision
	s.unlockAndEmit()
	request, cancel := s.requestContext(ctx)
	defer cancel()
	v, err := s.opts.Backend.Chat(request, id, uri)
	if err != nil {
		return model.Chat{}, safe(err)
	}
	if v == nil || string(v.Resource) != uri {
		return model.Chat{}, model.Err("not_found", "Chat not found")
	}
	s.mu.Lock()
	defer s.unlockAndEmit()
	if s.hosts[id] != h || h.epoch != epoch || h.host.Generation != generation || h.host.Status != "connected" || association(h, uri) != sessionHandle {
		return model.Chat{}, model.Err("host_unavailable", "Host or association changed")
	}
	if latest, ok := h.chats[chatHandle]; ok && latest.Revision != oldrev && !latest.Stale {
		return detached(latest), nil
	}
	p := chatProjection(id, sessionHandle, uri, v, oldrev)
	s.chatTransitionsLocked(ctx, h, h.chats[chatHandle], p)
	h.chats[chatHandle] = p
	h.fresh[uri] = true
	s.publishLocked("chat.updated", id, chatHandle, "", p)
	return detached(p), nil
}
func (s *Service) Resolve(ctx context.Context, id string, in model.ResolveConfig) (*ahptypes.ResolveSessionConfigResult, error) {
	s.mu.Lock()
	_, err := s.availableLocked(id)
	s.unlockAndEmit()
	if err != nil {
		return nil, err
	}
	var dir *ahptypes.URI
	if in.WorkingDirectory != nil {
		u, err := commandDirectory(*in.WorkingDirectory)
		if err != nil {
			return nil, err
		}
		v := ahptypes.URI(u)
		dir = &v
	}
	request, cancel := s.requestContext(ctx)
	defer cancel()
	root, err := s.opts.Backend.Root(request, id)
	if err != nil {
		return nil, safe(err)
	}
	if root == nil {
		return nil, model.Err("unsupported", "No providers available")
	}
	if in.Provider != nil {
		found := false
		for _, a := range root.Agents {
			if a.Provider == *in.Provider {
				found = true
			}
		}
		if !found {
			return nil, model.Err("invalid_request", "Unknown provider")
		}
	}
	out := new(ahptypes.ResolveSessionConfigResult)
	err = s.opts.Backend.Request(request, id, "resolveSessionConfig", &ahptypes.ResolveSessionConfigParams{Channel: ahptypes.RootResourceURI, Provider: in.Provider, WorkingDirectory: dir, Config: detached(in.Config)}, out)
	if err != nil {
		return nil, safe(err)
	}
	return detached(out), nil
}
func (s *Service) Completions(ctx context.Context, id, session, chat string, in model.Completion) (*ahptypes.CompletionsResult, error) {
	if len(in.Text) > 1<<20 || in.Offset < 0 || in.Offset > int64(len(utf16.Encode([]rune(in.Text)))) {
		return nil, model.Err("invalid_request", "Invalid completion offset")
	}
	v, err := s.Chat(ctx, id, session, chat)
	if err != nil {
		return nil, err
	}
	if v.Stale {
		return nil, model.Err("host_unavailable", "Chat is stale")
	}
	request, cancel := s.requestContext(ctx)
	defer cancel()
	out := new(ahptypes.CompletionsResult)
	err = s.opts.Backend.Request(request, id, "completions", &ahptypes.CompletionsParams{Channel: ahptypes.URI(v.URI), Kind: ahptypes.CompletionItemKindUserMessage, Text: in.Text, Offset: in.Offset}, out)
	if err != nil {
		return nil, safe(err)
	}
	return detached(out), nil
}
