package zotcontinuous

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

var errMessageMetadata = errors.New("could not preserve or recover AHP message metadata")

const maxMessageRecord = 4 << 20

type messageIndex struct {
	modified    time.Time
	requests    map[string]zotrpc.PreparedMessage
	submissions map[string]string
}
type messageStore struct {
	root  string
	mu    sync.Mutex
	index map[string]*messageIndex
}

func newMessageStore(root string) *messageStore {
	if root == "" {
		return nil
	}
	return &messageStore{root: root, index: map[string]*messageIndex{}}
}
func messageHash(s string) string                   { v := sha256.Sum256([]byte(s)); return hex.EncodeToString(v[:]) }
func (s *messageStore) directory(cid string) string { return filepath.Join(s.root, messageHash(cid)) }
func messagePrivateDir(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return errMessageMetadata
	}
	st, err := os.Lstat(path)
	if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return errMessageMetadata
	}
	if os.Chmod(path, 0700) != nil {
		return errMessageMetadata
	}
	return nil
}
func validMessageRecord(p zotrpc.PreparedMessage) bool {
	if p.ConversationID == "" || p.RequestID == "" || !json.Valid(p.Message) || len(p.Message) > 2<<20 {
		return false
	}
	total := 0
	for uri, b := range p.Resources {
		if !strings.HasPrefix(uri, "zot-attachment:/") || len(uri) != len("zot-attachment:/")+32 {
			return false
		}
		v, err := hex.DecodeString(strings.TrimPrefix(uri, "zot-attachment:/"))
		if err != nil || len(v) != 16 {
			return false
		}
		total += len(b.Data)
	}
	return total <= 1<<20
}
func (s *messageStore) load(cid string) error {
	dir := s.directory(cid)
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		s.index[cid] = &messageIndex{requests: map[string]zotrpc.PreparedMessage{}, submissions: map[string]string{}}
		return nil
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return errMessageMetadata
	}
	if old := s.index[cid]; old != nil && old.modified.Equal(info.ModTime()) {
		return nil
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return errMessageMetadata
	}
	idx := &messageIndex{modified: info.ModTime(), requests: map[string]zotrpc.PreparedMessage{}, submissions: map[string]string{}}
	for _, file := range files {
		if strings.HasPrefix(file.Name(), ".tmp-") {
			continue
		}
		if len(file.Name()) != 69 || !strings.HasSuffix(file.Name(), ".json") {
			return errMessageMetadata
		}
		path := filepath.Join(dir, file.Name())
		st, err := os.Lstat(path)
		if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > maxMessageRecord {
			return errMessageMetadata
		}
		f, err := os.Open(path)
		if err != nil {
			return errMessageMetadata
		}
		opened, e := f.Stat()
		data, readErr := io.ReadAll(io.LimitReader(f, maxMessageRecord+1))
		f.Close()
		if e != nil || !os.SameFile(st, opened) || readErr != nil || len(data) > maxMessageRecord {
			return errMessageMetadata
		}
		var rec struct {
			Version int `json:"version"`
			zotrpc.PreparedMessage
		}
		if json.Unmarshal(data, &rec) != nil || rec.Version != 1 || !validMessageRecord(rec.PreparedMessage) || rec.ConversationID != cid || file.Name() != messageHash(rec.RequestID)+".json" {
			return errMessageMetadata
		}
		if rec.SubmissionID != "" {
			if previous := idx.submissions[rec.SubmissionID]; previous != "" && previous != rec.RequestID {
				return errMessageMetadata
			}
			idx.submissions[rec.SubmissionID] = rec.RequestID
		}
		idx.requests[rec.RequestID] = rec.PreparedMessage
	}
	s.index[cid] = idx
	return nil
}
func (s *messageStore) save(p zotrpc.PreparedMessage) error {
	if s == nil || !validMessageRecord(p) {
		return errMessageMetadata
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if messagePrivateDir(s.root) != nil || messagePrivateDir(s.directory(p.ConversationID)) != nil {
		return errMessageMetadata
	}
	if err := s.load(p.ConversationID); err != nil {
		return err
	}
	data, err := json.Marshal(struct {
		Version int `json:"version"`
		zotrpc.PreparedMessage
	}{1, p})
	if err != nil || len(data) > maxMessageRecord {
		return errMessageMetadata
	}
	file, err := os.CreateTemp(s.directory(p.ConversationID), ".tmp-")
	if err != nil {
		return errMessageMetadata
	}
	name := file.Name()
	defer os.Remove(name)
	ok := file.Chmod(0600) == nil
	if ok {
		_, err = file.Write(data)
		ok = err == nil
	}
	if ok {
		ok = file.Sync() == nil
	}
	if file.Close() != nil {
		ok = false
	}
	if !ok || os.Rename(name, filepath.Join(s.directory(p.ConversationID), messageHash(p.RequestID)+".json")) != nil {
		return errMessageMetadata
	}
	for _, path := range []string{s.directory(p.ConversationID), s.root, filepath.Dir(s.root), filepath.Dir(filepath.Dir(s.root))} {
		dir, err := os.Open(path)
		if err != nil {
			return errMessageMetadata
		}
		err = dir.Sync()
		dir.Close()
		if err != nil {
			return errMessageMetadata
		}
	}
	// Reload after rename so this instance also observes writes from another view.
	delete(s.index, p.ConversationID)
	return s.load(p.ConversationID)
}
func (s *messageStore) byRequest(cid, request string) (zotrpc.PreparedMessage, bool, error) {
	if s == nil {
		return zotrpc.PreparedMessage{}, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(cid); err != nil {
		return zotrpc.PreparedMessage{}, false, err
	}
	p, ok := s.index[cid].requests[request]
	return p, ok, nil
}
func (s *messageStore) bySubmission(cid, submission string) (zotrpc.PreparedMessage, bool, bool, error) {
	if s == nil {
		return zotrpc.PreparedMessage{}, false, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(cid); err != nil {
		return zotrpc.PreparedMessage{}, false, false, err
	}
	idx := s.index[cid]
	request, ok := idx.submissions[submission]
	pending := false
	for _, p := range idx.requests {
		if p.SubmissionID == "" {
			pending = true
			break
		}
	}
	return idx.requests[request], ok, pending, nil
}
func (s *messageStore) bind(cid, request, submission string) error {
	p, ok, err := s.byRequest(cid, request)
	if err != nil || !ok {
		return err
	}
	if p.SubmissionID == submission {
		return nil
	}
	if p.SubmissionID != "" {
		return errMessageMetadata
	}
	p.SubmissionID = submission
	return s.save(p)
}

// Only explicit pre-admission rejections can discard an unbound record.
// Unknown outcomes retain the synced request identity for recovery.
func (s *messageStore) discardUnadmitted(cid, request string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(cid); err != nil {
		return err
	}
	p, ok := s.index[cid].requests[request]
	if !ok || p.SubmissionID != "" {
		return nil
	}
	if err := os.Remove(filepath.Join(s.directory(cid), messageHash(request)+".json")); err != nil {
		return errMessageMetadata
	}
	delete(s.index, cid)
	return s.load(cid)
}
