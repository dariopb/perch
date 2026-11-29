package bridge

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type restoreFile struct {
	path, rel     string
	before, after []byte
	had, has      bool
	mode          fs.FileMode
}

// Preflight every selected file and read all backups before changing anything.
// Restores are atomic per file, not transactional across the whole changeset.
// The host mutex prevents agent prompts/disposal during this bounded operation;
// external filesystem writers are not locked, so recheck before each restore.
func (b *Bridge) rejectChangesLocked(s *session, files []ahptypes.ChangesetFile, selected map[string]bool) error {
	var plan []restoreFile
	for _, file := range files {
		if !selected[file.Id] {
			continue
		}
		path, err := ahphost.FileURIToPath(file.Id)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(s.cwd, path)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "File is outside the session working directory")
		}
		r := restoreFile{path: path, rel: rel, had: file.Edit.Before != nil, has: file.Edit.After != nil, mode: 0o644}
		if r.had {
			r.before, err = b.host.ContentLocked(file.Edit.Before.Content.Uri)
			if err != nil {
				return err
			}
			if mode, ok := s.baseline.modes[rel]; ok {
				r.mode = mode
			}
		}
		if r.has {
			r.after, err = b.host.ContentLocked(file.Edit.After.Content.Uri)
			if err != nil {
				return err
			}
		}
		if err := checkRestore(s.cwd, r, s.current); err != nil {
			return err
		}
		plan = append(plan, r)
	}
	if len(plan) == 0 {
		return nil
	}
	// Even a partial IO failure must publish the actual disk state afterwards.
	defer b.refreshChangesetLocked(s)
	for _, r := range plan {
		if err := checkRestore(s.cwd, r, s.current); err != nil {
			return err
		}
		if !r.had {
			if err := os.Remove(r.path); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(r.path), 0o755); err != nil {
			return err
		}
		if err := checkRestore(s.cwd, r, s.current); err != nil {
			return err
		}
		if err := writeRestored(s.cwd, r, s.current); err != nil {
			return err
		}
	}
	return nil
}

func checkRestore(root string, r restoreFile, current *fileSnapshot) error {
	// Never traverse existing symlink parents, including a replaced root.
	parent := root
	parts := strings.Split(r.rel, string(filepath.Separator))
	for i := 0; i < len(parts); i++ {
		info, err := os.Lstat(parent)
		if err != nil {
			if os.IsNotExist(err) && !r.has {
				break
			}
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return ahphost.Errorf(ahptypes.ErrorCodeInvalidRequest, "Unsafe restore directory: "+parent)
		}
		parent = filepath.Join(parent, parts[i])
	}
	stale := func() error {
		return ahphost.Errorf(ahptypes.ErrorCodeInvalidRequest, "File changed since the displayed diff; refresh before rejecting: "+r.rel)
	}
	info, err := os.Lstat(r.path)
	if !r.has {
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		return stale()
	}
	if err != nil {
		return stale()
	}
	if !info.Mode().IsRegular() || info.Size() > snapshotFileLimit {
		return stale()
	}
	if mode, ok := current.modes[r.rel]; ok && mode != info.Mode().Perm() {
		return stale()
	}
	f, err := os.Open(r.path)
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return stale()
	}
	data, err := io.ReadAll(io.LimitReader(f, snapshotFileLimit+1))
	if err != nil {
		return err
	}
	if !bytes.Equal(data, r.after) {
		return stale()
	}
	return nil
}

func writeRestored(root string, r restoreFile, current *fileSnapshot) error {
	f, err := os.CreateTemp(filepath.Dir(r.path), ".zot-ahp-restore-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(r.before); err == nil {
		err = f.Chmod(r.mode)
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := checkRestore(root, r, current); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), r.path); err != nil {
		return fmt.Errorf("restore %s: %w", r.rel, err)
	}
	return nil
}
