package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const (
	snapshotFileLimit  = 1 << 20
	snapshotByteLimit  = 32 << 20
	snapshotEntryLimit = 20000
)

// A snapshot is immutable once captured. Oversized and non-regular paths are
// recorded as omitted so a later scan cannot mistake them for deleted files.
type fileSnapshot struct {
	files   map[string][]byte
	modes   map[string]fs.FileMode
	omitted map[string]bool
}

func captureFiles(ctx context.Context, root string) (*fileSnapshot, error) {
	s := &fileSnapshot{files: map[string][]byte{}, modes: map[string]fs.FileMode{}, omitted: map[string]bool{}}
	var total int64
	entries := 0
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err // never publish partial scans as deletions
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		entries++
		if entries > snapshotEntryLimit {
			return fmt.Errorf("snapshot exceeds %d filesystem entries", snapshotEntryLimit)
		}
		if entry.IsDir() {
			if path != root {
				switch entry.Name() {
				case ".git", "node_modules", "vendor", ".venv":
					rel, err := filepath.Rel(root, path)
					if err != nil {
						return err
					}
					s.omitted[rel] = true
					return filepath.SkipDir
				}
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() > snapshotFileLimit {
			s.omitted[rel] = true
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		opened, err := f.Stat()
		if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
			f.Close()
			return fmt.Errorf("file changed while scanning: %s", rel)
		}
		data, err := io.ReadAll(io.LimitReader(f, snapshotFileLimit+1))
		f.Close()
		if err != nil {
			return err
		}
		if len(data) > snapshotFileLimit {
			s.omitted[rel] = true
			return nil
		}
		total += int64(len(data))
		if total > snapshotByteLimit {
			return fmt.Errorf("snapshot exceeds the 32 MiB content limit")
		}
		s.files[rel] = data
		s.modes[rel] = opened.Mode().Perm()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

func scanFiles(root string) (*fileSnapshot, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return captureFiles(ctx, root)
}

// snapshotDiff retains content-addressed versions, not live file: references:
// deleted files remain readable and later edits cannot change an earlier diff.
func snapshotDiff(id, cwd string, before, after *fileSnapshot) ([]ahptypes.ChangesetFile, map[ahphost.URI][]byte) {
	paths := map[string]bool{}
	for p := range before.files {
		paths[p] = true
	}
	for p := range after.files {
		paths[p] = true
	}
	ordered := make([]string, 0, len(paths))
	for p := range paths {
		ordered = append(ordered, p)
	}
	sort.Strings(ordered)
	files := []ahptypes.ChangesetFile{}
	blobs := map[ahphost.URI][]byte{}
	for _, p := range ordered {
		if omittedPath(before, p) || omittedPath(after, p) {
			continue
		}
		old, had := before.files[p]
		current, has := after.files[p]
		if had == has && bytes.Equal(old, current) {
			continue
		}
		uri := ahphost.PathToFileURI(filepath.Join(cwd, p))
		side := func(data []byte) *ahptypes.FileEditSide {
			hash := fmt.Sprintf("%x", sha256.Sum256(data))
			contentURI := "zot-content:/" + id + "/" + hash
			blobs[contentURI] = data
			size := int64(len(data))
			ct := mime.TypeByExtension(filepath.Ext(p))
			if ct == "" {
				ct = "application/octet-stream"
				if textFile(data) {
					ct = "text/plain"
				}
			}
			return &ahptypes.FileEditSide{Uri: uri, Content: ahptypes.ContentRef{Uri: contentURI, SizeHint: &size, ContentType: &ct, Nonce: &hash}}
		}
		edit := ahptypes.FileEdit{Diff: lineStats(old, current)}
		if had {
			edit.Before = side(old)
		}
		if has {
			edit.After = side(current)
		}
		var versions string
		if edit.Before != nil {
			versions += edit.Before.Content.Uri
		}
		versions += "\n"
		if edit.After != nil {
			versions += edit.After.Content.Uri
		}
		nonce := fmt.Sprintf("%x", sha256.Sum256([]byte(versions)))
		files = append(files, ahptypes.ChangesetFile{Id: uri, Edit: edit, Nonce: &nonce})
	}
	return files, blobs
}

func omittedPath(s *fileSnapshot, p string) bool {
	for {
		if s.omitted[p] {
			return true
		}
		parent := filepath.Dir(p)
		if parent == "." || parent == p {
			return false
		}
		p = parent
	}
}

func textFile(data []byte) bool { return utf8.Valid(data) && !bytes.ContainsRune(data, '\x00') }

// Exact line counts using bounded LCS. Large/pathological diffs and binaries
// omit optional statistics; clients can still diff the saved before/after sides.
func lineStats(old, current []byte) *ahptypes.FileEditDiffStats {
	if !textFile(old) || !textFile(current) {
		return nil
	}
	lines := func(data []byte) []string {
		if len(data) == 0 {
			return nil
		}
		parts := strings.SplitAfter(string(data), "\n")
		if parts[len(parts)-1] == "" {
			parts = parts[:len(parts)-1]
		}
		return parts
	}
	a, b := lines(old), lines(current)
	for len(a) > 0 && len(b) > 0 && a[0] == b[0] {
		a, b = a[1:], b[1:]
	}
	for len(a) > 0 && len(b) > 0 && a[len(a)-1] == b[len(b)-1] {
		a, b = a[:len(a)-1], b[:len(b)-1]
	}
	if int64(len(a))*int64(len(b)) > 2000000 {
		return nil
	}
	row := make([]int, len(b)+1)
	for _, x := range a {
		diag := 0
		for j, y := range b {
			prev := row[j+1]
			if x == y {
				row[j+1] = diag + 1
			} else if row[j] > row[j+1] {
				row[j+1] = row[j]
			}
			diag = prev
		}
	}
	added, removed := int64(len(b)-row[len(b)]), int64(len(a)-row[len(b)])
	return &ahptypes.FileEditDiffStats{Added: &added, Removed: &removed}
}

func (b *Bridge) changesetErrorLocked(s *session, err error) {
	b.logf("session %s: changeset: %v", s.uri, err)
	b.host.DispatchLocked(s.changeset, act(&ahptypes.ChangesetStatusChangedAction{
		Status: ahptypes.ChangesetStatusError,
		Error:  &ahptypes.ErrorInfo{ErrorType: "changesetFailed", Message: err.Error()},
	}))
}

// refreshChangesetLocked runs after zot is idle, before sending any next
// prompt. File IO and diff computation never hold the host's global mutex.
func (b *Bridge) refreshChangesetLocked(s *session) {
	if s.baseline == nil || s.disposed || b.closing {
		return
	}
	if s.refreshing {
		// Another attached client can complete a turn while our scan runs.
		s.refreshAgain = true
		return
	}
	s.refreshing = true
	baseline := s.baseline
	b.host.DispatchLocked(s.changeset, act(&ahptypes.ChangesetStatusChangedAction{Status: ahptypes.ChangesetStatusRecomputing}))
	go func() {
		current, err := scanFiles(s.cwd)
		var files []ahptypes.ChangesetFile
		var blobs map[ahphost.URI][]byte
		if err == nil {
			id, _ := ahphost.SessionID(s.uri)
			files, blobs = snapshotDiff(id, s.cwd, baseline, current)
		}
		b.host.Do(func() {
			if s.disposed || b.closing {
				return
			}
			s.refreshing = false
			if err == nil {
				err = b.host.StoreContentsLocked(s.changeset, blobs)
			}
			if err != nil {
				b.changesetErrorLocked(s, err)
			} else {
				s.current = current
				b.host.DispatchLocked(s.changeset, act(&ahptypes.ChangesetContentChangedAction{Files: files}))
				b.host.DispatchLocked(s.changeset, act(&ahptypes.ChangesetStatusChangedAction{Status: ahptypes.ChangesetStatusReady}))
			}
			if s.refreshAgain {
				s.refreshAgain = false
				b.refreshChangesetLocked(s)
			}
			b.afterTurnLocked(s)
		})
	}()
}
