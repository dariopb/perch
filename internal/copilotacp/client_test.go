package copilotacp

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
)

type recordingInput struct {
	mu       sync.Mutex
	writes   [][]byte
	callback func([]byte)
}

func (r *recordingInput) Write(b []byte) (int, error) {
	r.mu.Lock()
	r.writes = append(r.writes, append([]byte(nil), b...))
	r.mu.Unlock()
	if r.callback != nil {
		r.callback(b)
	}
	return len(b), nil
}
func (*recordingInput) Close() error { return nil }
func TestCancelledAdmissionDoesNotWriteOrAbandonDrain(t *testing.T) {
	input := &recordingInput{}
	c := &Client{input: input, ctx: context.Background(), done: make(chan struct{}), pending: map[string]chan response{}}
	admission, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.CallAdmitted(context.Background(), admission, "session/prompt", map[string]string{"text": "do not send"}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	if len(input.writes) != 0 || len(c.pending) != 0 {
		t.Fatal("cancelled prompt reached agent or leaked waiter")
	}
	input.callback = func(b []byte) {
		var f frame
		_ = json.Unmarshal(b, &f)
		c.mu.Lock()
		ch := c.pending[string(f.ID)]
		c.mu.Unlock()
		ch <- response{result: json.RawMessage(`{"ok":true}`)}
	}
	var out struct {
		OK bool `json:"ok"`
	}
	if err := c.Call(context.Background(), "test", map[string]string{}, &out); err != nil || !out.OK {
		t.Fatalf("response routing: %v %+v", err, out)
	}
}
func TestRejectControllerArguments(t *testing.T) {
	for _, arg := range []string{"--port=1", "--stdio", "--ahp", "--server", "--host-ahp", "--managed-server", "--host-directory=/tmp", "--prompt=hello", "-phello", "-C/tmp", "-rprevious", "--", "--help"} {
		if ValidateArgs([]string{arg}) == nil {
			t.Errorf("accepted %s", arg)
		}
	}
	if err := ValidateArgs([]string{"--model=example", "--effort=high", "--available-tools=bash,view"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Start(ctx, Options{Binary: "must-not-launch"}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("started cancelled process: %v", err)
	}
}
