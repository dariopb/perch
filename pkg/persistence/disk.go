package persistence

import (
	"context"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
)

// Bound both serialization and fingerprint reads to config.Load's file limit.
const maxFileSize = 1 << 20

type fingerprint struct {
	info os.FileInfo
	hash [sha256.Size]byte
}

func validFile(info os.FileInfo) bool {
	return info != nil && info.Mode().IsRegular() && info.Mode().Perm()&^0600 == 0 &&
		info.Mode().Perm()&0400 != 0 &&
		info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) == 0 && ownedByUser(info)
}

func inspect(path string) (fingerprint, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return fingerprint{}, nil
	}
	if err != nil || !validFile(info) {
		return fingerprint{}, failure()
	}
	f, err := openRegular(path)
	if err != nil {
		return fingerprint{}, failure()
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !validFile(opened) || !os.SameFile(info, opened) {
		return fingerprint{}, failure()
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil || len(data) > maxFileSize {
		return fingerprint{}, failure()
	}
	after, err := f.Stat()
	if err != nil || !sameMetadata(opened, after) {
		return fingerprint{}, failure()
	}
	current, err := os.Lstat(path)
	if err != nil || !sameMetadata(after, current) {
		return fingerprint{}, failure()
	}
	return fingerprint{info: after, hash: sha256.Sum256(data)}, nil
}

func sameMetadata(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && validFile(b) &&
		a.Mode() == b.Mode() && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func (a fingerprint) equal(b fingerprint) bool {
	if a.info == nil || b.info == nil {
		return a.info == nil && b.info == nil
	}
	return a.hash == b.hash && sameMetadata(a.info, b.info)
}

func (f *File) unchanged() bool {
	current, err := inspect(f.path)
	return err == nil && f.fingerprint.equal(current)
}

func (f *File) commit(ctx context.Context, data []byte) (fingerprint, error) {
	if len(data) > maxFileSize || !f.unchanged() {
		return fingerprint{}, failure()
	}
	if err := ctx.Err(); err != nil {
		return fingerprint{}, err
	}
	parent := filepath.Dir(f.path)
	dir, err := os.Open(parent)
	if err != nil {
		return fingerprint{}, failure()
	}
	defer dir.Close()
	tmp, err := os.CreateTemp(parent, ".config-*")
	if err != nil {
		return fingerprint{}, failure()
	}
	name := tmp.Name()
	defer os.Remove(name)
	defer tmp.Close()
	if err := tmp.Chmod(0600); err != nil {
		return fingerprint{}, failure()
	}
	if n, err := tmp.Write(data); err != nil || n != len(data) {
		return fingerprint{}, failure()
	}
	if err := tmp.Sync(); err != nil {
		return fingerprint{}, failure()
	}
	info, err := tmp.Stat()
	if err != nil || !validFile(info) {
		return fingerprint{}, failure()
	}
	if err := tmp.Close(); err != nil {
		return fingerprint{}, failure()
	}
	// Recheck after the potentially slow write/fsync, immediately before commit.
	if !f.unchanged() {
		return fingerprint{}, failure()
	}
	if err := ctx.Err(); err != nil {
		return fingerprint{}, err
	}
	if err := os.Rename(name, f.path); err != nil {
		return fingerprint{}, failure()
	}
	// Rename committed. A sync failure cannot safely be reported as a failed
	// transaction: disk and memory must still publish the same committed state.
	_ = dir.Sync()
	return fingerprint{info: info, hash: sha256.Sum256(data)}, nil
}
