// Package copilotacp controls Copilot CLI directly over ACP NDJSON/stdio.
// It does not use the Copilot SDK, scrape the TUI, or authenticate the controller.
package copilotacp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const maxFrame = 32 << 20

type Options struct {
	Binary, CWD string
	Args, Env   []string
}
type Handler func(context.Context, string, json.RawMessage) (any, error)
type response struct {
	result json.RawMessage
	err    error
}
type frame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError is an upstream protocol error. Its message is not safe for clients.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("ACP error %d: %s", e.Code, e.Message) }

type Client struct {
	cmd     *exec.Cmd
	input   io.WriteCloser
	writeMu sync.Mutex
	mu      sync.Mutex
	next    uint64
	pending map[string]chan response
	done    chan struct{}
	ctx     context.Context
	cancel  context.CancelFunc
	handler Handler
	stop    sync.Once
	err     error
}

func Start(ctx context.Context, opts Options, handler Handler) (*Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ValidateArgs(opts.Args); err != nil {
		return nil, err
	}
	binary := opts.Binary
	if binary == "" {
		binary = "copilot"
	}
	// Lifetime and framing are bridge-owned. Agent settings are separate argv entries.
	cmd := exec.Command(binary, append([]string{"--acp", "--stdio"}, opts.Args...)...)
	parentDeath(cmd)
	cmd.Dir = opts.CWD
	if opts.Env != nil {
		cmd.Env = append(os.Environ(), opts.Env...)
	}
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		input.Close()
		return nil, err
	}
	// Protocol errors are public categories; upstream logs can contain credentials.
	cmd.Stderr = io.Discard
	if err = cmd.Start(); err != nil {
		input.Close()
		return nil, err
	}
	life, cancel := context.WithCancel(ctx)
	c := &Client{cmd: cmd, input: input, pending: map[string]chan response{}, done: make(chan struct{}), ctx: life, cancel: cancel, handler: handler}
	go func() {
		<-life.Done()
		_ = input.Close() // EOF asks the CLI to flush stores and stop orderly.
		select {
		case <-c.done:
		case <-time.After(2 * time.Second):
			_ = cmd.Process.Kill()
		}
	}()
	go c.read(output)
	return c, nil
}
func (c *Client) read(output io.Reader) {
	scanner := bufio.NewScanner(output)
	scanner.Buffer(make([]byte, 64<<10), maxFrame)
	var readErr error
	for scanner.Scan() {
		var f frame
		if err := json.Unmarshal(scanner.Bytes(), &f); err != nil || f.JSONRPC != "2.0" {
			readErr = errors.New("invalid ACP frame")
			break
		}
		if f.Method != "" {
			if len(f.ID) > 0 && string(f.ID) != "null" {
				go c.request(f)
			} else if c.handler != nil {
				// Notifications stay ordered. Request callbacks run independently so a
				// permission decision cannot block the reader or its prompt response.
				_, _ = c.handler(c.ctx, f.Method, f.Params)
			}
			continue
		}
		c.mu.Lock()
		ch := c.pending[string(f.ID)]
		delete(c.pending, string(f.ID))
		c.mu.Unlock()
		if ch != nil {
			r := response{result: f.Result}
			if f.Error != nil {
				r.err = f.Error
			}
			ch <- r
		}
	}
	if scanner.Err() != nil {
		readErr = scanner.Err()
	}
	c.cancel()
	waitErr := c.cmd.Wait()
	if readErr == nil {
		readErr = waitErr
	}
	if readErr == nil {
		readErr = io.EOF
	}
	c.mu.Lock()
	c.err = readErr
	for id, ch := range c.pending {
		ch <- response{err: readErr}
		delete(c.pending, id)
	}
	close(c.done)
	c.mu.Unlock()
}
func (c *Client) request(f frame) {
	var result any
	var err error
	if c.handler == nil {
		err = errors.New("unsupported ACP client request")
	} else {
		result, err = c.handler(c.ctx, f.Method, f.Params)
	}
	out := map[string]any{"jsonrpc": "2.0", "id": f.ID}
	if err != nil {
		out["error"] = RPCError{Code: -32601, Message: "Client request unavailable"}
	} else {
		out["result"] = result
	}
	_ = c.write(out)
}
func (c *Client) write(v any) error { return c.writeContext(c.ctx, v) }
func (c *Client) writeContext(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > maxFrame {
		return errors.New("ACP frame too large")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err = c.input.Write(append(b, '\n'))
	return err
}
func (c *Client) Call(ctx context.Context, method string, params any, out any) error {
	return c.CallAdmitted(ctx, ctx, method, params, out)
}

// CallAdmitted uses admission only for the serialized wire write, while ctx
// governs response draining. This orders prompt submission against cancellation.
func (c *Client) CallAdmitted(ctx, admission context.Context, method string, params any, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	select {
	case <-c.done:
		c.mu.Unlock()
		return io.EOF
	default:
	}
	c.next++
	id := fmt.Sprintf("%d", c.next)
	ch := make(chan response, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.pending, id); c.mu.Unlock() }()
	if err := c.writeContext(admission, map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id), "method": method, "params": params}); err != nil {
		return err
	}
	select {
	case r := <-ch:
		if r.err != nil {
			return r.err
		}
		if out == nil {
			return nil
		}
		return json.Unmarshal(r.result, out)
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return io.EOF
	}
}
func (c *Client) Notify(method string, params any) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}
func (c *Client) Done() <-chan struct{} { return c.done }
func (c *Client) Close()                { c.stop.Do(c.cancel); <-c.done }

// ValidateArgs prevents user arguments from changing the controller transport,
// starting a TUI/prompt, overriding per-session cwd, or exposing another host.
func ValidateArgs(args []string) error {
	for _, arg := range args {
		if len(arg) > 2 && (strings.HasPrefix(arg, "-p") || strings.HasPrefix(arg, "-i") || strings.HasPrefix(arg, "-C") || strings.HasPrefix(arg, "-r")) {
			return fmt.Errorf("short controller argument is bridge-owned: %s", arg[:2])
		}
		name := arg
		for i, ch := range arg {
			if ch == '=' {
				name = arg[:i]
				break
			}
		}
		switch name {
		case "--", "--acp", "--stdio", "--port", "--host", "--server", "--headless", "--host-ahp", "--ahp", "--connect", "--resume", "--continue", "--session-id", "--new-session-id", "--prompt", "-p", "--interactive", "-i", "-C", "--cwd", "--managed-server", "--ui-server", "--host-ahp-listen", "--host-ahp-token", "--host-ahp-disable-token", "--host-environment", "--environment", "--help", "-h", "--version", "-v", "-r", "--cloud", "--embedded-host", "--host-directory", "--auth-token-env":

			return fmt.Errorf("%s is bridge-owned or incompatible with ACP", name)
		}
	}
	return nil
}
