package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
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

// Only committed conversation state is durable. Runs, cancellations and
// watchers belong to the process and must not leave a restored host busy.
type contStoredConversation struct {
	ID       string           `json:"id"`
	Config   map[string]any   `json:"config"`
	Entries  []map[string]any `json:"entries"`
	Revision uint64           `json:"revision"`
}
type contStore struct {
	Revision      uint64                            `json:"revision"`
	Conversations map[string]contStoredConversation `json:"conversations"`
	Submissions   map[string]map[string]any         `json:"submissions,omitempty"`
}

type contServer struct {
	store       string
	mu          sync.Mutex
	revision    uint64
	convs       map[string]*contConversation
	clients     map[*contConn]bool
	commits     []map[string]any
	submissions map[string]map[string]any
}

func (s *contServer) load() error {
	if s.store == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(s.store, "fake-continuous.json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var saved contStore
	if err := json.Unmarshal(data, &saved); err != nil {
		return err
	}
	s.revision = saved.Revision
	s.submissions = saved.Submissions
	for id, c := range saved.Conversations {
		s.convs[id] = &contConversation{id: c.ID, config: c.Config, entries: c.Entries, revision: c.Revision}
	}
	return nil
}

// Called under s.mu, before publishing mutations or starting asynchronous work.
// In particular, the user entry is already on disk when a crash prompt exits.
func (s *contServer) save() {
	if s.store == "" {
		return
	}
	saved := contStore{Revision: s.revision, Conversations: map[string]contStoredConversation{}, Submissions: s.submissions}
	for id, c := range s.convs {
		saved.Conversations[id] = contStoredConversation{ID: c.id, Config: c.config, Entries: c.entries, Revision: c.revision}
	}
	data, err := json.Marshal(saved)
	if err == nil {
		err = os.MkdirAll(s.store, 0700)
	}
	if err == nil {
		var f *os.File
		f, err = os.CreateTemp(s.store, ".fake-continuous-*")
		if err == nil {
			defer os.Remove(f.Name())
			_, err = f.Write(data)
			if err == nil {
				err = f.Sync()
			}
			closeErr := f.Close()
			if err == nil {
				err = closeErr
			}
			if err == nil {
				err = os.Rename(f.Name(), filepath.Join(s.store, "fake-continuous.json"))
			}
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake continuous store:", err)
		os.Exit(2)
	}
}

func cop(key string, value any) map[string]any { return map[string]any{"key": key, "value": value} }
func (s *contServer) commit(ops ...map[string]any) {
	if s.submissions == nil {
		s.submissions = map[string]map[string]any{}
	}
	for _, op := range ops {
		key, _ := op["key"].(string)
		if strings.HasPrefix(key, "submission/") {
			if value, ok := op["value"].(map[string]any); ok {
				s.submissions[strings.TrimPrefix(key, "submission/")] = value
			}
		}
	}
	s.revision++
	s.save()
	cm := map[string]any{"revision": s.revision, "operations": ops}
	s.commits = append(s.commits, cm)
	for c := range s.clients {
		for id := range c.watches {
			c.write(map[string]any{"type": "commit", "watch_id": id, "commit": cm})
		}
	}
}
func (s *contServer) conversation(c *contConversation) map[string]any {
	return map[string]any{"id": c.id, "revision": c.revision, "entry_sequence": len(c.entries), "config": c.config}
}
func (s *contServer) snapshot(c *contConversation) map[string]any {
	snap := map[string]any{"revision": s.revision, "conversation": s.conversation(c), "entries": c.entries}
	if c.busy {
		sub := c.entries[len(c.entries)-1]["submission_id"]
		snap["chain"] = map[string]any{"conversation_id": c.id, "run_id": sub, "submissions": []any{sub}}
	}
	return snap
}
func (s *contServer) entry(c *contConversation, typ, content, sub string, msg any) map[string]any {
	e := map[string]any{"id": fmt.Sprintf("e-%d", len(c.entries)+1), "type": typ, "content": content, "submission_id": sub, "message": msg}
	c.entries = append(c.entries, e)
	return cop(fmt.Sprintf("entry/%s/%020d", c.id, len(c.entries)), e)
}
func serveContinuous() {
	socket, store := "", ""
	for i, a := range os.Args {
		if a == "--socket" && i+1 < len(os.Args) {
			socket = os.Args[i+1]
		}
		if a == "--store" && i+1 < len(os.Args) {
			store = os.Args[i+1]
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
	s := &contServer{store: store, convs: map[string]*contConversation{}, clients: map[*contConn]bool{}}
	if err := s.load(); err != nil {
		fmt.Fprintln(os.Stderr, "fake continuous store:", err)
		os.Exit(2)
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	defer ln.Close()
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
				s.save()
			}
			reply(s.conversation(conv))
		case "conversation.snapshot":
			if conv == nil {
				fail("not found")
			} else {
				snap := s.snapshot(conv)
				limit, _ := p["limit"].(float64)
				if limit > 0 && len(conv.entries) > int(limit) {
					snap["entries"] = conv.entries[len(conv.entries)-int(limit):]
					snap["more"] = true
				}
				reply(snap)
			}
		case "conversation.search":
			cid, _ := p["conversation_id"].(string)
			target := s.convs[cid]
			if target == nil {
				fail("not found")
				break
			}
			cursor, _ := p["cursor"].(map[string]any)
			after, _ := cursor["sequence"].(float64)
			limit, _ := p["limit"].(float64)
			if limit <= 0 {
				limit = 100
			}
			types := map[string]bool{}
			for _, value := range func() []any { v, _ := p["types"].([]any); return v }() {
				if typ, ok := value.(string); ok {
					types[typ] = true
				}
			}
			var hits []any
			more := false
			next := map[string]any{}
			for index, entry := range target.entries {
				seq := index + 1
				if float64(seq) <= after {
					continue
				}
				typ, _ := entry["type"].(string)
				if len(types) > 0 && !types[typ] || len(types) == 0 && typ == "context" {
					continue
				}
				if len(hits) >= int(limit) {
					more = true
					break
				}
				hits = append(hits, map[string]any{"owner": cid, "sequence": seq, "entry": entry})
				next = map[string]any{"owner": cid, "sequence": seq}
			}
			reply(map[string]any{"revision": s.revision, "hits": hits, "next": next, "more": more})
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
		case "conversation.reset":
			if conv == nil {
				fail("not found")
			} else if conv.busy {
				fail("busy")
			} else {
				s.commit(s.entry(conv, "reset", "reset", "", nil))
				reply(map[string]any{})
			}
		case "conversation.abort":
			if conv.busy {
				close(conv.cancel)
				conv.busy = false
			}
			reply(map[string]any{})
		case "submission.get":
			if value, ok := s.submissions[id]; ok {
				reply(value)
			} else {
				fail("not found")
			}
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
			entry := s.entry(conv, "user", msg, sub, nil)
			entry["value"].(map[string]any)["images"] = p["images"]
			s.commit(cop("submission/"+sub, map[string]any{"id": sub, "conversation_id": id, "request_id": request, "state": "running"}), entry, cop("chain/"+id, map[string]any{"conversation_id": id, "run_id": sub, "submissions": []string{sub}}))
			if path := os.Getenv("FAKECONT_SUBMIT_LOG"); path != "" {
				f, _ := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
				if f != nil {
					fmt.Fprintln(f, id, request)
					f.Close()
				}
			}
			// Deliberately emit admission before the response to exercise races.
			reply(map[string]any{"id": sub, "conversation_id": id, "state": "running"})
			go s.run(conv, sub, request, msg, conv.cancel)
		default:
			fail("unknown method")
		}
		s.mu.Unlock()
	}
}
func (s *contServer) run(c *contConversation, sub, request, msg string, cancel <-chan struct{}) {
	if strings.Contains(msg, "activity-progress") {
		s.runActivityProgress(c, sub, request)
		return
	}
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
	s.commit(cop("submission/"+sub, map[string]any{"id": sub, "conversation_id": c.id, "request_id": request, "state": state}), map[string]any{"key": "chain/" + c.id, "delete": true})
}

// Opt-in wire fixture: normal prompts retain the minimal persistence scenario.
// Every progress record is owned by a real task; nested calls are not committed
// conversation tools and must render in the committed parent's card.
func (s *contServer) runActivityProgress(c *contConversation, sub, request string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	generation, tool, child, foreign := sub+"-generation", sub+"-tool", sub+"-child", sub+"-foreign"
	approval := sub + "-approval"
	task := func(id, conv, kind, phase, state, call string) map[string]any {
		return map[string]any{"id": id, "conversation_id": conv, "kind": kind, "owner": generation, "phase": phase, "state": state, "input": map[string]any{"call_id": call, "name": "bash"}}
	}
	progress := func(id, call, parent, text string) map[string]any {
		return cop("progress/"+id, map[string]any{"task_id": id, "call_id": call, "parent_call_id": parent, "text": text})
	}
	run := func(phase string) map[string]any {
		return cop("run/"+c.id, map[string]any{"id": sub, "conversation_id": c.id, "phase": phase, "attempt": 1})
	}
	s.commit(cop("chain/"+c.id, map[string]any{"conversation_id": c.id, "run_id": sub, "task": generation, "submissions": []string{sub}}), run("request"), cop("task/"+generation, task(generation, c.id, "zot.generation", "request", "running", "")))
	for _, text := range []string{"Hello", "Hello activity.", "Hello activity."} {
		s.commit(cop("partial/"+c.id, map[string]any{"run_id": sub, "turn": 1, "attempt": 1, "text": text}))
	}
	s.commit(s.entry(c, "assistant", "", sub, map[string]any{"content": []map[string]any{{"text": "Hello activity."}, {"id": "activity_parent", "name": "bash", "arguments": map[string]any{"command": "activity-command"}}}}))
	// Progress deliberately precedes its task in this atomic commit.
	s.commit(progress(tool, "activity_parent", "", "direct one"), run("tools"), cop("task/"+generation, task(generation, c.id, "zot.generation", "collect", "waiting", "")), cop("task/"+tool, task(tool, c.id, "zot.tool", "run", "running", "activity_parent")))
	for _, text := range []string{"direct one\ndirect two", "direct one\ndirect two"} {
		s.commit(progress(tool, "activity_parent", "", text))
	}
	s.commit(progress(child, "activity_parent/n/child", "activity_parent", "nested one"), cop("task/"+child, task(child, c.id, "zot.tool", "run", "running", "activity_parent/n/child")))
	for _, text := range []string{"nested one\nnested two", "nested one\nnested two"} {
		s.commit(progress(child, "activity_parent/n/child", "activity_parent", text))
	}
	// A plausible parent ID is not permission to render another conversation.
	s.commit(progress(foreign, "foreign-child", "activity_parent", "FOREIGN PROGRESS MUST NEVER APPEAR"), cop("task/"+foreign, task(foreign, "foreign-conversation", "zot.tool", "run", "running", "foreign-child")))
	waiting := task(tool, c.id, "zot.tool", "run", "waiting", "activity_parent")
	waiting["wait_approval"] = approval
	s.commit(cop("task/"+tool, waiting), cop("approval/"+approval, map[string]any{"id": approval, "conversation_id": c.id, "run_id": sub, "state": "pending", "tool": "bash"}))
	s.commit(cop("approval/"+approval, map[string]any{"id": approval, "conversation_id": c.id, "run_id": sub, "state": "approved", "tool": "bash"}), cop("task/"+tool, task(tool, c.id, "zot.tool", "run", "running", "activity_parent")))
	retry := task(tool, c.id, "zot.tool", "run", "waiting", "activity_parent")
	retry["retry_at"] = time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)
	s.commit(cop("task/"+tool, retry))
	s.commit(cop("task/"+tool, task(tool, c.id, "zot.tool", "run", "running", "activity_parent")))
	s.commit(s.entry(c, "tool_result", "", sub, map[string]any{"content": []map[string]any{{"call_id": "activity_parent", "content": []map[string]any{{"text": "final tool output"}}}}}))
	s.commit(cop("task/"+tool, task(tool, c.id, "zot.tool", "run", "terminal", "activity_parent")), cop("task/"+child, task(child, c.id, "zot.tool", "run", "terminal", "activity_parent/n/child")), cop("task/"+generation, task(generation, c.id, "zot.generation", "collect", "terminal", "")), cop("run/"+c.id, map[string]any{"id": sub, "conversation_id": c.id, "phase": "done", "outcome": "answered"}))
	c.busy = false
	s.commit(cop("submission/"+sub, map[string]any{"id": sub, "conversation_id": c.id, "request_id": request, "state": "answered"}), map[string]any{"key": "partial/" + c.id, "delete": true}, map[string]any{"key": "chain/" + c.id, "delete": true})
}
