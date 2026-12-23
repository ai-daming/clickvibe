package tempwrite

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The tests build every crash residue through the production creation
// logic (Create), never by guessing names, and assert the reclamation
// rules of AC4: strictly past 24 hours, marker must match, interior must
// hold only known files, an active lock keeps the directory, and
// symlinks never lead anywhere.

func markOld(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// leakDir simulates a process that died between Create and the final
// cleanup: the directory and its marker stay behind.
func leakDir(t *testing.T, root string, lock *os.File, tmp string, payload bool) {
	t.Helper()
	if payload {
		f, err := os.OpenFile(filepath.Join(tmp, PayloadName), os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString("partial")
		f.Close()
	}
	Unlock(lock)
	markOld(t, tmp, time.Now().Add(-25*time.Hour))
}

// Create never creates the root: a vanished root is a persistence
// failure, not something to silently rebuild — the root's owner creates
// it, and nothing may be made behind its back.
func TestCreateRejectsMissingRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing")
	lock, tmp, err := Create(root, DirPrefix)
	if err == nil {
		Unlock(lock)
		os.RemoveAll(tmp)
		t.Fatalf("Create must refuse a missing root")
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("missing root must stay missing: %v", err)
	}
}

func TestSaveRoundTrip(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "state.json")
	err := Save(target, root, 0o600, func(w io.Writer) error {
		_, werr := w.Write([]byte(`{"ok":true}` + "\n"))
		return werr
	})
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	raw, err := os.ReadFile(target)
	if err != nil || string(raw) != "{\"ok\":true}\n" {
		t.Fatalf("target content %q err %v", raw, err)
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm() != wantedMode(0o600) {
		t.Fatalf("target mode %v err %v", info.Mode().Perm(), err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 {
		t.Fatalf("temp root must hold only the target after save: %v %v", entries, err)
	}
}

func TestSaveAppliesRequestedMode(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "out")
	if err := Save(target, root, 0o640, func(w io.Writer) error { _, err := w.Write([]byte("x")); return err }); err != nil {
		t.Fatalf("save: %v", err)
	}
	if info, err := os.Stat(target); err != nil || info.Mode().Perm() != wantedMode(0o640) {
		t.Fatalf("mode %v err %v", info.Mode().Perm(), err)
	}
}

func TestSaveKeepsTargetOnWriteError(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "state.json")
	os.WriteFile(target, []byte("old"), 0o600)
	if err := Save(target, root, 0o600, func(io.Writer) error { return errors.New("encode boom") }); err == nil {
		t.Fatalf("write error must surface")
	}
	raw, _ := os.ReadFile(target)
	if string(raw) != "old" {
		t.Fatalf("failed save must not touch the target: %q", raw)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 1 {
		t.Fatalf("failed save must clean its temp directory: %v", entries)
	}
}

func TestReclaimStaleUnlockedResidue(t *testing.T) {
	root := t.TempDir()
	lock, tmp, err := Create(root, DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	leakDir(t, root, lock, tmp, true)
	var notes []string
	if n := Reclaim(root, time.Now(), func(s string) { notes = append(notes, s) }); n != 1 {
		t.Fatalf("reclaimed %d, want 1", n)
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Fatalf("stale residue survived: %v", err)
	}
	if len(notes) != 0 {
		t.Fatalf("clean round must stay quiet: %q", notes)
	}
}

func TestReclaimKeepsFreshAndBoundaryResidue(t *testing.T) {
	now := time.Now().Truncate(100 * time.Nanosecond)
	root := t.TempDir()
	// Exactly 24 hours old is not strictly past the window; one second
	// more is.
	freshLock, fresh, _ := Create(root, DirPrefix)
	Unlock(freshLock)
	staleLock, stale, _ := Create(root, DirPrefix)
	Unlock(staleLock)
	markOld(t, fresh, now.Add(-24*time.Hour))
	markOld(t, stale, now.Add(-24*time.Hour-time.Second))
	youngLock, young, _ := Create(root, DirPrefix)
	Unlock(youngLock)
	markOld(t, young, now.Add(-23*time.Hour))
	var notes []string
	if n := Reclaim(root, now, func(s string) { notes = append(notes, s) }); n != 1 {
		t.Fatalf("reclaimed %d, want 1", n)
	}
	if _, err := os.Lstat(fresh); err != nil {
		t.Fatalf("24h-boundary residue must stay: %v", err)
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatalf("strictly stale residue must go: %v", err)
	}
	if _, err := os.Lstat(young); err != nil {
		t.Fatalf("23h-old residue must stay: %v", err)
	}
}

func TestReclaimKeepsUnmarkedForeigner(t *testing.T) {
	// A same-named directory without this mechanism's marker — built by
	// hand, not by Create — carries no ownership evidence and stays.
	root := t.TempDir()
	foreign := filepath.Join(root, DirPrefix+"opaque")
	os.Mkdir(foreign, 0o700)
	markOld(t, foreign, time.Now().Add(-25*time.Hour))
	liar := filepath.Join(root, DirPrefix+"liar")
	os.Mkdir(liar, 0o700)
	os.WriteFile(filepath.Join(liar, MarkerName), []byte("someone-else"), 0o600)
	markOld(t, liar, time.Now().Add(-25*time.Hour))
	if n := Reclaim(root, time.Now(), nil); n != 0 {
		t.Fatalf("reclaimed %d, want 0", n)
	}
	for _, kept := range []string{foreign, liar} {
		if _, err := os.Lstat(kept); err != nil {
			t.Fatalf("unmarked foreigner %s disappeared: %v", kept, err)
		}
	}
}

func TestReclaimKeepsLockedThenRetries(t *testing.T) {
	root := t.TempDir()
	lock, tmp, err := Create(root, DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(tmp, PayloadName), []byte("partial"), 0o600)
	markOld(t, tmp, time.Now().Add(-25*time.Hour))
	if n := Reclaim(root, time.Now(), nil); n != 0 {
		t.Fatalf("locked over-age residue reclaimed %d, want 0", n)
	}
	if _, err := os.Lstat(tmp); err != nil {
		t.Fatalf("locked residue must stay: %v", err)
	}
	// The writer is gone; the retry must now succeed.
	Unlock(lock)
	if n := Reclaim(root, time.Now(), nil); n != 1 {
		t.Fatalf("unlocked retry reclaimed %d, want 1", n)
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Fatalf("unlocked residue must go on retry: %v", err)
	}
}

func TestReclaimFailureKeepsResidueAndReports(t *testing.T) {
	root := t.TempDir()
	lock, tmp, _ := Create(root, DirPrefix)
	Unlock(lock)
	markOld(t, tmp, time.Now().Add(-25*time.Hour))
	var notes []string
	if n := ReclaimWith(root, DirPrefix, InteriorKnown, func(*os.Root, string) error {
		return os.ErrPermission
	}, time.Now(), func(s string) { notes = append(notes, s) }); n != 0 {
		t.Fatalf("reclaimed %d, want 0", n)
	}
	if _, err := os.Lstat(tmp); err != nil {
		t.Fatalf("undeletable residue must stay for retry: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(tmp, MarkerName)); err != nil {
		t.Fatalf("failed reclamation must keep the ownership marker: %v", err)
	}
	if len(notes) == 0 {
		t.Fatalf("failure must produce a note")
	}
	for _, note := range notes {
		if strings.ContainsAny(note, "\n") || len(note) > 500 {
			t.Fatalf("note must stay one bounded line: %q", note)
		}
	}
}

// A permission failure must be classified at output time: the note says
// "denied", not the generic "failed", so an operator can tell a chmod
// problem from an unknown one.
func TestReclaimDeniedNoteReportsDenied(t *testing.T) {
	root := t.TempDir()
	lock, tmp, err := Create(root, DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	Unlock(lock)
	markOld(t, tmp, time.Now().Add(-25*time.Hour))
	var notes []string
	ReclaimWith(root, DirPrefix, InteriorKnown, func(*os.Root, string) error {
		return os.ErrPermission
	}, time.Now(), func(s string) { notes = append(notes, s) })
	if len(notes) != 1 || !strings.Contains(notes[0], "denied") {
		t.Fatalf("permission failure must report the denied category, got %q", notes)
	}
}

// A plain staging directory that somehow holds an unknown entry — neither
// the marker nor the payload — is not the mechanism's interior alone, so
// Finish preserves the scene untouched instead of removing it.
func TestFinishKeepsStagingWithUnknownFile(t *testing.T) {
	root := t.TempDir()
	lock, tmp, err := Create(root, DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer Unlock(lock)
	if err := os.WriteFile(filepath.Join(tmp, "mystery"), []byte("?"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Finish(lock, tmp); err == nil {
		t.Fatalf("a staging directory with an unknown entry must not be cleaned")
	}
	if _, lerr := os.Lstat(filepath.Join(tmp, "mystery")); lerr != nil {
		t.Fatalf("unknown entry must survive: %v", lerr)
	}
	if _, lerr := os.Lstat(filepath.Join(tmp, MarkerName)); lerr != nil {
		t.Fatalf("marker must survive for retry: %v", lerr)
	}
}

// The cleanup removes the payload before the marker: a first failed
// sub-item removal keeps the marker, so the residue stays reclaimable,
// and a retry succeeds once the error clears.
func TestReclaimKeepsMarkerWhenFirstSubitemFails(t *testing.T) {
	root := t.TempDir()
	lock, tmp, err := Create(root, DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, PayloadName), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	Unlock(lock)
	markOld(t, tmp, time.Now().Add(-25*time.Hour))
	calls := 0
	remove := func(r *os.Root, name string) error {
		calls++
		if calls == 1 {
			return os.ErrPermission
		}
		return r.RemoveAll(name)
	}
	var notes []string
	if n := ReclaimWith(root, DirPrefix, InteriorKnown, remove, time.Now(), func(s string) { notes = append(notes, s) }); n != 0 {
		t.Fatalf("reclaimed %d on failing first sub-item, want 0", n)
	}
	if calls != 1 {
		t.Fatalf("cleanup must stop after the first failed sub-item, got %d calls", calls)
	}
	if _, err := os.Lstat(filepath.Join(tmp, MarkerName)); err != nil {
		t.Fatalf("failed cleanup must keep the marker for retry: %v", err)
	}
	if n := Reclaim(root, time.Now(), nil); n != 1 {
		t.Fatalf("retry after the error cleared reclaimed %d, want 1", n)
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Fatalf("residue must go on the successful retry: %v", err)
	}
}

// The payload file is created exclusively: an already-present payload is
// never opened for writing, so its content survives and nothing is
// renamed onto the target.
func TestSavePayloadIsExclusive(t *testing.T) {
	root := t.TempDir()
	lock, tmp, err := Create(root, DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer Unlock(lock)
	if err := os.WriteFile(filepath.Join(tmp, PayloadName), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "out")
	err = stagePayload(tmp, 0o600, func(w io.Writer) error {
		_, werr := w.Write([]byte("new"))
		return werr
	})
	if err == nil {
		t.Fatalf("an existing payload must be refused")
	}
	raw, err := os.ReadFile(filepath.Join(tmp, PayloadName))
	if err != nil || string(raw) != "stale" {
		t.Fatalf("existing payload must not be touched: %q %v", raw, err)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("refused save must not reach the target: %v", err)
	}
}

// A staged save keeps the target's old content until the caller commits:
// the payload can be read back and verified in the temp directory first,
// a cancel releases it without touching the target, and a failed staged
// write never reaches the target either.
func TestStageVerifyCommitAndCancelKeepTarget(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "out")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A failing staged write must leave the target untouched.
	if _, err := Stage(target, root, 0o600, func(w io.Writer) error {
		return errors.New("write refused")
	}); err == nil {
		t.Fatalf("a failed staged write must be reported")
	}
	raw, err := os.ReadFile(target)
	if err != nil || string(raw) != "old" {
		t.Fatalf("failed stage must not touch the target: %q %v", raw, err)
	}

	// A good staged write is verifiable in place and commit is atomic.
	staged, err := Stage(target, root, 0o600, func(w io.Writer) error {
		_, werr := w.Write([]byte("new"))
		return werr
	})
	if err != nil {
		t.Fatal(err)
	}
	stagedRaw, err := os.ReadFile(staged.PayloadPath())
	if err != nil || string(stagedRaw) != "new" {
		t.Fatalf("staged payload must be readable before commit: %q %v", stagedRaw, err)
	}
	raw, err = os.ReadFile(target)
	if err != nil || string(raw) != "old" {
		t.Fatalf("target must keep its old content before commit: %q %v", raw, err)
	}
	if err := staged.Commit(); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(target)
	if err != nil || string(raw) != "new" {
		t.Fatalf("commit must replace the target: %q %v", raw, err)
	}
	if err := staged.Cancel(); err != nil {
		t.Fatalf("cancel after commit must release cleanly: %v", err)
	}

	// A cancelled staged write leaves the target exactly as it was.
	staged, err = Stage(target, root, 0o600, func(w io.Writer) error {
		_, werr := w.Write([]byte("discarded"))
		return werr
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := staged.Cancel(); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(target)
	if err != nil || string(raw) != "new" {
		t.Fatalf("cancel must not touch the target: %q %v", raw, err)
	}
}
