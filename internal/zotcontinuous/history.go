package zotcontinuous

import (
	"context"
	"encoding/json"
	"errors"
)

// RestoreHistoryChildren asks the existing observer to restore verified links
// for newly visible historical cards. It never submits work or opens a process.
func (c *Client) RestoreHistoryChildren(page Snapshot) {
	if c.historyRequests == nil {
		return
	}
	select {
	case c.historyRequests <- page:
	case <-c.done:
	default:
	}
}

const historyPageEntries = 1000

var ErrHistoryChanged = errors.New("history reset boundary changed")

type historyHit struct {
	Owner    string
	Sequence uint64
	Entry    Entry
}
type searchCursor struct {
	Owner    string `json:"owner,omitempty"`
	Sequence uint64 `json:"sequence,omitempty"`
}
type historySearch struct {
	Hits []historyHit
	Next searchCursor
	More bool
}

// Search walks durable entry positions, not text or inferred message contents.
// Empty ancestry keeps the query in the exact addressed conversation.
func (c *Client) searchHistory(ctx context.Context, cid string, after uint64, types []string, limits ...int) (historySearch, error) {
	cursor := searchCursor{}
	if after > 0 {
		cursor = searchCursor{Owner: cid, Sequence: after}
	}
	limit := historyPageEntries
	if len(limits) > 0 {
		limit = limits[0]
	}
	raw, err := c.call(ctx, "conversation.search", map[string]any{"conversation_id": cid, "cursor": cursor, "types": types, "limit": limit, "ancestry": false})
	var page historySearch
	if err == nil {
		err = json.Unmarshal(raw, &page)
	}
	if err != nil {
		return page, err
	}
	previous := after
	for i := range page.Hits {
		hit := &page.Hits[i]
		if hit.Owner != cid || hit.Sequence <= previous || (hit.Entry.ConversationID != "" && hit.Entry.ConversationID != cid) {
			return page, errors.New("invalid durable history page")
		}
		hit.Entry.ConversationID = cid
		hit.Entry.Sequence = hit.Sequence
		previous = hit.Sequence
	}
	if page.More && (page.Next.Owner != cid || page.Next.Sequence <= after) {
		return page, errors.New("invalid durable history cursor")
	}
	return page, nil
}
func (c *Client) resetFloor(ctx context.Context, cid string, through uint64) (uint64, error) {
	floor, after := uint64(1), uint64(0)
	for {
		page, err := c.searchHistory(ctx, cid, after, []string{"reset"})
		if err != nil {
			return 0, err
		}
		for _, hit := range page.Hits {
			if hit.Sequence <= through && hit.Entry.Type == "reset" {
				floor = hit.Sequence + 1
			}
		}
		if !page.More || len(page.Hits) == 0 || page.Hits[len(page.Hits)-1].Sequence > through {
			return floor, nil
		}
		after = page.Next.Sequence
	}
}
func (c *Client) entryRange(ctx context.Context, cid string, start, before uint64) ([]Entry, error) {
	var entries []Entry
	after := uint64(0)
	if start > 1 {
		after = start - 1
	}
	for {
		page, err := c.searchHistory(ctx, cid, after, nil)
		if err != nil {
			return nil, err
		}
		for _, hit := range page.Hits {
			if hit.Sequence >= before {
				return entries, nil
			}
			if hit.Sequence >= start {
				entries = append(entries, hit.Entry)
			}
		}
		if !page.More || len(page.Hits) == 0 {
			return entries, nil
		}
		after = page.Next.Sequence
	}
}
func (c *Client) hasOlderUser(ctx context.Context, cid string, floor, before uint64) (bool, error) {
	if before <= floor {
		return false, nil
	}
	page, err := c.searchHistory(ctx, cid, floor-1, []string{"user"}, 1)
	return len(page.Hits) > 0 && page.Hits[0].Sequence < before, err
}
func firstHistoryUser(entries []Entry) int {
	for i, e := range entries {
		if e.Type == "user" {
			return i
		}
	}
	return -1
}

// Initial windows omit a partial older turn rather than manufacturing a user
// message. The omitted prefix is included in the next older, complete-turn page.
func (c *Client) prepareHistory(ctx context.Context, s *Snapshot) error {
	end := s.Conversation.EntrySequence
	if end == 0 {
		if s.More {
			return errors.New("host omitted the durable entry sequence needed for pagination")
		}
		end = uint64(len(s.Entries))
	}
	if end > 0 && len(s.Entries) == 0 {
		return errors.New("host returned an empty nonempty history window")
	}
	if uint64(len(s.Entries)) > end {
		return errors.New("invalid history entry count")
	}
	start := end - uint64(len(s.Entries)) + 1
	for i := range s.Entries {
		s.Entries[i].Sequence = start + uint64(i)
	}
	floor := uint64(1)
	for _, e := range s.Entries {
		if e.Type == "reset" {
			floor = e.Sequence + 1
		}
	}
	if floor == 1 && s.More {
		var err error
		floor, err = c.resetFloor(ctx, s.Conversation.ID, end)
		if err != nil {
			return err
		}
	}
	entries := s.Entries
	for len(entries) > 0 && entries[0].Sequence < floor {
		entries = entries[1:]
	}
	first := firstHistoryUser(entries)
	if first >= 0 {
		entries = entries[first:]
	} else if len(entries) > 0 && start > floor {
		// One unusually large turn can span the entire initial entry window.
		// Recover its actual user boundary; an entry budget never splits that turn.
		before := start
		for before > floor {
			from := floor
			if before-floor > historyPageEntries {
				from = before - historyPageEntries
			}
			older, err := c.entryRange(ctx, s.Conversation.ID, from, before)
			if err != nil {
				return err
			}
			entries = append(older, entries...)
			user := -1
			for i, e := range older {
				if e.Type == "user" {
					user = i
				}
			}
			if user >= 0 {
				entries = entries[user:]
				break
			}
			before = from
		}
	}
	s.Entries = entries
	s.HistoryFloor = floor
	s.HistoryBefore = floor
	if len(entries) > 0 {
		s.HistoryBefore = entries[0].Sequence
	}
	var err error
	s.More, err = c.hasOlderUser(ctx, s.Conversation.ID, 1, s.HistoryBefore)
	return err
}

// OlderHistory returns complete turns strictly before the loaded user boundary.
// The latest reset remains a model-context boundary and cursor epoch. Explicit
// older-page reads can cross it to expose completed read-only archive turns.
func (c *Client) OlderHistory(ctx context.Context, cid string, before, floor uint64) (Snapshot, error) {
	raw, err := c.call(ctx, "conversation.snapshot", map[string]any{"id": cid, "limit": 1})
	var current Snapshot
	if err != nil {
		return current, err
	}
	if json.Unmarshal(raw, &current) != nil || current.Conversation.ID != cid {
		return current, errors.New("invalid history snapshot")
	}
	actualFloor, err := c.resetFloor(ctx, cid, current.Conversation.EntrySequence)
	if err != nil {
		return current, err
	}
	if actualFloor != floor {
		return current, ErrHistoryChanged
	}
	if before <= 1 || before > current.Conversation.EntrySequence+1 {
		return current, errors.New("invalid older history boundary")
	}
	from := uint64(1)
	if before-1 > historyPageEntries {
		from = before - historyPageEntries
	}
	entries, err := c.entryRange(ctx, cid, from, before)
	if err != nil {
		return current, err
	}
	// Extend backwards until a real turn boundary is found. Pages never return
	// tool/result fragments as a fake completed turn. Reset markers separate
	// archival segments but never mutate the model's runtime context.
	for from > 1 && firstHistoryUser(entries) < 0 {
		next := uint64(1)
		if from-1 > historyPageEntries {
			next = from - historyPageEntries
		}
		older, err := c.entryRange(ctx, cid, next, from)
		if err != nil {
			return current, err
		}
		entries = append(older, entries...)
		from = next
	}
	if user := firstHistoryUser(entries); user >= 0 {
		entries = entries[user:]
	} else {
		return current, errors.New("durable history has no user boundary")
	}
	for i := range entries {
		entries[i].Archived = entries[i].Sequence < floor
		entries[i].ArchiveReset = floor - 1
	}
	page := Snapshot{Conversation: current.Conversation, Entries: entries, HistoryFloor: floor, HistoryBefore: entries[0].Sequence, IncludeArchived: true}
	page.More, err = c.hasOlderUser(ctx, cid, 1, page.HistoryBefore)
	if err != nil {
		return page, err
	}
	if err := c.hydrateMessages(ctx, &page); err != nil {
		return page, err
	}
	return page, nil
}
