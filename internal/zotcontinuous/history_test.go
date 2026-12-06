package zotcontinuous

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"
)

type historyFixture struct {
	mu      sync.Mutex
	entries []Entry
	methods []string
}

func historyClient(t *testing.T, entries []Entry) (*Client, *historyFixture) {
	t.Helper()
	local, remote := net.Pipe()
	fixture := &historyFixture{entries: entries}
	c := &Client{conn: local, conversation: "c", pending: map[string]chan response{}, frames: make(chan json.RawMessage, 32), done: make(chan struct{})}
	go c.readLoop()
	t.Cleanup(func() { c.Close(); remote.Close(); <-c.done })
	go func() {
		scanner := bufio.NewScanner(remote)
		for scanner.Scan() {
			var req struct {
				ID, Method string
				Params     struct {
					ID             string
					ConversationID string `json:"conversation_id"`
					Limit          int
					Types          []string
					Cursor         searchCursor
				}
			}
			if json.Unmarshal(scanner.Bytes(), &req) != nil {
				return
			}
			fixture.mu.Lock()
			fixture.methods = append(fixture.methods, req.Method)
			var data any
			switch req.Method {
			case "conversation.snapshot":
				data = map[string]any{"revision": 1, "conversation": map[string]any{"id": req.Params.ID, "entry_sequence": len(fixture.entries), "config": map[string]any{}}, "entries": fixture.entries[max(0, len(fixture.entries)-req.Params.Limit):]}
			case "conversation.search":
				var hits []historyHit
				next := searchCursor{}
				more := false
				wanted := map[string]bool{}
				for _, typ := range req.Params.Types {
					wanted[typ] = true
				}
				for i, e := range fixture.entries {
					seq := uint64(i + 1)
					if seq <= req.Params.Cursor.Sequence {
						continue
					}
					if len(wanted) > 0 && !wanted[e.Type] || len(wanted) == 0 && e.Type == "context" {
						continue
					}
					if len(hits) >= req.Params.Limit {
						more = true
						break
					}
					e.ConversationID = "c"
					hits = append(hits, historyHit{Owner: "c", Sequence: seq, Entry: e})
					next = searchCursor{Owner: "c", Sequence: seq}
				}
				data = historySearch{Hits: hits, Next: next, More: more}
			default:
				fixture.mu.Unlock()
				return
			}
			raw := rawValue(map[string]any{"type": "response", "id": req.ID, "success": true, "data": data})
			fixture.mu.Unlock()
			if _, err := remote.Write(append(raw, '\n')); err != nil {
				return
			}
		}
	}()
	return c, fixture
}
func completeHistory(n int) []Entry {
	var entries []Entry
	for i := 0; i < n; i++ {
		entries = append(entries, Entry{ID: fmt.Sprintf("user-%d", i), Type: "user", Content: fmt.Sprint(i)}, Entry{ID: fmt.Sprintf("answer-%d", i), Type: "assistant", Message: json.RawMessage(`{"content":[{"text":"answer"}]}`)}, Entry{ID: fmt.Sprintf("result-%d", i), Type: "tool_result"})
	}
	return entries
}
func TestInitialHistoryWindowAlignsTurnsAndRecoversDroppedPrefix(t *testing.T) {
	entries := completeHistory(601)
	c, fixture := historyClient(t, entries)
	s := Snapshot{Conversation: Conversation{ID: "c", EntrySequence: uint64(len(entries))}, Entries: append([]Entry(nil), entries[len(entries)-1000:]...), More: true}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.prepareHistory(ctx, &s); err != nil {
		t.Fatal(err)
	}
	if s.Entries[0].Type != "user" || s.HistoryBefore != 805 || !s.More {
		t.Fatalf("window before=%d entries=%d", s.HistoryBefore, len(s.Entries))
	}
	older, err := c.OlderHistory(ctx, "c", s.HistoryBefore, s.HistoryFloor)
	if err != nil || older.Entries[0].Sequence != 1 || older.Entries[len(older.Entries)-1].Sequence != 804 || older.More {
		t.Fatalf("older page %+v %v", older, err)
	}
	if len(older.Entries)+len(s.Entries) != len(entries) {
		t.Fatal("partial old turn prefix was lost")
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	for _, method := range fixture.methods {
		if method != "conversation.search" && method != "conversation.snapshot" {
			t.Fatal("history caused model work")
		}
	}
}
func TestHistoryEntryBudgetDoesNotSplitAnUnusuallyLargeTurn(t *testing.T) {
	entries := completeHistory(5)
	start := len(entries) + 1
	entries = append(entries, Entry{ID: "large-user", Type: "user", Content: "large turn"})
	for i := 0; i < 1500; i++ {
		entries = append(entries, Entry{ID: fmt.Sprintf("large-%d", i), Type: "assistant", Message: json.RawMessage(`{"content":[{"text":"part"}]}`)})
	}
	c, _ := historyClient(t, entries)
	s := Snapshot{Conversation: Conversation{ID: "c", EntrySequence: uint64(len(entries))}, Entries: append([]Entry(nil), entries[len(entries)-1000:]...), More: true}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.prepareHistory(ctx, &s); err != nil {
		t.Fatal(err)
	}
	if s.HistoryBefore != uint64(start) || len(s.Entries) != 1501 || s.Entries[0].ID != "large-user" {
		t.Fatal("large turn lost its actual user boundary")
	}
}
func TestHistoryResetInvalidatesOlderCursorAndContextOnlyPrefixIsNotHistory(t *testing.T) {
	entries := completeHistory(600)
	c, fixture := historyClient(t, entries)
	s := Snapshot{Conversation: Conversation{ID: "c", EntrySequence: uint64(len(entries))}, Entries: append([]Entry(nil), entries[len(entries)-1000:]...), More: true}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.prepareHistory(ctx, &s); err != nil {
		t.Fatal(err)
	}
	fixture.mu.Lock()
	fixture.entries = append(fixture.entries, Entry{ID: "reset", Type: "reset"}, Entry{ID: "post-reset", Type: "user"})
	fixture.mu.Unlock()
	if _, err := c.OlderHistory(ctx, "c", s.HistoryBefore, s.HistoryFloor); err != ErrHistoryChanged {
		t.Fatalf("reset accepted old cursor: %v", err)
	}
	c2, _ := historyClient(t, []Entry{{Type: "context"}, {ID: "u", Type: "user"}, {Type: "assistant"}})
	small := Snapshot{Conversation: Conversation{ID: "c", EntrySequence: 3}, Entries: []Entry{{Type: "context"}, {ID: "u", Type: "user"}, {Type: "assistant"}}}
	if err := c2.prepareHistory(ctx, &small); err != nil || small.More {
		t.Fatal("context-only prefix advertised as an older turn")
	}
}
