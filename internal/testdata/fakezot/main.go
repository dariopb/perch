// fakezot imitates `zot rpc` for tests, using the same NDJSON frames as
// zot's packages/agent/rpc.go and modes/json.go. Prompt text selects a script:
//
//	contains "slow"  – streams slowly so a test can cancel it
//	contains "fail"  – ends with an error event
//	contains "crash" – exits mid-turn
//	otherwise        – text, a bash tool call with progress, more text
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

var (
	mu        sync.Mutex
	out       = bufio.NewWriter(os.Stdout)
	model     = "fake-large"
	reasoning = ""
	cancel    chan struct{}
	turnMu    sync.Mutex
)

func write(v map[string]any) {
	b, _ := json.Marshal(v)
	mu.Lock()
	out.Write(b)
	out.WriteByte('\n')
	out.Flush()
	mu.Unlock()
}

func respond(id, cmd string, data any) {
	f := map[string]any{"type": "response", "command": cmd, "success": true}
	if id != "" {
		f["id"] = id
	}
	if data != nil {
		f["data"] = data
	}
	write(f)
}

func fail(id, cmd, msg string) {
	write(map[string]any{"type": "response", "id": id, "command": cmd, "success": false, "error": msg})
}

// Both transports advertise the same input metadata: large accepts images,
// small is explicitly text-only. Keep this separate from prompt scripting.
func fakeModels() []map[string]any {
	return []map[string]any{
		{"id": "fake-large", "display_name": "Fake Large", "provider": "fakeprov", "context_window": 200000, "max_output": 8192, "reasoning": true, "input": []string{"text", "image"}, "supports_vision": true},
		{"id": "fake-small", "display_name": "Fake Small", "provider": "fakeprov", "context_window": 100000, "max_output": 4096, "reasoning": false, "input": []string{"text"}, "supports_vision": false},
	}
}

func main() {
	if len(os.Args) >= 3 && os.Args[1] == "continuous" && os.Args[2] == "serve" {
		serveContinuous()
		return
	}
	if len(os.Args) < 2 || os.Args[1] != "rpc" {
		fmt.Fprintln(os.Stderr, "fakezot: expected rpc or continuous serve")
		os.Exit(2)
	}
	if lf := os.Getenv("FAKEZOT_ARGS_LOG"); lf != "" {
		f, _ := os.OpenFile(lf, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		fmt.Fprintln(f, strings.Join(os.Args[1:], " "))
		cwd, _ := os.Getwd()
		fmt.Fprintln(f, "cwd:", cwd)
		f.Close()
	}
	token := os.Getenv("ZOTCORE_RPC_TOKEN")
	authed := token == ""
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64<<10), 64<<20)
	var wg sync.WaitGroup
	for sc.Scan() {
		var req map[string]any
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		id, _ := req["id"].(string)
		cmd, _ := req["type"].(string)
		if !authed {
			if cmd != "hello" || req["token"] != token {
				fail(id, cmd, "auth required: send hello with token first")
				os.Exit(1)
			}
			authed = true
		}
		switch cmd {
		case "hello":
			respond(id, cmd, map[string]any{"protocol_version": 1, "version": "fake", "provider": "fakeprov", "model": model})
		case "get_state":
			respond(id, cmd, map[string]any{"provider": "fakeprov", "model": model, "reasoning": reasoning, "cwd": ".", "message_count": 0, "busy": false})
		case "get_models":
			respond(id, cmd, map[string]any{"models": fakeModels()})
		case "set_model":
			model, _ = req["model"].(string)
			respond(id, cmd, map[string]any{"model": model})
		case "set_reasoning":
			reasoning, _ = req["reasoning"].(string)
			respond(id, cmd, map[string]any{"reasoning": reasoning})
		case "abort":
			mu.Lock()
			if cancel != nil {
				close(cancel)
				cancel = nil
			}
			mu.Unlock()
			respond(id, cmd, nil)
		case "prompt":
			msg, _ := req["message"].(string)
			imgs, _ := req["images"].([]any)
			wg.Add(1)
			go func() { defer wg.Done(); runPrompt(id, msg, len(imgs)) }()
		case "ping":
			respond(id, cmd, map[string]any{"pong": true})
		default:
			fail(id, cmd, "unknown command")
		}
	}
	wg.Wait()
}

func runPrompt(id, msg string, images int) {
	turnMu.Lock()
	defer turnMu.Unlock()
	c := make(chan struct{})
	mu.Lock()
	cancel = c
	mu.Unlock()
	respond(id, "prompt", map[string]any{"started": true})
	aborted := func() bool {
		select {
		case <-c:
			return true
		default:
			return false
		}
	}
	sleep := func(d time.Duration) bool {
		select {
		case <-c:
			return false
		case <-time.After(d):
			return true
		}
	}
	end := func(stop string) {
		write(map[string]any{"type": "turn_end", "stop": stop})
		write(map[string]any{"type": "done"})
	}
	write(map[string]any{"type": "turn_start", "step": 1})
	write(map[string]any{"type": "user_message", "content": []map[string]any{{"type": "text", "text": msg}}, "time": time.Now()})
	write(map[string]any{"type": "assistant_start"})

	switch {
	case strings.Contains(msg, "change-files"):
		// Exercise filesystem tracking independently of tool event names.
		os.WriteFile("README.md", []byte("# changed\n"), 0o644)
		os.WriteFile("new # %.txt", []byte{}, 0o644)
		os.Remove("deleted.txt")
		if strings.Contains(msg, "crash") {
			os.Exit(3)
		}
		if strings.Contains(msg, "slow") {
			write(map[string]any{"type": "text_delta", "delta": "files changed"})
			if !sleep(4 * time.Second) {
				end("aborted")
				return
			}
		}
		end("end_turn")
		return
	case strings.Contains(msg, "slow"):
		for i := 0; i < 200; i++ {
			if !sleep(20 * time.Millisecond) {
				end("aborted")
				return
			}
			write(map[string]any{"type": "text_delta", "delta": fmt.Sprintf("tick %d ", i)})
		}
		end("end_turn")
		return
	case strings.Contains(msg, "fail"):
		write(map[string]any{"type": "text_delta", "delta": "Trying… "})
		write(map[string]any{"type": "turn_end", "stop": "error", "error": "provider exploded"})
		write(map[string]any{"type": "error", "message": "provider exploded"})
		write(map[string]any{"type": "done"})
		return
	case strings.Contains(msg, "crash"):
		write(map[string]any{"type": "text_delta", "delta": "about to crash"})
		os.Exit(3)
	}

	write(map[string]any{"type": "reasoning_delta", "delta": "Let me look. "})
	for _, d := range []string{"Hello", ", ", "I'll ", "check ", "the repo."} {
		write(map[string]any{"type": "text_delta", "delta": d})
	}
	if images > 0 {
		write(map[string]any{"type": "text_delta", "delta": fmt.Sprintf(" (saw %d image)", images)})
	}
	write(map[string]any{"type": "tool_use_start", "id": "call_1", "name": "bash"})
	write(map[string]any{"type": "tool_use_args", "id": "call_1", "delta": `{"command":`})
	write(map[string]any{"type": "tool_use_args", "id": "call_1", "delta": `"ls -la"}`})
	write(map[string]any{"type": "tool_use_end", "id": "call_1"})
	write(map[string]any{"type": "usage", "input": 100, "output": 20, "reasoning": nil, "cache_read": 5, "cache_write": 0, "cost_usd": 0.001,
		"cumulative": map[string]any{"input": 100, "output": 20, "cache_read": 5, "cache_write": 0, "cost_usd": 0.001}})
	write(map[string]any{"type": "turn_end", "stop": "tool_use"})
	write(map[string]any{"type": "tool_call", "id": "call_1", "name": "bash", "args": map[string]any{"command": "ls -la"}})
	write(map[string]any{"type": "tool_progress", "id": "call_1", "text": "total 8"})
	if aborted() {
		end("aborted")
		return
	}
	write(map[string]any{"type": "tool_result", "id": "call_1", "is_error": false,
		"content": []map[string]any{{"type": "text", "text": "total 8\nREADME.md"}}})
	write(map[string]any{"type": "turn_start", "step": 2})
	write(map[string]any{"type": "assistant_start"})
	write(map[string]any{"type": "text_delta", "delta": "Done: there is a README."})
	write(map[string]any{"type": "usage", "input": 150, "output": 10, "reasoning": nil, "cache_read": 0, "cache_write": 0, "cost_usd": 0.001,
		"cumulative": map[string]any{"input": 250, "output": 30, "cache_read": 5, "cache_write": 0, "cost_usd": 0.002}})
	write(map[string]any{"type": "assistant_message", "content": []map[string]any{{"type": "text", "text": "Done: there is a README."}}, "time": time.Now()})
	end("end_turn")
}
