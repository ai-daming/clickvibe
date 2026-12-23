package tempwrite

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// AC4 hardening: the scan root itself is never a link, a symlinked entry
// never leads anywhere even when its target is a perfect stale residue,
// and the marker is read bounded through O_NOFOLLOW.

// buildStaleResidue creates a directory that satisfies every reclamation
// rule except being reachable as a real directory entry.
func buildStaleResidue(t *testing.T, dir, prefix string) string {
	t.Helper()
	lock, tmp, err := Create(dir, prefix)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(tmp, PayloadName), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("partial")
	f.Close()
	Unlock(lock)
	at := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(tmp, at, at); err != nil {
		t.Fatal(err)
	}
	return tmp
}

// A scan root that is itself a symlink — tmp -> state/proxy, an
// artifacts root or a hash directory — is outside this mechanism's
// ownership: the round is a no-op and the externally stale-marked target
// stays exactly as it is.
func TestReclaimSkipsSymlinkedRoot(t *testing.T) {
	external := t.TempDir()
	victim := buildStaleResidue(t, external, DirPrefix)
	root := t.TempDir()
	link := filepath.Join(root, "tmp")
	if err := testDirectoryLink(external, link); err != nil {
		t.Fatal(err)
	}
	var notes []string
	if n := Reclaim(link, time.Now(), func(s string) { notes = append(notes, s) }); n != 0 {
		t.Fatalf("reclaimed %d through a linked root, want 0", n)
	}
	info, err := os.Lstat(victim)
	if err != nil || !info.Mode().IsDir() {
		t.Fatalf("externally stale-marked target must stay untouched: %v", err)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "linked") {
		t.Fatalf("linked root must produce one category note: %q", notes)
	}
}

// A symlinked entry whose target looks like a perfect stale residue is
// still just a link: nothing behind it is ever removed.
func TestReclaimKeepsSymlinkEntryToStaleResidue(t *testing.T) {
	root := t.TempDir()
	external := t.TempDir()
	victim := buildStaleResidue(t, external, DirPrefix)
	link := filepath.Join(root, DirPrefix+"link")
	if err := testDirectoryLink(victim, link); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-25 * time.Hour)
	if err := ageDirectoryLink(link, at); err != nil {
		t.Fatal(err)
	}
	var notes []string
	if n := Reclaim(root, time.Now(), func(s string) { notes = append(notes, s) }); n != 0 {
		t.Fatalf("reclaimed %d, want 0", n)
	}
	if _, err := os.Lstat(victim); err != nil {
		t.Fatalf("symlink target must stay: %v", err)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("symlink entry must stay: %v", err)
	}
}

// A scan root that is a symlink must be refused outright: no temp
// directory is created behind the link and the external target stays
// untouched.
func TestCreateRejectsSymlinkedRoot(t *testing.T) {
	external := t.TempDir()
	victim := filepath.Join(external, "victim")
	if err := os.WriteFile(victim, []byte("business data"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	link := filepath.Join(root, "tmp")
	if err := testDirectoryLink(external, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Create(link, DirPrefix); err == nil {
		t.Fatalf("Create must refuse a symlinked root")
	}
	if entries, err := os.ReadDir(external); err != nil || len(entries) != 1 || entries[0].Name() != "victim" {
		t.Fatalf("external directory must stay untouched: %v %v", entries, err)
	}
	if raw, err := os.ReadFile(victim); err != nil || string(raw) != "business data" {
		t.Fatalf("external file was modified: %q %v", raw, err)
	}
}
