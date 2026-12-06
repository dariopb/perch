package bridge

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// Only owned continuous sessions are durable. The registry deliberately omits
// live status, drafts, queues and changesets; history belongs to the host store.
type sessionRecord struct {
	ID             string `json:"id"`
	CWD            string `json:"cwd"`
	Title          string `json:"title"`
	CreatedAt      string `json:"createdAt"`
	ConversationID string `json:"conversationId,omitempty"`
	StorageID      string `json:"storageId"`
}

type sessionRegistry struct {
	Version  int             `json:"version"`
	Sessions []sessionRecord `json:"sessions"`
}

func (b *Bridge) durable() bool {
	return b.opts.SessionsDir != "" && b.opts.Endpoint == "" && !b.opts.LegacyRPC
}

func privateDir(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("not a private directory: %s", path)
	}
	return os.Chmod(path, 0700)
}

func validStorageID(id string) bool {
	decoded, err := hex.DecodeString(id)
	return err == nil && len(decoded) == 16 && hex.EncodeToString(decoded) == id
}

// Load once, before any owned host can start. The caller's exclusive SessionsDir
// lock ensures orphaned stores cannot belong to another live bridge.
func (b *Bridge) loadRegistryLocked() error {
	if b.records != nil {
		return nil
	}
	dir, err := filepath.Abs(b.opts.SessionsDir)
	if err != nil {
		return err
	}
	if err = privateDir(dir); err != nil {
		return err
	}
	if err = privateDir(filepath.Join(dir, "stores")); err != nil {
		return err
	}
	if b.opts.AttachmentDir != "" {
		if err := privateDir(b.opts.AttachmentDir); err != nil {
			return err
		}
	}
	b.registryDir = dir
	data, err := os.ReadFile(filepath.Join(dir, "sessions.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	r := sessionRegistry{Version: 1}
	if err == nil {
		if err = json.Unmarshal(data, &r); err != nil {
			return fmt.Errorf("session registry: %w", err)
		}
	}
	if r.Version != 1 {
		return fmt.Errorf("unsupported session registry version %d", r.Version)
	}
	records := map[string]sessionRecord{}
	stores := map[string]bool{}
	for _, s := range r.Sessions {
		if s.ID == "" || s.CWD == "" || s.CreatedAt == "" || !validStorageID(s.StorageID) || stores[s.StorageID] {
			return fmt.Errorf("invalid session registry record %q", s.ID)
		}
		if _, exists := records[s.ID]; exists {
			return fmt.Errorf("duplicate session registry ID %q", s.ID)
		}
		records[s.ID], stores[s.StorageID] = s, true
	}
	// Validate the entire registry before deleting anything. References include
	// sessions whose restoration fails, so their data remains retryable.
	b.cleanupOrphanedStoresLocked(stores)
	b.records = records
	return nil
}

// A crash after registry removal but before asynchronous disposal leaves an
// orphan. Only bridge-shaped, unreferenced directories are deletion candidates;
// symlinks and unrelated entries are left alone. RemoveAll does not follow
// symlinks inside a store either. Cleanup is best effort and never blocks restore
// on an unrelated orphan's filesystem error.
func (b *Bridge) cleanupOrphanedStoresLocked(referenced map[string]bool) {
	dir := filepath.Join(b.registryDir, "stores")
	entries, err := os.ReadDir(dir)
	if err != nil {
		b.logf("list orphaned durable stores: %v", err)
		return
	}
	for _, entry := range entries {
		if !validStorageID(entry.Name()) || referenced[entry.Name()] || !entry.IsDir() {
			continue
		}
		store := filepath.Join(dir, entry.Name())
		if err := os.RemoveAll(store); err != nil {
			b.logf("remove orphaned durable store %s: %v", entry.Name(), err)
		}
		if metadata := b.messageDirectory("", store); metadata != "" {
			if os.RemoveAll(metadata) != nil {
				b.logf("orphaned attachment metadata cleanup failed")
			}
		}
	}
}

// Atomic replacement is serialized by the host lock. Sync the file before
// rename; a failed write leaves the previous registry and in-memory map intact.
func (b *Bridge) writeRegistryLocked(records map[string]sessionRecord) error {
	r := sessionRegistry{Version: 1, Sessions: []sessionRecord{}}
	for _, s := range records {
		r.Sessions = append(r.Sessions, s)
	}
	sort.Slice(r.Sessions, func(i, j int) bool { return r.Sessions[i].ID < r.Sessions[j].ID })
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(b.registryDir, ".sessions-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(b.registryDir, "sessions.json")); err != nil {
		return err
	}
	// After rename the transaction is committed. Directory sync errors cannot
	// safely roll it back; report them in logs rather than claim it failed.
	if dir, e := os.Open(b.registryDir); e == nil {
		if e = dir.Sync(); e != nil {
			b.logf("session registry directory sync: %v", e)
		}
		dir.Close()
	}
	b.records = records
	return nil
}

func (b *Bridge) setRecordLocked(id string, record *sessionRecord) error {
	records := make(map[string]sessionRecord, len(b.records)+1)
	for k, v := range b.records {
		records[k] = v
	}
	if record == nil {
		delete(records, id)
	} else {
		records[id] = *record
	}
	return b.writeRegistryLocked(records)
}

func (b *Bridge) prepareRecordLocked(id, cwd, title, created string) (*sessionRecord, error) {
	if !b.durable() {
		return nil, nil
	}
	if err := b.loadRegistryLocked(); err != nil {
		return nil, err
	}
	if b.restoring != nil {
		r := *b.restoring
		return &r, nil
	}
	if _, exists := b.records[id]; exists {
		return nil, fmt.Errorf("session %q already exists in durable registry; restore it first", id)
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}
	r := &sessionRecord{ID: id, CWD: cwd, Title: title, CreatedAt: created, StorageID: hex.EncodeToString(buf)}
	if err := b.setRecordLocked(id, r); err != nil {
		return nil, err
	}
	return r, nil
}

func (b *Bridge) persistSessionLocked(s *session) error {
	if s.record == nil || s.disposed {
		return nil
	}
	r := *s.record
	r.Title = b.host.SessionLocked(s.uri).Title
	r.ConversationID = s.conversation
	if r == *s.record {
		return nil
	}
	if err := b.setRecordLocked(r.ID, &r); err != nil {
		return err
	}
	s.record = &r
	return nil
}

// RestoreSessions must be called outside host.Do. It rebuilds sessions through
// CreateSession under the host lock, preserving registry identities. Invalid
// working directories are reported and retained on disk for a later retry.
// The count is sessions rebuilt, not hosts successfully started (startup is async).
func (b *Bridge) RestoreSessions() (int, error) {
	if !b.durable() {
		return 0, nil
	}
	var count int
	var errs []error
	b.host.Do(func() {
		if b.closing {
			errs = append(errs, fmt.Errorf("bridge is shutting down"))
			return
		}
		if err := b.loadRegistryLocked(); err != nil {
			errs = append(errs, err)
			return
		}
		ids := make([]string, 0, len(b.records))
		for id := range b.records {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			if b.sessions[ahphost.SessionURI(id)] != nil {
				continue
			}
			r := b.records[id]
			b.restoring = &r
			err := b.CreateSession(ahptypes.CreateSessionParams{Channel: ahphost.SessionURI(id), WorkingDirectories: []ahphost.URI{ahphost.PathToFileURI(r.CWD)}})
			b.restoring = nil
			if err != nil {
				errs = append(errs, fmt.Errorf("restore session %q (cwd %q): %w", id, r.CWD, err))
			} else {
				count++
			}
		}
	})
	return count, errors.Join(errs...)
}

// Disposal cannot wait under the host lock. Wait for every startup to finish
// (including cancelled Open calls), then every returned client to stop before
// deleting only this session's bridge-owned durable store. Random storage IDs
// keep a recreated AHP session independent of pending cleanup.
func (b *Bridge) cleanupStore(s *session) {
	s.starts.Wait()
	var clients []agentClient
	b.host.Do(func() { clients = append(clients, s.clients...) })
	for _, c := range clients {
		<-c.Done()
	}
	if err := os.RemoveAll(s.store); err != nil {
		b.logf("session %s: remove durable store: %v", s.uri, err)
	}
	if b.opts.Endpoint == "" {
		if dir := b.messageDirectory("", s.store); dir != "" {
			if os.RemoveAll(dir) != nil {
				b.logf("session %s: attachment metadata cleanup failed", s.uri)
			}
		}
	}
}
