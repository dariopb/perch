package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/webui"
	"github.com/labstack/echo/v4"
)

func isJSON(r *http.Request) bool {
	typ, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && typ == "application/json"
}
func (s *server) decode(c echo.Context, v any, empty bool) error {
	c.Set("httpserver.stage", "json_decode")
	r := c.Request()
	if r.ContentLength > s.opts.MaxBodyBytes {
		return s.reject(c, "body_too_large", "body_too_large")
	}
	if r.ContentLength != 0 && !isJSON(r) {
		return s.reject(c, "invalid_request", "content_type")
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, s.opts.MaxBodyBytes+1))
	if err != nil {
		return s.reject(c, "invalid_request", "body_read_failed")
	}
	if int64(len(raw)) > s.opts.MaxBodyBytes {
		return s.reject(c, "body_too_large", "body_too_large")
	}
	s.debugBody(c, raw)
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 && empty {
		raw = []byte("{}")
	}
	// All application DTOs are objects. Reject null, arrays, concatenated values
	// and unknown fields; free-form configuration/answer maps remain typed by svc.
	if len(raw) == 0 || raw[0] != '{' {
		return s.reject(c, "invalid_request", "json_object_required")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var mismatch *json.UnmarshalTypeError
		if errors.As(err, &mismatch) {
			return s.reject(c, "invalid_request", "json_type_mismatch")
		}
		if strings.HasPrefix(err.Error(), "json: unknown field ") {
			return s.reject(c, "invalid_request", "unknown_json_field")
		}
		return s.reject(c, "invalid_request", "malformed_json")
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return s.reject(c, "invalid_request", "trailing_json")
	}
	s.debug(c, "http.request.validated", "stage", "json_decode")
	return nil
}
func scope(c echo.Context, action string) Resource {
	return Resource{Action: action, HostID: c.Param("host"), Session: c.Param("session"), Chat: c.Param("chat"), Target: target(c)}
}
func target(c echo.Context) string {
	for _, key := range []string{"turn", "tool", "request", "message", "operation"} {
		if v := c.Param(key); v != "" {
			return v
		}
	}
	return ""
}
func validateScope(c echo.Context) error {
	if id := c.Param("host"); id != "" && !model.ValidHostID(id) {
		return model.Err("invalid_request", "")
	}
	if handle := c.Param("session"); handle != "" {
		if _, err := model.URI(handle, "ahp-session"); err != nil {
			return err
		}
	}
	if handle := c.Param("chat"); handle != "" {
		if _, err := model.URI(handle, "ahp-chat"); err != nil {
			return err
		}
	}
	if t := target(c); len(t) > 4096 || strings.ContainsAny(t, "\r\n\x00") {
		return model.Err("invalid_request", "")
	}
	return nil
}
func (s *server) guard(action string, h echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		c.Set("httpserver.stage", "scope_validation")
		if err := validateScope(c); err != nil {
			return err
		}
		c.Set("httpserver.stage", "authorization")
		if !s.allowed(c, scope(c, action)) {
			return s.fail(c, "forbidden")
		}
		c.Set("httpserver.stage", "handler")
		return h(c)
	}
}
func (s *server) routes(add func(string, string, echo.HandlerFunc, bool)) {
	route := func(method, path, action string, h echo.HandlerFunc) {
		add(method, "/api/v1"+path, s.guard(action, h), true)
	}
	route("GET", "/settings", "settings.read", s.getSettings)
	route("PUT", "/settings", "settings.update", s.putSettings)
	route("GET", "/hosts", "host.list", func(c echo.Context) error {
		out := []model.Host{}
		for _, h := range s.svc.Hosts() {
			if s.allowed(c, Resource{Action: "host.read", HostID: h.ID}) {
				out = append(out, h)
			}
		}
		states := make([]map[string]any, 0, len(out))
		for _, h := range out {
			states = append(states, hostStateSummary(h))
		}
		s.debug(c, "http.response.hosts", "host_count", len(out), "hosts", states)
		return c.JSON(200, out)
	})
	route("POST", "/hosts", "host.register", func(c echo.Context) error {
		var in model.HostInput
		if err := s.decode(c, &in, false); err != nil {
			return err
		}
		c.Set("httpserver.stage", "host_validation")
		if !model.ValidHostID(in.ID) {
			return s.reject(c, "invalid_request", "invalid_host_id")
		}
		if !s.allowed(c, Resource{Action: "host.register", HostID: in.ID}) {
			return s.fail(c, "forbidden")
		}
		h, err := s.svc.Register(c.Request().Context(), in)
		return writeJSON(c, 201, h, err)
	})
	route("PUT", "/hosts/:host", "host.update", func(c echo.Context) error {
		var in model.HostInput
		if err := s.decode(c, &in, false); err != nil {
			return err
		}
		c.Set("httpserver.stage", "host_validation")
		if in.ID != "" && in.ID != c.Param("host") {
			return s.reject(c, "invalid_request", "host_id_immutable")
		}
		in.ID = c.Param("host")
		h, err := s.svc.UpdateHost(c.Request().Context(), in.ID, in)
		return writeJSON(c, 200, h, err)
	})
	for _, entry := range []struct{ method, path, action string }{
		{"DELETE", "/hosts/:host", "host.remove"}, {"POST", "/hosts/:host/connect", "host.connect"}, {"POST", "/hosts/:host/disconnect", "host.disconnect"},
	} {
		entry := entry
		route(entry.method, entry.path, entry.action, func(c echo.Context) error {
			if err := s.decode(c, &struct{}{}, true); err != nil {
				return err
			}
			ctx := c.Request().Context()
			id := c.Param("host")
			c.Set("httpserver.stage", "host_connection")
			s.debugHostState(c, "http.host.command.before", id)
			var err error
			switch entry.action {
			case "host.remove":
				err = s.svc.RemoveHost(ctx, id)
			case "host.connect":
				err = s.svc.Connect(ctx, id)
			case "host.disconnect":
				err = s.svc.Disconnect(ctx, id)
			}
			s.debugHostState(c, "http.host.command.after", id)
			if err != nil {
				return err
			}
			return c.NoContent(204)
		})
	}
	route("GET", "/hosts/:host/sessions", "catalog.read", func(c echo.Context) error {
		catalog, err := s.svc.Sessions(c.Request().Context(), c.Param("host"))
		if err != nil {
			return err
		}
		out := []model.SessionSummary{}
		for _, v := range catalog.Sessions {
			if s.allowed(c, Resource{Action: "session.read", HostID: catalog.HostID, Session: v.Handle}) {
				out = append(out, v)
			}
		}
		catalog.Sessions = out
		source := "local_mirror"
		if catalog.Stale {
			source = "stale_cache"
		}
		s.debug(c, "http.response.catalog", "host_id", diagnosticID(catalog.HostID), "session_count", len(out), "stale", catalog.Stale, "source", source)
		s.debugHostState(c, "http.response.connection", catalog.HostID)
		return c.JSON(200, catalog)
	})
	route("GET", "/hosts/:host/agents", "host.read", func(c echo.Context) error {
		reader, ok := s.svc.(interface {
			Agents(context.Context, string) (model.AgentCatalog, error)
		})
		if !ok {
			return model.Err("unsupported", "Agent discovery unavailable")
		}
		v, err := reader.Agents(c.Request().Context(), c.Param("host"))
		return writeJSON(c, 200, v, err)
	})
	route("POST", "/hosts/:host/session-config/resolve", "session.resolve", func(c echo.Context) error {
		var in model.ResolveConfig
		if err := s.decode(c, &in, false); err != nil {
			return err
		}
		v, err := s.svc.Resolve(c.Request().Context(), c.Param("host"), in)
		return writeJSON(c, 200, v, err)
	})
	sessionPath := "/hosts/:host/sessions/:session"
	chatPath := sessionPath + "/chats/:chat"
	route("GET", sessionPath, "session.read", func(c echo.Context) error {
		v, err := s.svc.Session(c.Request().Context(), c.Param("host"), c.Param("session"))
		if err != nil {
			return err
		}
		chats := []model.ChatSummary{}
		for _, chat := range v.Chats {
			if s.allowed(c, Resource{Action: "chat.read", HostID: v.HostID, Session: v.Handle, Chat: chat.Handle}) {
				chats = append(chats, chat)
			}
		}
		v.Chats = chats
		found := false
		for _, chat := range chats {
			if chat.Handle == v.DefaultChat {
				found = true
			}
		}
		if !found {
			v.DefaultChat = ""
		}
		s.debug(c, "http.response.session", "host_id", diagnosticID(v.HostID), "session_id", diagnosticID(v.Handle), "lifecycle", lifecycleSummary(string(v.Lifecycle)), "chat_count", len(v.Chats), "revision", v.Revision, "stale", v.Stale)
		return c.JSON(200, v)
	})
	route("GET", chatPath, "chat.read", func(c echo.Context) error {
		// Session access is checked independently of chat access.
		r := scope(c, "session.read")
		r.Chat = ""
		if !s.allowed(c, r) {
			return s.fail(c, "forbidden")
		}
		v, err := s.svc.Chat(c.Request().Context(), c.Param("host"), c.Param("session"), c.Param("chat"))
		if err != nil {
			return err
		}
		s.debug(c, "http.response.chat", "host_id", diagnosticID(v.HostID), "chat_id", diagnosticID(v.Handle), "turn_count", len(v.Turns), "active_turn", v.ActiveTurn != nil, "queued_count", len(v.QueuedMessages), "revision", v.Revision, "stale", v.Stale)
		return c.JSON(200, webui.RenderChat(v))
	})
	route("POST", chatPath+"/history", "chat.read", func(c echo.Context) error {
		access := scope(c, "session.read")
		access.Chat = ""
		if !s.allowed(c, access) {
			return s.fail(c, "forbidden")
		}
		var in model.HistoryRequest
		if err := s.decode(c, &in, false); err != nil {
			return err
		}
		reader, ok := s.svc.(interface {
			FetchTurns(context.Context, string, string, string, string) (model.Chat, error)
		})
		if !ok {
			return model.Err("unsupported", "Older history is unavailable")
		}
		value, err := reader.FetchTurns(c.Request().Context(), c.Param("host"), c.Param("session"), c.Param("chat"), in.Cursor)
		if err != nil {
			return err
		}
		return c.JSON(200, webui.RenderChat(value))
	})
	route("GET", chatPath+"/turns/:turn/attachments/:attachment", "chat.read", s.attachmentContent(false))
	route("GET", chatPath+"/turns/:turn/attachments/:attachment/file", "chat.read", s.attachmentContent(true))
	route("GET", chatPath+"/turns/:turn/tools/:tool/content/:content", "chat.read", func(c echo.Context) error {
		access := scope(c, "session.read")
		access.Chat = ""
		if !s.allowed(c, access) {
			return s.fail(c, "forbidden")
		}
		reader, ok := s.svc.(interface {
			ToolContent(context.Context, string, string, string, string, string, int) (model.ToolContent, error)
		})
		if !ok {
			return model.Err("unsupported", "Result loading is unavailable")
		}
		index, err := strconv.Atoi(c.Param("content"))
		if err != nil || index < 0 || index >= 256 {
			return model.Err("invalid_request", "Invalid result index")
		}
		value, err := reader.ToolContent(c.Request().Context(), c.Param("host"), c.Param("session"), c.Param("chat"), c.Param("turn"), c.Param("tool"), index)
		return writeJSON(c, 200, value, err)
	})
	route("POST", sessionPath+"/files/list", "session.read", s.sessionFiles("list"))
	route("POST", sessionPath+"/files/content", "session.read", s.sessionFiles("file-content"))
	route("POST", sessionPath+"/files/download", "session.read", s.sessionFiles("download"))
	route("POST", sessionPath+"/changes", "session.read", s.sessionFiles("changes"))
	route("POST", sessionPath+"/changes/content", "session.read", s.sessionFiles("content"))
	commands := []struct {
		method, path, kind string
		dto                func() any
		empty              bool
	}{
		{"POST", "/hosts/:host/sessions", "session.create", func() any { return &model.CreateSession{} }, false},
		{"POST", sessionPath + "/changes/invoke", "changeset.invoke", func() any { return &model.ChangeSelection{} }, false},
		{"PATCH", sessionPath, "session.patch", func() any { return &model.SessionPatch{} }, false},
		{"DELETE", sessionPath, "session.dispose", func() any { return &struct{}{} }, true},
		{"POST", chatPath + "/messages", "chat.message", func() any { return &model.Message{} }, false},
		{"POST", chatPath + "/turns/:turn/cancel", "turn.cancel", func() any { return &struct{}{} }, true},
		{"POST", chatPath + "/turns/:turn/resume", "turn.resume", func() any { return &struct{}{} }, true},
		{"POST", chatPath + "/tools/:tool/confirmation", "tool.confirm", func() any {
			return &struct {
				Approved         *bool   `json:"approved"`
				TurnID           string  `json:"turnId"`
				SelectedOptionID *string `json:"selectedOptionId,omitempty"`
			}{}
		}, false},
		{"POST", chatPath + "/inputs/:request/answers", "input.submit", func() any {
			return &struct {
				Answers map[string]json.RawMessage `json:"answers"`
			}{}
		}, false},
		{"DELETE", chatPath + "/queue/:message", "queue.remove", func() any { return &struct{}{} }, true},
		{"PUT", chatPath + "/queue/order", "queue.order", func() any {
			return &struct {
				Order []string `json:"order"`
			}{}
		}, false},
	}
	for _, entry := range commands {
		entry := entry
		route(entry.method, entry.path, entry.kind, func(c echo.Context) error {
			if entry.kind == "changeset.invoke" && !s.allowed(c, scope(c, "session.read")) {
				return s.fail(c, "forbidden")
			}
			dto := entry.dto()
			if err := s.decode(c, dto, entry.empty); err != nil {
				return err
			}
			key := c.Request().Header.Get("Idempotency-Key")
			if len(key) > 256 || strings.ContainsAny(key, "\r\n\x00") {
				return model.Err("invalid_request", "")
			}
			r := scope(c, entry.kind)
			op, err := s.svc.Execute(c.Request().Context(), model.Command{Principal: principal(c), IdempotencyKey: key, Kind: entry.kind, HostID: r.HostID, Session: r.Session, Chat: r.Chat, Target: r.Target, Body: jsonBytes(dto)})
			return writeJSON(c, 202, op, err)
		})
	}
	route("POST", chatPath+"/completions", "chat.completions", func(c echo.Context) error {
		var in model.Completion
		if err := s.decode(c, &in, false); err != nil {
			return err
		}
		v, err := s.svc.Completions(c.Request().Context(), c.Param("host"), c.Param("session"), c.Param("chat"), in)
		return writeJSON(c, 200, v, err)
	})
	route("GET", "/operations/:operation", "operation.read", func(c echo.Context) error {
		v, err := s.svc.Operation(principal(c), c.Param("operation"))
		if err != nil {
			return err
		}
		if !s.allowed(c, Resource{Action: "operation.read", HostID: v.HostID, Session: v.Session, Chat: v.Chat, Target: v.ID}) {
			return s.fail(c, "forbidden")
		}
		return c.JSON(200, v)
	})
	route("GET", "/events", "events.subscribe", s.stream)
}
