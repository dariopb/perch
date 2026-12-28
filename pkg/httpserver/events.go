package httpserver

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/dariopb/perch/pkg/events"
	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/webui"
	"github.com/labstack/echo/v4"
)

// SSESkipper can be composed with an embedding application's compression or
// timeout middleware Skipper. Streams must not be buffered or request-timed-out.
func SSESkipper(c echo.Context) bool { return strings.HasSuffix(c.Path(), "/api/v1/events") }

type eventScope struct{ host, session, chat string }

func (s *server) browserCursor(p string, f eventScope, cursor string) string {
	mac := hmac.New(sha256.New, []byte(s.cursorKey))
	mac.Write(jsonBytes([]string{p, f.host, f.session, f.chat, cursor}))
	return base64.RawURLEncoding.EncodeToString([]byte(cursor)) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
func (s *server) serviceCursor(p string, f eventScope, cursor string) string {
	encoded, _, ok := strings.Cut(cursor, ".")
	if !ok {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return ""
	}
	if !constantEqual(cursor, s.browserCursor(p, f, string(raw))) {
		return ""
	}
	return string(raw)
}

func (s *server) eventAllowed(ctx context.Context, p string, f eventScope, e events.Event) bool {
	if e.Principal != "" && e.Principal != p {
		return false
	}
	if f.host != "" && f.host != e.HostID {
		return false
	}
	allowed := func(r Resource) bool { return s.allowedContext(ctx, p, r) }
	r := Resource{HostID: e.HostID}
	switch e.Kind {
	case "host.updated", "host.removed":
		if f.session != "" || f.chat != "" {
			return false
		}
		r.Action = "host.read"
	case "catalog.updated":
		if f.session != "" || f.chat != "" {
			return false
		}
		r.Action = "catalog.read"
		var v model.Catalog
		if json.Unmarshal(e.Data, &v) != nil || v.HostID != e.HostID {
			return false
		}
		// Conservative all-or-nothing filtering avoids revealing denied nested
		// metadata. The HTTP catalog endpoint provides a partially filtered list.
		for _, v := range v.Sessions {
			if !allowed(Resource{Action: "session.read", HostID: e.HostID, Session: v.Handle}) {
				return false
			}
		}
	case "session.updated", "session.removed":
		if f.chat != "" {
			return false
		}
		r.Action = "session.read"
		r.Session = e.Resource
		if f.session != "" && f.session != r.Session {
			return false
		}
		if e.Kind == "session.updated" {
			var v model.Session
			if json.Unmarshal(e.Data, &v) != nil || v.HostID != e.HostID || v.Handle != e.Resource {
				return false
			}
			for _, chat := range v.Chats {
				if !allowed(Resource{Action: "chat.read", HostID: e.HostID, Session: v.Handle, Chat: chat.Handle}) {
					return false
				}
			}
		}
	case "chat.updated":
		var v model.Chat
		if json.Unmarshal(e.Data, &v) != nil || v.HostID != e.HostID || v.Handle != e.Resource {
			return false
		}
		r.Action = "chat.read"
		r.Session = v.Session
		r.Chat = v.Handle
		if f.session != "" && f.session != r.Session || f.chat != "" && f.chat != r.Chat {
			return false
		}
		if !allowed(Resource{Action: "session.read", HostID: e.HostID, Session: v.Session}) {
			return false
		}
	case "operation.updated":
		// Operation principal is deliberately excluded from its JSON projection.
		// Never infer ownership from an opaque operation ID or an absent principal.
		if e.Principal != p {
			return false
		}
		var v model.Operation
		if json.Unmarshal(e.Data, &v) != nil || v.HostID != e.HostID {
			return false
		}
		r.Action = "operation.read"
		r.Session = v.Session
		r.Chat = v.Chat
		r.Target = v.ID
		if f.session != "" && f.session != r.Session || f.chat != "" && f.chat != r.Chat {
			return false
		}
	default:
		return false
	}
	return allowed(r)
}

// browserEvent transforms only authorized events, rebuilding chat enrichment
// from the typed model so upstream renderedMarkdown/raw HTML cannot bypass the
// sanitizer. It operates on the event snapshot, never a full service refetch.
func browserEvent(e events.Event, filter events.Filter) (events.Event, bool) {
	if !filter(e) {
		return events.Event{}, false
	}
	if e.Kind == "chat.updated" {
		var chat model.Chat
		if json.Unmarshal(e.Data, &chat) != nil {
			return events.Event{}, false
		}
		e.Data = jsonBytes(webui.RenderChat(chat))
	}
	return e, true
}

func streamWriteFailure(err error) string {
	var timeout net.Error
	switch {
	case errors.As(err, &timeout) && timeout.Timeout():
		return "write_timeout"
	case errors.Is(err, syscall.EPIPE), errors.Is(err, syscall.ECONNRESET), errors.Is(err, io.ErrClosedPipe), errors.Is(err, net.ErrClosed):
		return "peer_disconnected"
	case errors.Is(err, context.Canceled):
		return "request_cancelled"
	default:
		return "write_failed"
	}
}

func streamEventKind(kind string) string {
	switch kind {
	case "reset", "host.updated", "host.removed", "catalog.updated", "session.updated", "session.removed", "chat.updated", "operation.updated":
		return kind
	default:
		return "unknown"
	}
}

func (s *server) stream(c echo.Context) error {
	q := c.QueryParams()
	f := eventScope{host: q.Get("host"), session: q.Get("session"), chat: q.Get("chat")}
	for key, values := range q {
		if key != "host" && key != "session" && key != "chat" || len(values) != 1 {
			return model.Err("invalid_request", "")
		}
	}
	if f.host != "" && !model.ValidHostID(f.host) {
		return model.Err("invalid_request", "")
	}
	if f.session != "" {
		if f.host == "" {
			return model.Err("invalid_request", "")
		}
		if _, err := model.URI(f.session, "ahp-session"); err != nil {
			return err
		}
	}
	if f.chat != "" {
		if f.session == "" {
			return model.Err("invalid_request", "")
		}
		if _, err := model.URI(f.chat, "ahp-chat"); err != nil {
			return err
		}
	}
	ctx := c.Request().Context()
	p := principal(c)
	sessionID := ""
	if _, ok := c.Get("httpserver.session").(browserSession); ok {
		if cookie, err := c.Request().Cookie(cookieName); err == nil {
			sessionID = cookie.Value
		}
	}
	authenticated := func() bool {
		if sessionID == "" {
			return true
		}
		_, ok := s.auth.get(sessionID)
		return ok
	}
	filter := func(e events.Event) bool { return authenticated() && s.eventAllowed(ctx, p, f, e) }
	cursor := c.Request().Header.Get("Last-Event-ID")
	if len(cursor) > 256 || strings.ContainsAny(cursor, "\r\n\x00") {
		return model.Err("invalid_request", "")
	}
	sub := s.svc.Subscribe(s.serviceCursor(p, f, cursor), filter)
	if sub == nil {
		return model.Err("unavailable", "")
	}
	defer sub.Close()
	// Echo's gzip writer implements Unwrap. Bypass buffering/compression wrappers
	// before any headers or bytes are written, leaving the service untouched.
	writer := c.Response().Writer
	for i := 0; i < 16; i++ {
		u, ok := writer.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		next := u.Unwrap()
		if next == nil || next == writer {
			break
		}
		writer = next
	}
	if _, ok := writer.(http.Flusher); !ok {
		return model.Err("unavailable", "")
	}
	c.Response().Writer = writer
	h := c.Response().Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("X-Accel-Buffering", "no")
	h.Set("Cache-Control", "no-store, no-transform")
	h.Del("Content-Encoding")
	h.Del("Content-Length")
	c.Response().WriteHeader(200)
	controller := http.NewResponseController(writer)
	started := time.Now()
	reason, phase, frameKind := "request_cancelled", "initial", "connected"
	var frames, bytesWritten int64
	defer func() {
		s.debug(c, "http.sse.closed", "reason", reason, "phase", phase,
			"frame_kind", frameKind, "frames_sent", frames, "bytes_written", bytesWritten,
			"duration_ms", float64(time.Since(started))/float64(time.Millisecond))
	}()
	write := func(text string) error {
		if !authenticated() {
			reason = "session_expired"
			return model.Err("unauthorized", "")
		}
		writeStarted := time.Now()
		written := 0
		stage := "write"
		var err error
		deadlineSet := false
		// Flush bounded chunks so a progressing transfer can outlive ten
		// seconds without giving a stalled reader an unbounded write.
		for written < len(text) {
			if err = ctx.Err(); err != nil {
				break
			}
			if !authenticated() {
				reason = "session_expired"
				return model.Err("unauthorized", "")
			}
			end := written + 64<<10
			if end > len(text) {
				end = len(text)
			}
			deadlineSet = controller.SetWriteDeadline(time.Now().Add(10*time.Second)) == nil
			stage = "write"
			var n int
			n, err = io.WriteString(c.Response(), text[written:end])
			bytesWritten += int64(n)
			if err == nil && n != end-written {
				err = io.ErrShortWrite
			}
			written += n
			if err == nil {
				stage = "flush"
				err = controller.Flush()
			}
			if err == nil && deadlineSet {
				// Idle time must not expire an HTTP/2 stream's write timer.
				stage = "clear_deadline"
				err = controller.SetWriteDeadline(time.Time{})
			}
			if err != nil {
				break
			}
		}
		if err != nil {
			reason = streamWriteFailure(err)
			s.debug(c, "http.sse.write_failed", "reason", reason, "phase", phase,
				"frame_kind", frameKind, "stage", stage, "frame_bytes", len(text),
				"bytes_written", written, "write_deadline_set", deadlineSet,
				"write_duration_ms", float64(time.Since(writeStarted))/float64(time.Millisecond))
		} else {
			frames++
		}
		return err
	}
	send := func(e events.Event) error {
		if strings.ContainsAny(e.ID, "\r\n") || strings.ContainsAny(e.Kind, "\r\n") {
			return nil
		}
		if e.Kind == "reset" {
			var initial []events.Event
			if json.Unmarshal(e.Data, &initial) != nil {
				return nil
			}
			out := []events.Event{}
			for _, v := range initial {
				if v.Kind == "operation.updated" {
					var op model.Operation
					if json.Unmarshal(v.Data, &op) != nil {
						continue
					}
					owned, err := s.svc.Operation(p, op.ID)
					if err != nil || owned.HostID != v.HostID || owned.Session != op.Session || owned.Chat != op.Chat {
						continue
					}
					v.Principal = p
				}
				if rendered, ok := browserEvent(v, filter); ok {
					out = append(out, rendered)
				}
			}
			e.Data = jsonBytes(out)
		} else {
			var ok bool
			e, ok = browserEvent(e, filter)
			if !ok {
				return nil
			}
		}
		// Compact to a single data line; JSON string newlines remain escaped.
		var raw json.RawMessage
		if json.Unmarshal(e.Data, &raw) != nil {
			return nil
		}
		data := jsonBytes(raw)
		frameKind = streamEventKind(e.Kind)
		return write(fmt.Sprintf("id: %s\nevent: %s\ndata: %s\n\n", s.browserCursor(p, f, e.ID), e.Kind, data))
	}
	if err := write(": connected\n\n"); err != nil {
		return nil
	}
	for _, e := range sub.Initial {
		if err := send(e); err != nil {
			return nil
		}
	}
	phase = "live"
	heartbeat := time.NewTicker(s.opts.Heartbeat)
	defer heartbeat.Stop()
	// Session expiration terminates only the browser stream, not upstream work.
	var expiration <-chan time.Time
	var timer *time.Timer
	if v, ok := c.Get("httpserver.session").(browserSession); ok {
		timer = time.NewTimer(time.Until(v.expires))
		expiration = timer.C
		defer timer.Stop()
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-expiration:
			reason = "session_expired"
			return nil
		case <-heartbeat.C:
			frameKind = "heartbeat"
			if err := write(": heartbeat\n\n"); err != nil {
				return nil
			}
		case e, ok := <-sub.C:
			if !ok {
				reason = "subscription_closed"
				return nil
			}
			if err := send(e); err != nil {
				return nil
			}
		}
	}
}
