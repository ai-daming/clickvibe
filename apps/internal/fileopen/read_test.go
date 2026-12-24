package fileopen

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestReadNoFollowRegularFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "data.txt")
	want := "hello clickvibe"
	if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	f, err := ReadNoFollow(path)
	if err != nil {
		t.Fatalf("ReadNoFollow(%q): %v", path, err)
	}
	defer f.Close()
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != want {
		t.Fatalf("content = %q, want %q", got, want)
	}
}

func TestReadNoFollowMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.txt")
	_, err := ReadNoFollow(path)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadNoFollow(%q) err = %v, want fs.ErrNotExist", path, err)
	}
}
