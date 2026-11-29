package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

type contConn struct {
	conn    net.Conn
	mu      sync.Mutex
	watches map[string]string
}

func (c *contConn) write(v any) {
	raw, _ := json.Marshal(v)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.conn.Write(append(raw, '\n'))
}

type contConversation struct {
	id       string
	config   map[string]any
	entries  []map[string]any
	busy     bool
	cancel   chan struct{}
	revision uint64
}
type contServer struct {
	mu       sync.Mutex
	revision uint64
	convs    map[string]*contConversation
	clients  map[*contConn]bool
	commits  []map[string]any
}

func cop(key string, value any) map[string]any { return map[string]any{"key": key, "value": value} }
func (s *contServer) commit(ops ...map[string]any) {
	s.revision++
	cm := map[string]any{"revision": s.revision, "operations": ops}
	s.commits = append(s.commits, cm)
	for c := range s.clients {
		for id := range c.watches {
			c.write(map[string]any{"type": "commit", "watch_id": id, "commit": cm})
		}
	}
}
func (s *contServer) conversation(c *contConversation) map[string]any {
	return map[string]any{"id": c.id, "revision": c.revision, "config": c.config}
}
func (s *contServer) snapshot(c *contConversation) map[string]any {
	snap := map[string]any{"revision": s.revision, "conversation": s.conversation(c), "entries": c.entries}
	if c.busy {
		snap["chain"] = map[string]any{"run_id": "run"}
	}
	return snap
}
func (s *contServer) entry(c *contConversation, typ, content, sub string, msg any) map[string]any {
	e := map[string]any{"id": fmt.Sprintf("e-%d", len(c.entries)+1), "type": typ, "content": content, "submission_id": sub, "message": msg}
	c.entries = append(c.entries, e)
	return cop(fmt.Sprintf("entry/%s/%020d", c.id, len(c.entries)), e)
}
func serveContinuous() {
	socket := ""
	for i, a := range os.Args {
		if a == "--socket" && i+1 < len(os.Args) {
			socket = os.Args[i+1]
		}
	}
	if socket == "" {
		os.Exit(2)
	}
	if path := os.Getenv("FAKEZOT_ARGS_LOG"); path != "" {
		f, _ := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		fmt.Fprintln(f, strings.Join(os.Args[1:], " "))
		fmt.Fprintln(f, "pid:", os.Getpid())
		f.Close()
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	defer ln.Close()
	s := &contServer{convs: map[string]*contConversation{}, clients: map[*contConn]bool{}}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() { <-sig; ln.Close() }()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go s.serve(conn)
	}
}
func (s *contServer) serve(conn net.Conn) {
	c := &contConn{conn: conn, watches: map[string]string{}}
	s.mu.Lock()
	s.clients[c] = true
	s.mu.Unlock()
	defer func() { conn.Close(); s.mu.Lock(); delete(s.clients, c); s.mu.Unlock() }()
	authed := os.Getenv("FAKECONT_TOKEN") == ""
	sc := bufio.NewScanner(conn)
	for sc.Scan() {
		var req struct {
			ID, Method string
			Params     map[string]any
		}
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		p := req.Params
		s.mu.Lock()
		reply := func(data any) {
			c.write(map[string]any{"type": "response", "id": req.ID, "method": req.Method, "success": true, "data": data})
		}
		fail := func(err string) {
			c.write(map[string]any{"type": "response", "id": req.ID, "method": req.Method, "success": false, "error": err, "code": "busy"})
		}
		if req.Method == "hello" {
			authed = p["token"] == os.Getenv("FAKECONT_TOKEN")
			if authed {
				reply(map[string]any{})
			} else {
				fail("unauthorized")
			}
			s.mu.Unlock()
			continue
		}
		if !authed {
			fail("unauthorized")
			s.mu.Unlock()
			continue
		}
		id, _ := p["id"].(string)
		conv := s.convs[id]
		switch req.Method {
		case "model.list":
			reply(map[string]any{"provider": "fakeprov", "models": fakeModels()})
		case "conversation.create":
			workspace, _ := p["workspace"].(string)
			id = "conv-" + workspace
			conv = s.convs[id]
			if conv == nil {
				conv = &contConversation{id: id, config: map[string]any{"provider": "fakeprov", "model": "fake-large", "instructions": "keep me"}}
				s.convs[id] = conv
			}
			reply(s.conversation(conv))
		case "conversation.snapshot":
			if conv == nil {
				fail("not found")
			} else {
				reply(s.snapshot(conv))
			}
		case "conversation.watch":
			c.watches[req.ID] = id
			reply(map[string]any{"watch_id": req.ID})
			after, _ := p["after"].(float64)
			for _, cm := range s.commits {
				if cm["revision"].(uint64) > uint64(after) {
					c.write(map[string]any{"type": "commit", "watch_id": req.ID, "commit": cm})
				}
			}
		case "watch.cancel":
			watch, _ := p["watch_id"].(string)
			delete(c.watches, watch)
			reply(map[string]any{})
		case "conversation.configure":
			if conv.busy {
				fail("busy")
			} else {
				conv.config, _ = p["config"].(map[string]any)
				conv.revision++
				// Real hosts publish config changes to conversation watchers, even
				// when configuration happens before the first submitted turn.
				s.commit(cop("conversation/"+id, s.conversation(conv)))
				reply(s.conversation(conv))
			}
		case "conversation.abort":
			if conv.busy {
				close(conv.cancel)
				conv.busy = false
			}
			reply(map[string]any{})
		case "conversation.submit":
			if conv.busy {
				fail("busy")
				break
			}
			conv.busy = true
			conv.cancel = make(chan struct{})
			msg, _ := p["content"].(string)
			request, _ := p["request_id"].(string)
			sub := fmt.Sprintf("sub-%d", s.revision+1)
			s.commit(cop("submission/"+sub, map[string]any{"id": sub, "request_id": request, "state": "running"}), s.entry(conv, "user", msg, sub, nil), cop("chain/"+id, map[string]any{"run_id": sub}))
			// Deliberately emit admission before the response to exercise races.
			reply(map[string]any{"id": sub, "state": "running"})
			go s.run(conv, sub, request, msg, conv.cancel)
		default:
			fail("unknown method")
		}
		s.mu.Unlock()
	}
}
func (s *contServer) run(c *contConversation, sub, request, msg string, cancel <-chan struct{}) {
	partial := func(text string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.commit(cop("partial/"+c.id, map[string]any{"run_id": sub, "turn": 1, "attempt": 1, "text": text}))
	}
	partial("Hello")
	if strings.Contains(msg, "crash") {
		os.Exit(3)
	}
	if strings.Contains(msg, "slow") {
		select {
		case <-cancel:
		case <-time.After(4 * time.Second):
		}
	}
	if strings.Contains(msg, "change-files") {
		os.WriteFile("README.md", []byte("# changed\n"), 0o644)
		os.WriteFile("new # %.txt", nil, 0o644)
		os.Remove("deleted.txt")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state := "answered"
	select {
	case <-cancel:
		state = "aborted"
	default:
	}
	if strings.Contains(msg, "fail") {
		state = "failed"
	}
	s.commit(s.entry(c, "assistant", "", sub, map[string]any{"content": []map[string]any{{"text": "Hello from continuous."}, {"id": "call_1", "name": "bash", "arguments": map[string]any{"command": "ls"}}}}))
	s.commit(s.entry(c, "tool_result", "", sub, map[string]any{"content": []map[string]any{{"call_id": "call_1", "content": []map[string]any{{"text": "README.md"}}}}}))
	c.busy = false
	s.commit(cop("submission/"+sub, map[string]any{"id": sub, "request_id": request, "state": state}), map[string]any{"key": "chain/" + c.id, "delete": true})
}
