package bridge

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestSnapshotDiff(t *testing.T) {
	before := &fileSnapshot{files: map[string][]byte{
		"edit.txt": []byte("a\nb\nc\n"), "delete.txt": []byte("gone\n"),
		"unchanged": []byte("same"), "grow": []byte("small"),
	}, omitted: map[string]bool{"shrink": true, "link": true}}
	after := &fileSnapshot{files: map[string][]byte{
		"edit.txt": []byte("A\nb\nC\n"), "empty": {}, "unchanged": []byte("same"),
		"shrink": []byte("now small"), "link/child": []byte("hidden"),
	}, omitted: map[string]bool{"grow": true}}
	files, blobs := snapshotDiff("test", t.TempDir(), before, after)
	if len(files) != 3 {
		t.Fatalf("files: %+v", files)
	}
	if len(blobs) != 4 {
		t.Fatalf("only changed-file versions should be stored: %d blobs", len(blobs))
	}
	if unchanged, saved := snapshotDiff("test", t.TempDir(), before, before); len(unchanged) != 0 || len(saved) != 0 {
		t.Fatal("unchanged snapshot generated saved content")
	}
	deleted, edited, created := files[0].Edit, files[1].Edit, files[2].Edit
	if deleted.Before == nil || deleted.After != nil {
		t.Fatalf("delete: %+v", deleted)
	}
	if edited.Before == nil || edited.After == nil {
		t.Fatalf("edit: %+v", edited)
	}
	if created.Before != nil || created.After == nil {
		t.Fatalf("create: %+v", created)
	}
	if string(blobs[edited.Before.Content.Uri]) != "a\nb\nc\n" || string(blobs[edited.After.Content.Uri]) != "A\nb\nC\n" {
		t.Fatal("missing saved sides")
	}
	if _, ok := blobs[created.After.Content.Uri]; !ok {
		t.Fatal("empty creation missing content")
	}
	if *edited.Diff.Added != 2 || *edited.Diff.Removed != 2 {
		t.Fatalf("stats: %+v", edited.Diff)
	}
}

func TestLineStats(t *testing.T) {
	for _, tt := range []struct {
		old, current   string
		added, removed int64
	}{
		{"", "", 0, 0}, {"", "a\nb", 2, 0}, {"a\nb\n", "", 0, 2},
		{"a\nb\nc\n", "x\nb\ny\n", 2, 2}, {"a", "a\n", 1, 1},
		{"a\nb\nc\n", "a\nx\nb\nc\n", 1, 0},
	} {
		s := lineStats([]byte(tt.old), []byte(tt.current))
		if s == nil || *s.Added != tt.added || *s.Removed != tt.removed {
			t.Errorf("%q -> %q: %+v", tt.old, tt.current, s)
		}
	}
	if lineStats([]byte{0, 255}, []byte("text")) != nil {
		t.Fatal("binary statistics should be omitted")
	}
}

func TestCaptureFiles(t *testing.T) {
	root := t.TempDir()
	put := func(p string, data []byte) {
		t.Helper()
		path := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("space # %.txt", []byte("hello"))
	put(".git/config", []byte("hidden"))
	put("nested/node_modules/a", []byte("hidden"))
	put("big", bytes.Repeat([]byte("a"), snapshotFileLimit+1))
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	s, err := captureFiles(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.files) != 1 || string(s.files["space # %.txt"]) != "hello" {
		t.Fatalf("files: %v", s.files)
	}
	if !s.omitted["big"] || !s.omitted["link"] || !s.omitted[".git"] {
		t.Fatalf("omitted: %v", s.omitted)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if s, err := captureFiles(ctx, root); err == nil || s != nil {
		t.Fatal("cancelled scan should not return a partial snapshot")
	}
	if s, err := captureFiles(context.Background(), filepath.Join(root, "missing")); err == nil || s != nil {
		t.Fatal("missing root should fail")
	}
}

func TestCaptureByteLimit(t *testing.T) {
	root := t.TempDir()
	data := bytes.Repeat([]byte("a"), snapshotFileLimit)
	for i := 0; i <= snapshotByteLimit/snapshotFileLimit; i++ {
		if err := os.WriteFile(filepath.Join(root, string(rune('A'+i))), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if s, err := captureFiles(context.Background(), root); err == nil || s != nil {
		t.Fatal("oversized scan should fail without a partial result")
	}
}
