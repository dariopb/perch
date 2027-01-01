package copilotbridge

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/dariopb/perch/internal/ahphost"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// This is only the bridge's identity registry. Copilot owns conversation history
// in its normal CLI profile. No credentials or live AHP drafts are persisted here.
func (b *Bridge) writeRecords(records map[string]record) error {
	if b.opts.SessionsDir == "" {
		return nil
	}
	if err := os.MkdirAll(b.opts.SessionsDir, 0700); err != nil {
		return err
	}
	fi, err := os.Lstat(b.opts.SessionsDir)
	if err != nil {
		return err
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("invalid Copilot registry directory")
	}
	if err = os.Chmod(b.opts.SessionsDir, 0700); err != nil {
		return err
	}
	list := []record{}
	for _, r := range records {
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	data, err := json.MarshalIndent(struct {
		Version  int      `json:"version"`
		Sessions []record `json:"sessions"`
	}{1, list}, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(b.opts.SessionsDir, ".registry-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), filepath.Join(b.opts.SessionsDir, "sessions.json"))
}
func (b *Bridge) saveRecord(r record) error {
	next := map[string]record{}
	for k, v := range b.records {
		next[k] = v
	}
	next[r.ID] = r
	if err := b.writeRecords(next); err != nil {
		return err
	}
	b.records = next
	return nil
}
func (b *Bridge) removeRecord(id string) error {
	next := map[string]record{}
	for k, v := range b.records {
		if k != id {
			next[k] = v
		}
	}
	if err := b.writeRecords(next); err != nil {
		return err
	}
	b.records = next
	return nil
}
func (b *Bridge) RestoreSessions() (int, error) {
	if b.opts.SessionsDir == "" {
		return 0, nil
	}
	data, err := os.ReadFile(filepath.Join(b.opts.SessionsDir, "sessions.json"))
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var saved struct {
		Version  int      `json:"version"`
		Sessions []record `json:"sessions"`
	}
	if err = json.Unmarshal(data, &saved); err != nil {
		return 0, err
	}
	if saved.Version != 1 {
		return 0, fmt.Errorf("unsupported Copilot registry version")
	}
	records := map[string]record{}
	// Validate registry integrity before starting any process.
	for _, r := range saved.Sessions {
		if _, ok := ahphost.SessionID(ahphost.SessionURI(r.ID)); !ok || r.CreatedAt == "" || !filepath.IsAbs(r.CWD) {
			return 0, fmt.Errorf("invalid Copilot session registry record")
		}
		if _, exists := records[r.ID]; exists {
			return 0, fmt.Errorf("duplicate Copilot session identity")
		}
		records[r.ID] = r
	}
	count := 0
	var restoreErr error
	b.host.Do(func() {
		b.records = records
		for _, r := range saved.Sessions {
			info, err := os.Stat(r.CWD)
			if err != nil || !info.IsDir() {
				b.opts.Logf("skipping saved Copilot session %q: working directory unavailable: %s (saved data retained)", r.ID, r.CWD)
				continue
			}
			b.restoring = &r
			provider := Provider
			err = b.CreateSession(ahptypes.CreateSessionParams{Channel: ahphost.SessionURI(r.ID), Provider: &provider, WorkingDirectories: []string{ahphost.PathToFileURI(r.CWD)}})
			b.restoring = nil
			if err != nil {
				restoreErr = err
				return
			}
			count++
		}
	})
	return count, restoreErr
}

// HasSavedSessionLocked reports whether the Copilot registry reserves id.
func (b *Bridge) HasSavedSessionLocked(id string) bool {
	_, exists := b.records[id]
	return exists
}
