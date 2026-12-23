//go:build !windows

package tempwrite

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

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

func wantedMode(mode os.FileMode) os.FileMode { return mode }

// testDirectoryLink creates one directory link: a symlink on Unix.
func testDirectoryLink(target, link string) error {
	return os.Symlink(target, link)
}

// ageDirectoryLink sets the link entry's own times: on Unix this is the
// ordinary os.Chtimes on the link itself.
func ageDirectoryLink(link string, at time.Time) error {
	return os.Chtimes(link, at, at)
}

func errorsIsWouldBlock(err error) bool {
	return err == syscall.EWOULDBLOCK
}

func TestSameUserAndMarkMatches(t *testing.T) {
	root := t.TempDir()
	lock, tmp, err := Create(root, DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer Unlock(lock)
	info, err := os.Lstat(tmp)
	if err != nil || !SameUser(info) {
		t.Fatalf("own directory must count as same user: %v %v", info, err)
	}
	if !MarkMatches(tmp) {
		t.Fatalf("fresh Create must match its own marker")
	}
	// A second descriptor for the same file must be denied: exclusion
	// works across holders, including within one process.
	second, err := os.Open(filepath.Join(tmp, MarkerName))
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if err := syscall.Flock(int(second.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		t.Fatalf("Create must hold the lock")
	}
}

// A directory swapped in over the tmp path during the cleanup is never
// the one this write owns: the anchored operations stay on the original
// inode and the swapped-in content survives.
func TestCleanupWithAnchorsSwappedInDirectory(t *testing.T) {
	root := t.TempDir()
	lock, tmp, err := Create(root, DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer Unlock(lock)
	if err := os.WriteFile(filepath.Join(tmp, PayloadName), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "other")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "keep"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	err = CleanupWith(tmp, lock, func(r *os.Root, name string) error {
		calls++
		if calls == 1 {
			if e := os.Rename(tmp, filepath.Join(root, "swapped")); e != nil {
				return e
			}
			if e := os.Rename(other, tmp); e != nil {
				return e
			}
		}
		return r.RemoveAll(name)
	})
	if err == nil {
		t.Fatalf("a swapped-in directory must not be removed")
	}
	if _, lerr := os.Lstat(filepath.Join(tmp, "keep")); lerr != nil {
		t.Fatalf("swapped-in content must survive: %v", lerr)
	}
	if _, lerr := os.Lstat(filepath.Join(root, "swapped")); lerr != nil {
		t.Fatalf("the anchored directory itself must survive under its new name: %v", lerr)
	}
	if _, lerr := os.Lstat(filepath.Join(root, "swapped", MarkerName)); lerr != nil {
		t.Fatalf("the anchored directory keeps its marker for retry: %v", lerr)
	}
}

// A tmp that is itself a link is refused before anything is removed: the
// external target and its content stay exactly as they are.
func TestCleanupWithRefusesLinkedTmp(t *testing.T) {
	root := t.TempDir()
	external := t.TempDir()
	victim := filepath.Join(external, "data")
	if err := os.WriteFile(victim, []byte("business data"), 0o600); err != nil {
		t.Fatal(err)
	}
	lock, tmp, err := Create(root, DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer Unlock(lock)
	if err := os.WriteFile(filepath.Join(tmp, PayloadName), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, tmp+".real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, tmp); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmp)
	if err := CleanupWith(tmp, lock, func(r *os.Root, name string) error { return r.RemoveAll(name) }); err == nil {
		t.Fatalf("a linked tmp must be refused")
	}
	raw, rerr := os.ReadFile(victim)
	if rerr != nil || string(raw) != "business data" {
		t.Fatalf("external content must stay untouched: %q %v", raw, rerr)
	}
	if _, lerr := os.Lstat(tmp + ".real"); lerr != nil {
		t.Fatalf("the real directory must stay untouched: %v", lerr)
	}
}

// A write callback that removes its own marker leaves the cleanup unable
// to confirm ownership: the rename has already committed the payload, so
// Save still succeeds and the residue stays for a manual or reclaim retry.
func TestSaveSucceedsWhenCleanupCannotConfirmOwnership(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "out")
	err := Save(target, root, 0o600, func(w io.Writer) error {
		if _, werr := w.Write([]byte("committed")); werr != nil {
			return werr
		}
		marks, gerr := filepath.Glob(filepath.Join(root, DirPrefix+"*", MarkerName))
		if gerr != nil || len(marks) != 1 {
			return errors.New("test setup: marker not found")
		}
		return os.Remove(marks[0])
	})
	if err != nil {
		t.Fatalf("a committed save must not fail on later cleanup doubt: %v", err)
	}
	raw, rerr := os.ReadFile(target)
	if rerr != nil || string(raw) != "committed" {
		t.Fatalf("target must hold the committed payload: %q %v", raw, rerr)
	}
	left, gerr := filepath.Glob(filepath.Join(root, DirPrefix+"*"))
	if gerr != nil || len(left) != 1 {
		t.Fatalf("the residue must stay for manual or reclaim retry: %q %v", left, gerr)
	}
}
func TestReclaimKeepsSymlinkAndUnknownInterior(t *testing.T) {
	root := t.TempDir()
	victim := filepath.Join(root, "elsewhere")
	os.WriteFile(victim, []byte("business data"), 0o600)
	link := filepath.Join(root, DirPrefix+"link")
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	markOld(t, link, time.Now().Add(-25*time.Hour))
	// An interior entry this mechanism never writes makes the directory
	// foreign regardless of the matching marker.
	oddLock, odd, _ := Create(root, DirPrefix)
	Unlock(oddLock)
	os.WriteFile(filepath.Join(odd, "stranger.json"), []byte("x"), 0o600)
	os.Symlink(victim, filepath.Join(odd, "dangling"))
	markOld(t, odd, time.Now().Add(-25*time.Hour))
	if n := Reclaim(root, time.Now(), nil); n != 0 {
		t.Fatalf("reclaimed %d, want 0", n)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("symlink residue must stay: %v", err)
	}
	raw, _ := os.ReadFile(victim)
	if string(raw) != "business data" {
		t.Fatalf("link target was modified: %q", raw)
	}
	if _, err := os.Lstat(odd); err != nil {
		t.Fatalf("unknown-interior directory must stay: %v", err)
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
