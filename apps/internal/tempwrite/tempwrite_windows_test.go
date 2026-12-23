//go:build windows

package tempwrite

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// Windows has no per-file mode bits in the POSIX sense: a writable file
// reports 0666 and a read-only one reports 0444, whatever was requested.
func wantedMode(mode os.FileMode) os.FileMode {
	if mode&0o200 != 0 {
		return 0o666
	}
	return 0o444
}

// A target held open by another handle must not be silently replaced:
// the commit rename surfaces as an os.LinkError whose underlying errno
// is the sharing violation (or access denied, depending on the share
// mode), the target keeps its old content, and once the handle closes a
// retry succeeds.
func TestSaveHeldTargetSurfacesSharingViolation(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "state.json")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	held, err := os.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	err = Save(target, root, 0o600, func(w io.Writer) error {
		_, werr := w.Write([]byte("new"))
		return werr
	})
	if err == nil {
		held.Close()
		t.Fatalf("a held target must fail the save")
	}
	var lerr *os.LinkError
	if !errors.As(err, &lerr) {
		held.Close()
		t.Fatalf("save over a held target must be an os.LinkError: %T %v", err, err)
	}
	var errno syscall.Errno
	if !errors.As(lerr.Err, &errno) || (errno != windows.ERROR_SHARING_VIOLATION && errno != syscall.ERROR_ACCESS_DENIED) {
		held.Close()
		t.Fatalf("underlying error must be sharing violation or access denied: %v", lerr.Err)
	}
	raw, rerr := os.ReadFile(target)
	if rerr != nil || string(raw) != "old" {
		held.Close()
		t.Fatalf("held target must keep its old content: %q %v", raw, rerr)
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	if err := Save(target, root, 0o600, func(w io.Writer) error {
		_, werr := w.Write([]byte("new"))
		return werr
	}); err != nil {
		t.Fatalf("save after the handle closed: %v", err)
	}
	raw, rerr = os.ReadFile(target)
	if rerr != nil || string(raw) != "new" {
		t.Fatalf("retry must replace the target: %q %v", raw, rerr)
	}
}

// testDirectoryLink creates one directory link: a junction, the ordinary
// user-creatable directory link on Windows — no privilege required.
func testDirectoryLink(target, link string) error {
	out, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		return fmt.Errorf("mklink /J %s %s: %v: %s", link, target, err, out)
	}
	return nil
}

// ageDirectoryLink sets the link entry's own times: on Windows this
// needs FILE_WRITE_ATTRIBUTES opened on the junction itself with the
// reparse point flag, never following it to the target.
func ageDirectoryLink(link string, at time.Time) error {
	pathp, err := windows.UTF16PtrFromString(link)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(pathp,
		windows.FILE_WRITE_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	ft := windows.NsecToFiletime(at.UnixNano())
	return windows.SetFileTime(h, nil, &ft, &ft)
}

// A tmp that is itself a directory junction is refused before anything
// is removed: the external target and its content stay exactly as they
// are, and the original locked directory keeps its marker.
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
	link := filepath.Join(root, DirPrefix+"linked")
	if err := testDirectoryLink(external, link); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(link)
	if err := CleanupWith(link, lock, rootRemove); err == nil {
		t.Fatalf("a linked tmp must be refused")
	}
	raw, rerr := os.ReadFile(victim)
	if rerr != nil || string(raw) != "business data" {
		t.Fatalf("external content must stay untouched: %q %v", raw, rerr)
	}
	if _, lerr := os.Lstat(tmp); lerr != nil {
		t.Fatalf("the original locked directory must stay untouched: %v", lerr)
	}
	if !MarkMatches(tmp) {
		t.Fatalf("the original directory must keep its marker")
	}
}

// A prefixed entry that is itself a directory junction to an external
// directory holding business files, and a real stale directory holding
// an unknown interior file, are both outside the mechanism's ownership:
// the reclaim round reclaims nothing and both stay exactly as they are.
func TestReclaimKeepsSymlinkAndUnknownInterior(t *testing.T) {
	root := t.TempDir()
	external := t.TempDir()
	business := filepath.Join(external, "business.dat")
	if err := os.WriteFile(business, []byte("business data"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, DirPrefix+"linked")
	if err := testDirectoryLink(external, link); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(link)
	at := time.Now().Add(-25 * time.Hour)
	if err := ageDirectoryLink(link, at); err != nil {
		t.Fatal(err)
	}
	// A real stale residue whose interior holds an unknown file is not a
	// crash residue of this mechanism and must never be removed.
	unknown := buildStaleResidue(t, root, DirPrefix)
	if err := os.WriteFile(filepath.Join(unknown, "mystery"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Writing "mystery" refreshes the directory's mtime: re-age it so the
	// residue is actually old enough to be inspected and noted.
	if err := os.Chtimes(unknown, at, at); err != nil {
		t.Fatal(err)
	}
	var notes []string
	if n := Reclaim(root, time.Now(), func(s string) { notes = append(notes, s) }); n != 0 {
		t.Fatalf("reclaimed %d, want 0", n)
	}
	if !strings.Contains(strings.Join(notes, " "), "unowned") {
		t.Fatalf("the unknown-interior residue must be inspected and noted: %q", notes)
	}
	if raw, err := os.ReadFile(business); err != nil || string(raw) != "business data" {
		t.Fatalf("external business file must stay untouched: %q %v", raw, err)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("junction entry must stay: %v", err)
	}
	if _, err := os.Lstat(unknown); err != nil {
		t.Fatalf("unknown-interior residue must stay: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(unknown, "mystery")); err != nil {
		t.Fatalf("unknown interior file must stay: %v", err)
	}
}

// A marker that is a directory junction — never a regular file — and a
// marker holding oversized content that is not the directory's own name
// both carry no ownership evidence: MarkMatches refuses both.
func TestMarkMatchesRejectsSymlinkedAndOversizedMarker(t *testing.T) {
	root := t.TempDir()
	external := t.TempDir()
	if err := os.WriteFile(filepath.Join(external, "data"), []byte("business data"), 0o600); err != nil {
		t.Fatal(err)
	}
	lock, tmp, err := Create(root, DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	Unlock(lock)
	marker := filepath.Join(tmp, MarkerName)
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := testDirectoryLink(external, marker); err != nil {
		t.Fatal(err)
	}
	if MarkMatches(tmp) {
		t.Fatalf("a junction marker must not match")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	oversized := strings.Repeat("x", markerReadLimit+1)
	if err := os.WriteFile(marker, []byte(oversized), 0o600); err != nil {
		t.Fatal(err)
	}
	if MarkMatches(tmp) {
		t.Fatalf("an oversized marker must not match")
	}
	if err := os.WriteFile(marker, []byte(filepath.Base(tmp)+oversized), 0o600); err != nil {
		t.Fatal(err)
	}
	if MarkMatches(tmp) {
		t.Fatalf("a marker with trailing content must not match")
	}
}

// A save whose cleanup cannot confirm ownership — a mystery file the
// write callback left in the temp directory — still reports success and
// leaves the committed target in place; the residue stays behind with
// its marker for a later reclaim.
func TestSaveSucceedsWhenCleanupCannotConfirmOwnership(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "state.json")
	err := Save(target, root, 0o600, func(w io.Writer) error {
		if _, err := w.Write([]byte("saved")); err != nil {
			return err
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), DirPrefix) {
				return os.WriteFile(filepath.Join(root, e.Name(), "mystery"), []byte("x"), 0o600)
			}
		}
		return fmt.Errorf("no temp directory found")
	})
	if err != nil {
		t.Fatalf("a cleanup doubt must never fail a committed save: %v", err)
	}
	if raw, rerr := os.ReadFile(target); rerr != nil || string(raw) != "saved" {
		t.Fatalf("committed target must hold the payload: %q %v", raw, rerr)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	residue := 0
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), DirPrefix) {
			continue
		}
		residue++
		tmp := filepath.Join(root, e.Name())
		if !MarkMatches(tmp) {
			t.Fatalf("residue %s must keep its matching marker", e.Name())
		}
		if _, err := os.Lstat(filepath.Join(tmp, "mystery")); err != nil {
			t.Fatalf("residue must keep the mystery file: %v", err)
		}
	}
	if residue != 1 {
		t.Fatalf("exactly one residue must remain, got %d", residue)
	}
}

// A locked residue and an unowned one are no longer silent skips: each
// leaves one bounded single-line note carrying the fixed phase and the
// reason category only — never the object path, any interior content or
// a raw error. The names below carry a fake secret to prove nothing of
// the path leaks. Windows cannot rename a directory whose lock handle
// is still open, so the locked residue is created directly under its
// secret-bearing name.
func TestReclaimNotesHidePathAndSecret(t *testing.T) {
	const secret = "SECRET-cv-live-token-42"
	root := t.TempDir()
	lock, tmp, err := Create(root, DirPrefix+secret+"-secret-tail")
	if err != nil {
		t.Fatal(err)
	}
	defer Unlock(lock)
	at := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(tmp, at, at); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(root, DirPrefix+"foreign-"+secret)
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
	if n := Reclaim(root, time.Now().Add(ReclaimAfter+time.Hour), func(s string) { notes = append(notes, s) }); n != 0 {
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
	if _, err := os.Lstat(tmp); err != nil {
		t.Fatalf("locked residue must stay: %v", err)
	}
	if _, err := os.Lstat(foreign); err != nil {
		t.Fatalf("unowned residue must stay: %v", err)
	}
}
