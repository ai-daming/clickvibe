package team

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// AC4: the team archiver streams outputs through the shared tempwrite
// mechanism — a private marked directory under the artifacts root held
// by its flock — and renames the streamed digest onto the archive name.
// A write failure leaves no digest file and no residue.

func TestStoreOutputWritesDigestAtomically(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "artifacts", strings.Repeat("ab", 32))
	digest, err := storeOutput(dir, "temporary/x.bin", strings.NewReader("output body"), "", "sess", "ev-1")
	if err != nil {
		t.Fatalf("storeOutput: %v", err)
	}
	if len(digest) != 64 || digest != strings.ToLower(digest) {
		t.Fatalf("digest %q is not 64 lowercase hex", digest)
	}
	raw, err := os.ReadFile(filepath.Join(dir, digest))
	if err != nil || string(raw) != "output body" {
		t.Fatalf("archive content %q err %v", raw, err)
	}
	info, err := os.Stat(filepath.Join(dir, digest))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("archive mode %v err %v", info.Mode().Perm(), err)
	}
	// The artifacts root must hold no residue: the private temp directory
	// is cleaned after the rename, and the staging stays out of the hash
	// directory so a reclaimer never has to descend into archives.
	entries, err := os.ReadDir(filepath.Dir(dir))
	if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(dir) {
		t.Fatalf("artifacts root must hold only the hash directory after a successful store: %v %v", entries, err)
	}
	if entries, err := os.ReadDir(dir); err != nil {
		t.Fatal(err)
	} else {
		// The hash directory holds the archive plus exactly the managed
		// bookkeeping the #599 retention shares with the Server: the
		// pending-protection directory and the reflock. Nothing else.
		seen := map[string]bool{}
		for _, e := range entries {
			seen[e.Name()] = true
		}
		if len(seen) != 3 || !seen[".pending"] || !seen[".reflock"] || !seen[digest] {
			t.Fatalf("hash directory must hold only the archive and its managed bookkeeping: %v", entries)
		}
	}
}

// A failing source must leave no partial digest file and no temp
// residue, and the error must surface.
func TestStoreOutputWriteFailureKeepsNoDigest(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "artifacts", strings.Repeat("ab", 32))
	boom := errors.New("stream boom")
	_, err := storeOutput(dir, "temporary/x.bin", errReader{boom}, "", "sess", "ev-1")
	if !errors.Is(err, boom) {
		t.Fatalf("write error must surface: %v", err)
	}
	if _, err := os.Stat(dir); err == nil {
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Fatalf("failed store must leave no partial archive: %v", entries)
		}
	}
	if entries, _ := os.ReadDir(filepath.Dir(dir)); len(entries) != 1 {
		t.Fatalf("failed store must leave no residue in the artifacts root: %v", entries)
	}
}

// The digest of the same content must be identical across stores —
// immutable content keeps its name.
func TestStoreOutputDigestIsStable(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "artifacts", strings.Repeat("ab", 32))
	first, err := storeOutput(dir, "temporary/x.bin", strings.NewReader("same"), "", "sess", "ev-1")
	if err != nil {
		t.Fatal(err)
	}
	second, err := storeOutput(dir, "temporary/x.bin", strings.NewReader("same"), "", "sess", "ev-1")
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("digest changed for identical content: %q vs %q", first, second)
	}
	if _, err := os.Stat(filepath.Join(dir, first)); err != nil {
		t.Fatalf("second store must overwrite the same archive atomically: %v", err)
	}
}

type errReader struct{ err error }

// A symlinked hash directory or a hash directory under a symlinked
// artifacts root must be refused outright: nothing is written behind the
// link and the external target stays untouched.
func TestStoreOutputRejectsLinkedArchiveDirs(t *testing.T) {
	external := t.TempDir()
	victim := filepath.Join(external, "victim")
	if err := os.WriteFile(victim, []byte("business data"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The hash directory itself is a link out of the artifacts root.
	artifacts := filepath.Join(t.TempDir(), "artifacts")
	if err := os.Mkdir(artifacts, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(artifacts, strings.Repeat("ab", 32))
	if err := os.Symlink(external, link); err != nil {
		t.Fatal(err)
	}
	if _, err := storeOutput(link, "temporary/x.bin", strings.NewReader("x"), "", "sess", "ev-1"); err == nil {
		t.Fatalf("storeOutput must refuse a symlinked hash directory")
	}
	// The artifacts root itself is a link; the hash directory below it is
	// named like a managed directory but lives outside.
	linkedRoot := filepath.Join(t.TempDir(), "artifacts")
	if err := os.Symlink(external, linkedRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := storeOutput(filepath.Join(linkedRoot, strings.Repeat("cd", 32)), "temporary/x.bin", strings.NewReader("x"), "", "sess", "ev-1"); err == nil {
		t.Fatalf("storeOutput must refuse a hash directory under a linked artifacts root")
	}
	if entries, err := os.ReadDir(external); err != nil || len(entries) != 1 || entries[0].Name() != "victim" {
		t.Fatalf("external directory must stay untouched: %v %v", entries, err)
	}
	if raw, err := os.ReadFile(victim); err != nil || string(raw) != "business data" {
		t.Fatalf("external file was modified: %q %v", raw, err)
	}
}

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

var _ io.Reader = errReader{}
