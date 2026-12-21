package tempwrite

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
	if err := os.Symlink(external, link); err != nil {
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
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(link, at, at); err != nil {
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

// The marker is read bounded and never through a symlink: a marker
// replaced by a link whose content matches, or bloated far past the name
// length, carries no ownership evidence.
func TestMarkMatchesRejectsSymlinkedAndOversizedMarker(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, DirPrefix+"bait")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside")
	if err := os.WriteFile(outside, []byte(filepath.Base(dir)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, MarkerName)); err != nil {
		t.Fatal(err)
	}
	if MarkMatches(dir) {
		t.Fatalf("a symlinked marker must not match")
	}
	if err := os.Remove(filepath.Join(dir, MarkerName)); err != nil {
		t.Fatal(err)
	}
	bloat := strings.Repeat(filepath.Base(dir), 100)
	if err := os.WriteFile(filepath.Join(dir, MarkerName), []byte(bloat), 0o600); err != nil {
		t.Fatal(err)
	}
	if MarkMatches(dir) {
		t.Fatalf("an oversized marker must not match")
	}
}

// A locked residue and an unowned one are no longer silent skips: each
// leaves one bounded single-line note carrying the fixed phase and the
// reason category only — never the object path, any interior content or
// a raw error. The names below carry a fake secret and a newline to
// prove nothing of the path leaks.
func TestReclaimNotesHidePathAndSecret(t *testing.T) {
	const secret = "SECRET-cv-live-token-42"
	root := t.TempDir()
	lock, tmp, err := Create(root, DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer Unlock(lock)
	at := time.Now().Add(-25 * time.Hour)
	hidden := filepath.Join(root, DirPrefix+secret+"\nsecret-tail")
	if err := os.Rename(tmp, hidden); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(hidden, at, at); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(root, DirPrefix+"foreign\n"+secret)
	if err := os.Mkdir(foreign, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreign, MarkerName), []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(foreign, at, at); err != nil {
		t.Fatal(err)
	}
	var notes []string
	if n := Reclaim(root, time.Now(), func(s string) { notes = append(notes, s) }); n != 0 {
		t.Fatalf("reclaimed %d, want 0", n)
	}
	if len(notes) != 2 {
		t.Fatalf("want one note per skipped residue, got %q", notes)
	}
	joined := strings.Join(notes, "|")
	if !strings.Contains(joined, "locked") || !strings.Contains(joined, "unowned") {
		t.Fatalf("notes must carry categories: %q", notes)
	}
	for _, n := range notes {
		if strings.ContainsAny(n, "\n") || len(n) > 500 {
			t.Fatalf("note must stay one bounded line: %q", n)
		}
		if strings.Contains(n, secret) || strings.Contains(n, "secret-tail") || strings.Contains(n, "foreign") {
			t.Fatalf("note must never leak the object path or its content: %q", n)
		}
	}
}

// A marker replaced by a FIFO must not wedge the reclaimer: the marker
// is opened non-blocking and rejected for not being a regular file.
func TestReclaimNeverBlocksOnFifoMarker(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, DirPrefix+"fifo")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, MarkerName), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(dir, at, at); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() { done <- Reclaim(root, time.Now(), nil) }()
	select {
	case n := <-done:
		if n != 0 {
			t.Fatalf("reclaimed %d, want 0", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("reclaim blocked on a FIFO marker")
	}
	if _, err := os.Lstat(dir); err != nil {
		t.Fatalf("unowned FIFO residue must stay: %v", err)
	}
}

// An explicitly unlocked reclaimer never releases the residue's lock via
// LOCK_UN; the close alone decides, so an inherited descriptor keeps its
// exclusion. Prove it by holding the lock on a second descriptor: after
// the first is closed, the flock must still be held by nothing and be
// freely acquirable — and while held, not.
func TestFlockExclusionAcrossDescriptors(t *testing.T) {
	root := t.TempDir()
	lock, tmp, err := Create(root, DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	second, err := os.Open(filepath.Join(tmp, MarkerName))
	if err != nil {
		t.Fatal(err)
	}
	tryLock := func(f *os.File) error { return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) }
	if e := tryLock(second); e == nil {
		t.Fatalf("held lock must exclude a second descriptor")
	} else if !errorsIsWouldBlock(e) {
		t.Fatalf("exclusion must be EWOULDBLOCK: %v", e)
	}
	Unlock(lock) // close only
	if e := tryLock(second); e != nil {
		t.Fatalf("close must release the flock for the next holder: %v", e)
	}
	second.Close()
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
	if err := os.Symlink(external, link); err != nil {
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

func errorsIsWouldBlock(err error) bool {
	return err == syscall.EWOULDBLOCK
}
