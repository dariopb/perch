// Package zotrpc drives a `zot rpc` subprocess.
//
// `zot rpc` speaks newline-delimited JSON on stdin/stdout: commands go in,
// and responses (correlated by id) and stream events (no id) come out.
// One process serves one cwd, one model, one conversation.
//
// See https://github.com/patriceckhart/zot/blob/main/docs/rpc.md
package zotrpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"
)

// Event is one stream notification from zot (`text_delta`, `tool_call`, ...).
// Fields not used by a given type are zero.
type Event struct {
	Type                  string                     `json:"type"`
	RunID                 string                     `json:"run_id,omitempty"`
	Child                 *ChildChat                 `json:"child,omitempty"`
	ToolMeta              map[string]json.RawMessage `json:"tool_meta,omitempty"`
	UserMessage           json.RawMessage            `json:"user_message,omitempty"`
	MessageResources      map[string]MessageResource `json:"message_resources,omitempty"`
	MessageTurnID         string                     `json:"message_turn_id,omitempty"`
	MessageConversationID string                     `json:"message_conversation_id,omitempty"`
	HistoryArchived       bool                       `json:"history_archived,omitempty"`
	HistoryBefore         uint64                     `json:"history_before,omitempty"`
	HistoryFloor          uint64                     `json:"history_floor,omitempty"`
	HistoryMore           bool                       `json:"history_more,omitempty"`
	ArchiveReset          uint64                     `json:"archive_reset,omitempty"`

	// text_delta, reasoning_delta, tool_use_args
	Delta string `json:"delta,omitempty"`

	// tool_use_start, tool_call, tool_progress, tool_result, tool_use_end
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name,omitempty"`
	Args json.RawMessage `json:"args,omitempty"`
	Text string          `json:"text,omitempty"`

	// Continuous tool_progress replaces the latest bounded contribution, rather
	// than appending a delta. Empty Text clears that source. ID is the parent
	// call when nested; ProgressSource identifies the original call/task.
	ProgressSnapshot bool   `json:"progress_snapshot,omitempty"`
	ProgressSource   string `json:"progress_source,omitempty"`

	// activity uses Text as a descriptive status; empty Text clears it.

	// tool_result
	IsError bool `json:"is_error,omitempty"`
	// tool_result, user_message, assistant_message
	Content []ContentBlock `json:"content,omitempty"`

	// turn_start
	Step int `json:"step,omitempty"`

	// turn_end
	Stop  string `json:"stop,omitempty"`
	Error string `json:"error,omitempty"`

	// error
	Message string `json:"message,omitempty"`

	// UsageID identifies an immutable ledger row or a replaceable child total.
	UsageID         string      `json:"usage_id,omitempty"`
	UsageSnapshot   bool        `json:"usage_snapshot,omitempty"`
	UsageStatus     string      `json:"usage_status,omitempty"`
	UsageIncomplete bool        `json:"usage_incomplete,omitempty"`
	UsageModel      string      `json:"usage_model,omitempty"`
	Unknown         int         `json:"unknown,omitempty"`
	ContextTokens   *int64      `json:"context_tokens,omitempty"`
	Accounting      *Accounting `json:"accounting,omitempty"`

	// usage
	Input      int64   `json:"input,omitempty"`
	Output     int64   `json:"output,omitempty"`
	CacheRead  int64   `json:"cache_read,omitempty"`
	CacheWrite int64   `json:"cache_write,omitempty"`
	CostUSD    float64 `json:"cost_usd,omitempty"`
	Auxiliary  bool    `json:"auxiliary,omitempty"`
	Reasoning  *int64  `json:"reasoning,omitempty"`
	Cumulative *Usage  `json:"cumulative,omitempty"`
	Summary    string  `json:"summary,omitempty"` // compact_done
	Raw        []byte  `json:"-"`
	// State carries authoritative continuous conversation configuration updates.
	State *State `json:"state,omitempty"`
}

func afterSeconds(n int) <-chan time.Time { return time.After(time.Duration(n) * time.Second) }

// Usage is zot's token/cost accounting.
type Usage struct {
	Input     int64   `json:"input"`
	Output    int64   `json:"output"`
	CacheRead int64   `json:"cache_read"`
	CostUSD   float64 `json:"cost_usd"`
}

// ContentBlock is one block of a zot message or tool result.
type ContentBlock struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	MimeType string          `json:"mime_type,omitempty"`
	Bytes    int64           `json:"bytes,omitempty"`
	ID       string          `json:"id,omitempty"`
	Name     string          `json:"name,omitempty"`
	Args     json.RawMessage `json:"args,omitempty"`
	CallID   string          `json:"call_id,omitempty"`
	IsError  bool            `json:"is_error,omitempty"`
	Content  []ContentBlock  `json:"content,omitempty"`
}

// Model is one entry of `get_models`.
type Model struct {
	ID             string   `json:"id"`
	Provider       string   `json:"provider"`
	ContextWindow  int64    `json:"context_window"`
	MaxOutput      int64    `json:"max_output"`
	Reasoning      bool     `json:"reasoning"`
	DisplayName    string   `json:"display_name,omitempty"`
	Input          []string `json:"input,omitempty"`
	SupportsVision *bool    `json:"supports_vision,omitempty"`
}

// State is the `get_state` snapshot.
type State struct {
	Revision     uint64 `json:"revision,omitempty"`
	Provider     string `json:"provider"`
	Model        string `json:"model"`
	Reasoning    string `json:"reasoning"`
	CWD          string `json:"cwd"`
	MessageCount int    `json:"message_count"`
	Busy         bool   `json:"busy"`
}

// Image is an inline image for `prompt`. Data is raw bytes; encoding/json
// base64-encodes it, which is what zot expects.
type Image struct {
	MimeType string `json:"mime_type"`
	Data     []byte `json:"data"`
}

type response struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Command string          `json:"command"`
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data"`
	Error   string          `json:"error"`
}

// Options configures how the subprocess is launched.
type Options struct {
	// Binary is the zot executable. Defaults to "zot".
	Binary string
	// CWD is the working directory the agent operates on.
	CWD string
	// Args are extra flags passed after `rpc` (e.g. --provider, --model).
	Args []string
	// Env is extra environment (KEY=VALUE).
	Env []string
	// Stderr receives the subprocess' stderr. Defaults to os.Stderr.
	Stderr io.Writer
}

// Client is a live `zot rpc` process.
type Client struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	writeM sync.Mutex

	mu      sync.Mutex
	nextID  int
	pending map[string]chan response
	closed  bool
	exitErr error

	events chan Event
	done   chan struct{}
}

// Start launches `zot rpc` and begins reading its output.
func Start(opts Options) (*Client, error) {
	bin := opts.Binary
	if bin == "" {
		bin = "zot"
	}
	args := append([]string{"rpc"}, opts.Args...)
	if opts.CWD != "" {
		args = append(args, "--cwd", opts.CWD)
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = opts.CWD
	cmd.Env = append(os.Environ(), opts.Env...)
	if opts.Stderr != nil {
		cmd.Stderr = opts.Stderr
	} else {
		cmd.Stderr = os.Stderr
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", bin, err)
	}
	c := &Client{
		cmd:     cmd,
		stdin:   stdin,
		pending: map[string]chan response{},
		events:  make(chan Event, 1024),
		done:    make(chan struct{}),
	}
	go c.readLoop(stdout)
	return c, nil
}

// Events returns the stream of zot events. It is closed when the process exits.
func (c *Client) Events() <-chan Event { return c.events }

// Done is closed when the process has exited.
func (c *Client) Done() <-chan struct{} { return c.done }

// Err reports why the process exited, once Done is closed.
func (c *Client) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.exitErr
}

func (c *Client) readLoop(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 64*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var head struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(line, &head); err != nil {
			continue
		}
		if head.Type == "response" {
			var resp response
			if err := json.Unmarshal(line, &resp); err != nil {
				continue
			}
			c.mu.Lock()
			ch := c.pending[resp.ID]
			delete(c.pending, resp.ID)
			c.mu.Unlock()
			if ch != nil {
				ch <- resp
			}
			continue
		}
		var ev Event
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		ev.Raw = append([]byte(nil), line...)
		c.events <- ev
	}
	err := c.cmd.Wait()
	if err == nil {
		err = errors.New("zot rpc exited")
	}
	c.mu.Lock()
	c.closed = true
	c.exitErr = err
	for id, ch := range c.pending {
		delete(c.pending, id)
		ch <- response{ID: id, Success: false, Error: err.Error()}
	}
	c.mu.Unlock()
	close(c.events)
	close(c.done)
}

// Call sends a command and waits for its response. The returned data is the
// response's `data` field.
func (c *Client) Call(ctx context.Context, cmd string, fields map[string]any) (json.RawMessage, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errors.New("zot rpc is not running")
	}
	c.nextID++
	id := "b" + strconv.Itoa(c.nextID)
	ch := make(chan response, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	frame := map[string]any{"id": id, "type": cmd}
	for k, v := range fields {
		frame[k] = v
	}
	b, err := json.Marshal(frame)
	if err != nil {
		return nil, err
	}
	c.writeM.Lock()
	_, err = c.stdin.Write(append(b, '\n'))
	c.writeM.Unlock()
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, fmt.Errorf("write %s: %w", cmd, err)
	}
	select {
	case resp := <-ch:
		if !resp.Success {
			return nil, fmt.Errorf("zot %s: %s", cmd, resp.Error)
		}
		return resp.Data, nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, ctx.Err()
	}
}

// Hello authenticates when ZOTCORE_RPC_TOKEN is set; harmless otherwise.
func (c *Client) Hello(ctx context.Context, token string) error {
	f := map[string]any{}
	if token != "" {
		f["token"] = token
	}
	_, err := c.Call(ctx, "hello", f)
	return err
}

// Prompt starts a turn. It returns once zot has accepted the prompt; the
// turn's events follow on Events() and end with a `done` event.
func (c *Client) Prompt(ctx context.Context, message string, images []Image) error {
	f := map[string]any{"message": message}
	if len(images) > 0 {
		f["images"] = images
	}
	_, err := c.Call(ctx, "prompt", f)
	return err
}

// Abort cancels the active prompt.
func (c *Client) Abort(ctx context.Context) error {
	_, err := c.Call(ctx, "abort", nil)
	return err
}

// SetModel switches the model within the current provider.
func (c *Client) SetModel(ctx context.Context, model string) error {
	_, err := c.Call(ctx, "set_model", map[string]any{"model": model})
	return err
}

// SetReasoning sets the reasoning level (off|minimum|low|medium|high|xhigh|max).
func (c *Client) SetReasoning(ctx context.Context, level string) error {
	_, err := c.Call(ctx, "set_reasoning", map[string]any{"reasoning": level})
	return err
}

// GetState returns the runtime snapshot.
func (c *Client) GetState(ctx context.Context) (State, error) {
	var s State
	data, err := c.Call(ctx, "get_state", nil)
	if err != nil {
		return s, err
	}
	err = json.Unmarshal(data, &s)
	return s, err
}

// GetModels lists the models of the current provider.
func (c *Client) GetModels(ctx context.Context) ([]Model, error) {
	data, err := c.Call(ctx, "get_models", nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Models []Model `json:"models"`
	}
	err = json.Unmarshal(data, &out)
	return out.Models, err
}

// Close ends the process by closing stdin (zot exits when stdin closes),
// killing it if it does not exit promptly.
func (c *Client) Close() {
	c.writeM.Lock()
	_ = c.stdin.Close()
	c.writeM.Unlock()
	go func() {
		select {
		case <-c.done:
		case <-afterSeconds(5):
			if c.cmd.Process != nil {
				_ = c.cmd.Process.Kill()
			}
		}
	}()
}
