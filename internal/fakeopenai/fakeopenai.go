// Package fakeopenai is a scripted stand-in for OpenAI's chat-completions
// API. It lets zot (started with `--provider openai --base-url <url>`) run
// real turns, including tool calls, with no API key and no network.
//
// There is no model. The reply is chosen from the last message:
//
//	a tool result                 → "Done. <first line of the tool output>"
//	"read <path>"                 → a call to zot's read tool for <path>
//	mentions "readme"             → a call to read README.md
//	"run <command>"               → a call to zot's bash tool
//	contains "slow"               → 300 slow chunks, for testing cancellation
//	contains "fail"               → an HTTP 400 error (not retried by zot)
//	anything else                 → "Hi! You said: <message>"
package fakeopenai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Server is an http.Handler. The zero value is ready to use.
type Server struct {
	// ChunkDelay paces streamed chunks (default none; "slow" uses 20ms).
	ChunkDelay time.Duration
	// Logf, if set, logs each request's last message and the reply chosen.
	Logf func(format string, args ...any)

	mu       sync.Mutex
	requests []map[string]any
	calls    int
}

// Requests returns the decoded bodies of every chat request so far.
func (s *Server) Requests() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]any(nil), s.requests...)
}

var (
	readRE = regexp.MustCompile(`(?i)\bread\s+(\S+)`)
	runRE  = regexp.MustCompile(`(?i)\brun\s+(.+)`)
)

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-4o-mini","object":"model","owned_by":"fake"}]}`)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request body", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.requests = append(s.requests, body)
	s.calls++
	callID := fmt.Sprintf("call_%d", s.calls)
	s.mu.Unlock()

	msgs, _ := body["messages"].([]any)
	last := map[string]any{}
	if len(msgs) > 0 {
		last, _ = msgs[len(msgs)-1].(map[string]any)
	}
	content := Text(last["content"])
	stream, _ := body["stream"].(bool)
	out := &reply{w: w, stream: stream, delay: s.ChunkDelay}
	logf := func(what string) {
		if s.Logf != nil {
			s.Logf("%s %q → %s", last["role"], truncate(content, 80), what)
		}
	}

	switch {
	case last["role"] == "tool" || strings.Contains(content, "Tool output"):
		logf("summary of tool result")
		out.text("Done. ", firstLine(toolOutput(content)))
		out.finish("stop")
	case readRE.MatchString(content) && !strings.Contains(strings.ToLower(content), "readme"):
		path := strings.Trim(readRE.FindStringSubmatch(content)[1], "\"'`.,?!")
		logf("read " + path)
		out.toolCall(callID, "read", map[string]any{"path": path})
	case strings.Contains(strings.ToLower(content), "readme"):
		logf("read README.md")
		out.toolCall(callID, "read", map[string]any{"path": "README.md"})
	case runRE.MatchString(content):
		cmd := strings.TrimSpace(runRE.FindStringSubmatch(content)[1])
		logf("bash " + cmd)
		out.toolCall(callID, "bash", map[string]any{"command": cmd})
	case strings.Contains(content, "fail"):
		// A 4xx, because zot retries 5xx responses with backoff.
		logf("HTTP 400")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":{"message":"fake provider failure","type":"invalid_request_error"}}`)
	case strings.Contains(content, "slow"):
		logf("slow stream")
		if out.delay == 0 {
			out.delay = 20 * time.Millisecond
		}
		chunks := make([]string, 300)
		for i := range chunks {
			chunks[i] = fmt.Sprintf("tick %d ", i)
		}
		if !out.textCtx(r, chunks...) {
			return // the client went away (e.g. zot aborted)
		}
		out.finish("stop")
	default:
		logf("echo")
		out.text("Hi! ", "You said: ", content)
		out.finish("stop")
	}
}

// reply writes either a server-sent-event stream or, for stream:false
// requests, one JSON completion.
type reply struct {
	w       http.ResponseWriter
	stream  bool
	delay   time.Duration
	started bool
	buf     strings.Builder // non-streaming text
	tool    map[string]any  // non-streaming tool call
}

func (r *reply) send(chunk map[string]any) {
	if !r.started {
		r.w.Header().Set("Content-Type", "text/event-stream")
		r.w.Header().Set("Cache-Control", "no-cache")
		r.started = true
	}
	b, _ := json.Marshal(chunk)
	fmt.Fprintf(r.w, "data: %s\n\n", b)
	if f, ok := r.w.(http.Flusher); ok {
		f.Flush()
	}
}

func choice(delta map[string]any, finish any) map[string]any {
	return map[string]any{
		"object":  "chat.completion.chunk",
		"model":   "gpt-4o-mini",
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
	}
}

func (r *reply) text(parts ...string) {
	for _, p := range parts {
		if !r.stream {
			r.buf.WriteString(p)
			continue
		}
		if r.delay > 0 {
			time.Sleep(r.delay)
		}
		r.send(choice(map[string]any{"content": p}, nil))
	}
}

// textCtx streams parts, stopping early if the request is cancelled.
func (r *reply) textCtx(req *http.Request, parts ...string) bool {
	for _, p := range parts {
		if r.delay > 0 {
			select {
			case <-req.Context().Done():
				return false
			case <-time.After(r.delay):
			}
		}
		if !r.stream {
			r.buf.WriteString(p)
			continue
		}
		r.send(choice(map[string]any{"content": p}, nil))
	}
	return true
}

func (r *reply) toolCall(id, name string, args map[string]any) {
	a, _ := json.Marshal(args)
	call := map[string]any{"index": 0, "id": id, "type": "function",
		"function": map[string]any{"name": name, "arguments": string(a)}}
	if r.stream {
		r.send(choice(map[string]any{"role": "assistant", "tool_calls": []any{call}}, nil))
	} else {
		r.tool = call
	}
	r.finish("tool_calls")
}

func (r *reply) finish(reason string) {
	usage := map[string]any{"prompt_tokens": 30, "completion_tokens": 7, "total_tokens": 37}
	if r.stream {
		end := choice(map[string]any{}, reason)
		end["usage"] = usage
		r.send(end)
		fmt.Fprint(r.w, "data: [DONE]\n\n")
		if f, ok := r.w.(http.Flusher); ok {
			f.Flush()
		}
		return
	}
	msg := map[string]any{"role": "assistant", "content": r.buf.String()}
	if r.tool != nil {
		delete(r.tool, "index")
		msg["tool_calls"] = []any{r.tool}
		msg["content"] = nil
	}
	r.w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(r.w).Encode(map[string]any{
		"object": "chat.completion", "model": "gpt-4o-mini", "usage": usage,
		"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": reason}},
	})
}

// Text flattens an OpenAI message content (a string or an array of parts).
func Text(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var b strings.Builder
		for _, p := range c {
			if m, ok := p.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					b.WriteString(t)
				}
			}
		}
		return b.String()
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}

// toolOutput drops zot's "Tool output included…" preamble line.
func toolOutput(s string) string {
	if strings.HasPrefix(s, "Tool output") {
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			return s[i+1:]
		}
	}
	return s
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return truncate(s, 200)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
