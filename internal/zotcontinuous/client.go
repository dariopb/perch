// Package zotcontinuous connects to zot's experimental continuous host protocol.
// It deliberately implements the wire protocol without importing zot's runtime.
package zotcontinuous

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

type Options struct {
	Zot                                             zotrpc.Options
	Endpoint, Token, TLSCA, Conversation, Workspace string
	// Store keeps an owned host's data across Close; empty uses a temporary store.
	// The socket always lives in a separate temporary runtime directory.
	Store string
	// ParallelTools is an explicit conversation policy; nil preserves the host
	// setting. The bridge sets it for managed sessions only.
	ParallelTools *bool
	// MessageStoreDir stores bridge-only attachment metadata, not zot runtime
	// records. External attachments require a stable explicit directory.
	MessageStoreDir string
	probe           bool
}

type response struct {
	Type, ID, Method string
	Success          bool
	Data             json.RawMessage
	Error, Code      string
}

type ProtocolError struct{ Method, Code, Message string }

func (e *ProtocolError) Error() string {
	return fmt.Sprintf("continuous %s: %s (%s)", e.Method, e.Message, e.Code)
}

type Client struct {
	conn                   net.Conn
	writeMu                sync.Mutex
	mu                     sync.Mutex
	pending                map[string]chan response
	next                   int
	err                    error
	events                 chan zotrpc.Event
	frames                 chan json.RawMessage
	historyRequests        chan Snapshot
	done                   chan struct{}
	closeOnce              sync.Once
	cmd                    *exec.Cmd
	processDone            chan struct{}
	runtimeDir             string
	endpoint, conversation string
	initial                Snapshot
	watch                  string
	ownRequests            map[string]bool
	parallelTools          *bool
	messages               *messageStore
}

// Open either connects to an external endpoint or starts a private, owned host.
func Open(ctx context.Context, opts Options) (*Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c := &Client{pending: map[string]chan response{}, events: make(chan zotrpc.Event, 4096), frames: make(chan json.RawMessage, 1024), historyRequests: make(chan Snapshot, 8), done: make(chan struct{}), ownRequests: map[string]bool{}}
	c.endpoint = opts.Endpoint
	if opts.ParallelTools != nil && !opts.probe {
		value := *opts.ParallelTools
		c.parallelTools = &value
	}
	if opts.Endpoint != "" && opts.Store != "" {
		return nil, errors.New("a managed store cannot be used with an external endpoint")
	}
	if c.endpoint == "" {
		store := opts.Store
		if store != "" {
			var err error
			store, err = filepath.Abs(store)
			if err != nil {
				return nil, err
			}
			if err := os.MkdirAll(store, 0o700); err != nil {
				return nil, err
			}
			fi, err := os.Lstat(store)
			if err != nil {
				return nil, err
			}
			if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
				return nil, errors.New("managed store must be a directory, not a symlink")
			}
			if err := os.Chmod(store, 0o700); err != nil {
				return nil, err
			}
		}
		dir, err := os.MkdirTemp("", "zot-ahp-host-*")
		if err != nil {
			return nil, err
		}
		c.runtimeDir = dir
		if store == "" {
			store = dir
		}
		c.endpoint = filepath.Join(dir, "host.sock")
		bin := opts.Zot.Binary
		if bin == "" {
			bin = "zot"
		}
		args := append([]string{"continuous", "serve", "--store", store, "--socket", c.endpoint}, opts.Zot.Args...)
		if opts.Zot.CWD != "" {
			args = append(args, "--cwd", opts.Zot.CWD)
		}
		c.cmd = exec.Command(bin, args...)
		c.cmd.Dir = opts.Zot.CWD
		c.cmd.Env = append(os.Environ(), opts.Zot.Env...)
		c.cmd.Stderr = opts.Zot.Stderr
		if c.cmd.Stderr == nil {
			c.cmd.Stderr = os.Stderr
		}
		c.cmd.Stdout = c.cmd.Stderr
		parentDeath(c.cmd)
		if err := c.cmd.Start(); err != nil {
			os.RemoveAll(dir)
			return nil, err
		}
		c.processDone = make(chan struct{})
		go func() { _ = c.cmd.Wait(); close(c.processDone) }()
	}
	cleanup := func(err error) (*Client, error) { c.stopProcess(); return nil, err }
	var tlsConfig *tls.Config
	if opts.TLSCA != "" {
		pem, err := os.ReadFile(opts.TLSCA)
		if err != nil {
			return cleanup(err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return cleanup(errors.New("endpoint TLS CA contains no certificates"))
		}
		tlsConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}
	}
	for {
		var err error
		c.conn, err = dial(ctx, c.endpoint, tlsConfig)
		if err == nil {
			break
		}
		if c.cmd == nil {
			return cleanup(err)
		}
		select {
		case <-ctx.Done():
			return cleanup(ctx.Err())
		case <-c.processDone:
			return cleanup(errors.New("zot continuous serve exited before its socket was ready"))
		case <-time.After(25 * time.Millisecond):
		}
	}
	go c.readLoop()
	fail := func(err error) (*Client, error) { c.Close(); <-c.done; return nil, err }
	if opts.Token != "" {
		if _, err := c.call(ctx, "hello", map[string]any{"token": opts.Token}); err != nil {
			return fail(err)
		}
	}
	messageDir := opts.MessageStoreDir
	if messageDir == "" && c.cmd != nil {
		if opts.Store != "" {
			messageDir = filepath.Join(opts.Store, "ahp-messages")
		} else {
			messageDir = filepath.Join(c.runtimeDir, "ahp-messages")
		}
	}
	c.messages = newMessageStore(messageDir)
	c.conversation = opts.Conversation
	if opts.probe && opts.Endpoint != "" && c.conversation == "" {
		go c.projectLoop(Snapshot{})
		return c, nil
	}
	if c.conversation == "" {
		workspace := opts.Workspace
		if workspace == "" {
			workspace = "main"
		}
		data, err := c.call(ctx, "conversation.create", map[string]any{"workspace": workspace})
		if err != nil {
			return fail(err)
		}
		var conv Conversation
		if err := json.Unmarshal(data, &conv); err != nil {
			return fail(err)
		}
		c.conversation = conv.ID
	}
	if c.conversation == "" {
		return fail(errors.New("continuous host returned an empty conversation ID"))
	}
	snap, err := c.snapshot(ctx)
	if err != nil {
		return fail(err)
	}
	if c.parallelTools != nil && snap.Chain == nil {
		if err := c.applyParallelTools(ctx, snap); err != nil {
			return fail(err)
		}
		snap, err = c.snapshot(ctx)
		if err != nil {
			return fail(err)
		}
	}
	if err := c.prepareHistory(ctx, &snap); err != nil {
		return fail(err)
	}
	if err := c.hydrateMessages(ctx, &snap); err != nil {
		return fail(err)
	}
	c.initial = snap
	// Register the watch before returning, so no fast answer or other client's
	// prompt can fall between the snapshot and event observation.
	if !opts.probe {
		if err := c.startWatch(ctx, snap.Revision); err != nil {
			return fail(err)
		}
	}
	go c.projectLoop(snap)
	return c, nil
}

func dial(ctx context.Context, endpoint string, config *tls.Config) (net.Conn, error) {
	local := filepath.IsAbs(endpoint) || strings.HasPrefix(endpoint, ".") || !strings.Contains(endpoint, ":")
	if local {
		return (&net.Dialer{}).DialContext(ctx, "unix", endpoint)
	}
	if config != nil {
		return (&tls.Dialer{NetDialer: &net.Dialer{}, Config: config}).DialContext(ctx, "tcp", endpoint)
	}
	host, _, err := net.SplitHostPort(endpoint)
	if err != nil {
		return nil, err
	}
	ip := net.ParseIP(host)
	if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, errors.New("non-loopback continuous endpoints require --endpoint-tls-ca")
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", endpoint)
}

func (c *Client) stopProcess() {
	if c.cmd == nil {
		return
	}
	_ = c.cmd.Process.Signal(os.Interrupt)
	select {
	case <-c.processDone:
	case <-time.After(3 * time.Second):
		_ = c.cmd.Process.Kill()
		<-c.processDone
	}
	_ = os.RemoveAll(c.runtimeDir)
}

// Close detaches external connections. Only an owned host is terminated.
func (c *Client) Close() {
	c.closeOnce.Do(func() {
		if c.conn != nil {
			_ = c.conn.Close()
		}
	})
}
func (c *Client) Events() <-chan zotrpc.Event         { return c.events }
func (c *Client) Done() <-chan struct{}               { return c.done }
func (c *Client) Err() error                          { c.mu.Lock(); defer c.mu.Unlock(); return c.err }
func (c *Client) Endpoint() string                    { return c.endpoint }
func (c *Client) ConversationID() string              { return c.conversation }
func (c *Client) Initial() Snapshot                   { return c.initial }
func (c *Client) Hello(context.Context, string) error { return nil }

func (c *Client) readLoop() {
	defer func() {
		c.Close()
		c.stopProcess()
		c.mu.Lock()
		if c.err == nil {
			c.err = io.EOF
		}
		for id, ch := range c.pending {
			ch <- response{Error: c.err.Error()}
			delete(c.pending, id)
		}
		c.mu.Unlock()
		close(c.frames)
		close(c.done)
	}()
	sc := bufio.NewScanner(c.conn)
	sc.Buffer(make([]byte, 65536), 64<<20)
	for sc.Scan() {
		raw := append(json.RawMessage(nil), sc.Bytes()...)
		var r response
		if json.Unmarshal(raw, &r) != nil {
			continue
		}
		if r.Type == "response" {
			c.mu.Lock()
			ch := c.pending[r.ID]
			delete(c.pending, r.ID)
			c.mu.Unlock()
			if ch != nil {
				ch <- r
				continue
			}
			if r.Success {
				continue
			}
		}
		select {
		case c.frames <- raw:
		default:
			c.mu.Lock()
			c.err = errors.New("continuous watch overflow; reconnect to reload history")
			c.mu.Unlock()
			return
		}
	}
	c.mu.Lock()
	c.err = sc.Err()
	c.mu.Unlock()
}

func (c *Client) request(ctx context.Context, method string, params any) (json.RawMessage, string, error) {
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return nil, "", err
	}
	c.next++
	id := fmt.Sprintf("ahp-%d", c.next)
	ch := make(chan response, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.pending, id); c.mu.Unlock() }()
	data, err := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err != nil {
		return nil, id, err
	}
	c.writeMu.Lock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err = c.conn.Write(append(data, '\n'))
	c.writeMu.Unlock()
	if err != nil {
		return nil, id, err
	}
	select {
	case r := <-ch:
		if !r.Success {
			return nil, id, &ProtocolError{Method: method, Message: r.Error, Code: r.Code}
		}
		return r.Data, id, nil
	case <-ctx.Done():
		return nil, id, ctx.Err()
	case <-c.done:
		return nil, id, c.Err()
	}
}
func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	data, _, err := c.request(ctx, method, params)
	return data, err
}
func (c *Client) startWatch(ctx context.Context, after uint64) error {
	_, id, err := c.request(ctx, "conversation.watch", map[string]any{"id": c.conversation, "after": after, "live_partials": true})
	c.watch = id
	return err
}
func (c *Client) snapshot(ctx context.Context) (Snapshot, error) {
	var s Snapshot
	data, err := c.call(ctx, "conversation.snapshot", map[string]any{"id": c.conversation, "limit": 1000})
	if err == nil {
		err = json.Unmarshal(data, &s)
	}
	if err == nil && (s.Conversation.ID != c.conversation || s.Conversation.Config.All == nil) {
		err = errors.New("continuous host returned an invalid conversation snapshot")
	}
	return s, err
}
func (c *Client) GetState(ctx context.Context) (zotrpc.State, error) {
	s, err := c.snapshot(ctx)
	st := zotrpc.State{Provider: s.Conversation.Config.Provider, Model: s.Conversation.Config.Model, Reasoning: s.Conversation.Config.Reasoning, Revision: s.Conversation.Revision, MessageCount: len(s.Entries), Busy: s.Chain != nil || len(s.Queue) != 0}
	return st, err
}
func (c *Client) GetModels(ctx context.Context) ([]zotrpc.Model, error) {
	provider := c.initial.Conversation.Config.Provider
	if c.conversation != "" {
		st, err := c.GetState(ctx)
		if err != nil {
			return nil, err
		}
		provider = st.Provider
	}
	data, err := c.call(ctx, "model.list", map[string]any{"provider": provider})
	var res struct {
		Models []zotrpc.Model `json:"models"`
	}
	if err == nil {
		err = json.Unmarshal(data, &res)
	}
	return res.Models, err
}
func (c *Client) Prompt(ctx context.Context, message string, images []zotrpc.Image) error {
	return c.submitMessage(ctx, message, images, "")
}

// PromptPrepared uses the already durable AHP message identity; history never
// calls this method. Admission deduplication stays owned by the zot host.
func (c *Client) PromptPrepared(ctx context.Context, message string, images []zotrpc.Image, id string) error {
	if _, ok, err := c.messages.byRequest(c.conversation, id); err != nil || !ok {
		return errMessageMetadata
	}
	return c.submitMessage(ctx, message, images, id)
}
func (c *Client) submitMessage(ctx context.Context, message string, images []zotrpc.Image, id string) error {
	if err := c.ensureParallelTools(ctx); err != nil {
		return err
	}
	if id == "" {
		buf := make([]byte, 16)
		if _, err := rand.Read(buf); err != nil {
			return err
		}
		id = "zot-ahp-" + hex.EncodeToString(buf)
	}
	c.mu.Lock()
	c.ownRequests[id] = true
	c.mu.Unlock()
	data, err := c.call(ctx, "conversation.submit", map[string]any{"id": c.conversation, "content": message, "images": images, "request_id": id, "when_busy": "reject"})
	var rejection *ProtocolError
	if errors.As(err, &rejection) && rejection.Code != "" {
		c.mu.Lock()
		delete(c.ownRequests, id)
		c.mu.Unlock()
		switch rejection.Code {
		case "busy", "bad_request", "unauthorized", "forbidden", "not_found", "unsupported", "queue_full":
			_ = c.messages.discardUnadmitted(c.conversation, id)
		}
	}
	if err == nil {
		var sub struct{ ID string }
		if json.Unmarshal(data, &sub) == nil && sub.ID != "" {
			_ = c.messages.bind(c.conversation, id, sub.ID)
		}
	}
	// An unknown admission outcome is never automatically retried.
	return err
}
func (c *Client) Abort(ctx context.Context) error {
	_, err := c.call(ctx, "conversation.abort", map[string]any{"id": c.conversation})
	return err
}
func (c *Client) configure(ctx context.Context, key, value string) error {
	s, err := c.snapshot(ctx)
	if err != nil {
		return err
	}
	if s.Chain != nil {
		return errors.New("continuous conversation is busy")
	}
	config := s.Conversation.Config.All
	config[key] = value
	_, err = c.call(ctx, "conversation.configure", map[string]any{"id": c.conversation, "expected_revision": s.Conversation.Revision, "config": config})
	return err
}
func (c *Client) SetModel(ctx context.Context, model string) error {
	return c.configure(ctx, "model", model)
}
func (c *Client) SetReasoning(ctx context.Context, level string) error {
	return c.configure(ctx, "reasoning", level)
}

// Probe queries an existing host without creating a conversation, or queries
// a throwaway managed host. It never stops an externally owned host.
func Probe(ctx context.Context, opts Options) (zotrpc.State, []zotrpc.Model, error) {
	opts.probe = true
	opts.Store = "" // Managed probes are always disposable.
	c, err := Open(ctx, opts)
	if err != nil {
		return zotrpc.State{}, nil, err
	}
	defer func() { c.Close(); <-c.Done() }()
	models, err := c.GetModels(ctx)
	st := zotrpc.State{Provider: c.initial.Conversation.Config.Provider, Model: c.initial.Conversation.Config.Model, Reasoning: c.initial.Conversation.Config.Reasoning}
	if st.Provider == "" && len(models) > 0 {
		st.Provider = models[0].Provider
	}
	// A catalog is not the host's default model. Leave selection unset when
	// probing an external host without a specific conversation.
	return st, models, err
}
