// Package tempwrite is the one atomic-save mechanism shared by the
// server, the connector and the team archiver. Every save goes through a
// fresh private temp directory under one managed root, holds a
// non-blocking flock on an ownership marker from creation until the write
// ends, and renames the payload onto its target. A crash leaves the
// marked directory behind; a restart reclaims only strictly stale,
// same-user, unlocked directories whose marker matches the directory name
// and whose interior holds nothing unknown. Residue from older naming
// schemes carries no ownership evidence and is never touched, and no
// sweep ever follows a symlink out of the managed root.
package tempwrite

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	// DirPrefix marks temp directories this mechanism created.
	DirPrefix = ".tmpwrite-"
	// MarkerName is the ownership marker inside every temp directory;
	// its content is the directory's own name.
	MarkerName = ".tmpwrite-owner"
	// PayloadName is the file that ends up renamed onto the target.
	PayloadName = "payload"
	// ReclaimAfter is the strict minimum age of reclaimable residue. A
	// younger residue may still belong to a writer, including one that
	// has not restarted yet.
	ReclaimAfter = 24 * time.Hour
	// markerReadLimit bounds how much of a marker is ever read; a
	// matching name is far shorter.
	markerReadLimit = 512
)

// Create makes a fresh, marked temp directory under dir and returns the
// lock file — locked LOCK_EX|LOCK_NB, held by the caller until the write
// ends — and the directory path. The marker content is the directory's
// own name, so a later sweep can confirm the directory was produced by
// this mechanism and not merely named like one.
func Create(dir, prefix string) (*os.File, string, error) {
	// The root must already exist as a real directory: its owner (Server
	// New, newStore, the team archive entry) creates it, so Create never
	// resurrects a vanished directory — a persistence failure must stay a
	// failure, not silently rebuild the state tree. A linked root —
	// tmp -> state/proxy, an artifacts root, a hash directory — is outside
	// this mechanism's ownership and is refused before anything is created
	// behind the link.
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, "", err
	}
	if !info.Mode().IsDir() {
		return nil, "", fmt.Errorf("temp root is not a managed directory")
	}
	tmp, err := os.MkdirTemp(dir, prefix)
	if err != nil {
		return nil, "", err
	}
	marker, err := os.OpenFile(filepath.Join(tmp, MarkerName), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		os.Remove(tmp)
		return nil, "", err
	}
	if _, err := marker.WriteString(filepath.Base(tmp)); err != nil {
		marker.Close()
		releaseTemp(tmp)
		return nil, "", err
	}
	if err := flock(marker); err != nil {
		marker.Close()
		releaseTemp(tmp)
		return nil, "", err
	}
	return marker, tmp, nil
}

// releaseTemp removes one just-created, failed temp directory: the
// self-made marker first, then the now-empty directory.
func releaseTemp(tmp string) {
	os.Remove(filepath.Join(tmp, MarkerName))
	os.Remove(tmp)
}

// Unlock closes the lock file of a temp directory. The kernel releases
// the flock on close; an explicit LOCK_UN is deliberately avoided so a
// descriptor inherited by a child keeps its lock for the child's
// lifetime and a reclaimer never sees the residue as free too early.
func Unlock(lock *os.File) { lock.Close() }

func flock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// SameUser reports whether info belongs to the current effective user.
func SameUser(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Geteuid())
}

// MarkMatches reports whether tmpPath carries this mechanism's marker:
// a regular file — never a symlink (O_NOFOLLOW) — whose content is the
// directory's own name and nothing more.
func MarkMatches(tmpPath string) bool {
	f, err := os.OpenFile(filepath.Join(tmpPath, MarkerName), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	return markMatches(f, filepath.Base(tmpPath))
}

// markMatches reads the marker bounded through an already open, locked
// descriptor.
func markMatches(f *os.File, name string) bool {
	raw := make([]byte, markerReadLimit)
	n, err := io.ReadFull(io.LimitReader(f, markerReadLimit), raw)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return false
	}
	return string(raw[:n]) == name
}

// Save writes through write into a fresh marked temp directory under
// tempRoot, syncs it, applies mode, and renames the payload onto path.
// The rename is the commit; Sync and Close errors surface before it, so
// a reported save is on disk. The write is released through Finish: an
// anchored cleanup under the held lock, then Unlock. A cleanup failure
// after the commit never changes the return value; it is recorded as a
// redacted diagnostic and the residue stays for a later reclaim.
func Save(path, tempRoot string, mode fs.FileMode, write func(io.Writer) error) error {
	staged, err := Stage(path, tempRoot, mode, write)
	if err != nil {
		return err
	}
	defer func() { Note(staged.Cancel()) }()
	return staged.Commit()
}

// Staged is one write whose payload sits complete and synced in its
// marked temp directory but has not yet been renamed onto the target.
// A caller that must confirm the bytes before replacing a live original
// verifies the staged payload — through PayloadPath — and only then
// Commit; the target keeps its old content until that rename.
type Staged struct {
	lock *os.File
	tmp  string
	path string
}

// Stage writes through write into a fresh marked temp directory under
// tempRoot, syncs the payload and pins the mode, and returns the staged
// write without renaming anything. On any write failure the residue is
// released under the held lock and no Staged is returned.
func Stage(path, tempRoot string, mode fs.FileMode, write func(io.Writer) error) (*Staged, error) {
	lock, tmp, err := Create(tempRoot, DirPrefix)
	if err != nil {
		return nil, err
	}
	st := &Staged{lock: lock, tmp: tmp, path: path}
	if err := stagePayload(tmp, mode, write); err != nil {
		Note(Finish(lock, tmp))
		return nil, err
	}
	return st, nil
}

// PayloadPath is the staged payload's on-disk path for read-back
// verification. It is meaningful only before Commit.
func (st *Staged) PayloadPath() string { return filepath.Join(st.tmp, PayloadName) }

// Commit renames the verified payload onto the target: the commit point.
// After Commit the staged write is spent and must not be reused.
func (st *Staged) Commit() error {
	return os.Rename(st.PayloadPath(), st.path)
}

// Cancel releases an uncommitted staged write and returns the anchored
// cleanup result: a redacted category or nil.
func (st *Staged) Cancel() error {
	err := Finish(st.lock, st.tmp)
	st.lock = nil
	return err
}

// stagePayload writes, syncs and pins the payload inside an already
// created marked temp directory, leaving the commit rename to the
// caller.
func stagePayload(tmp string, mode fs.FileMode, write func(io.Writer) error) error {
	payload, err := os.OpenFile(filepath.Join(tmp, PayloadName), os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	err = write(payload)
	if err == nil {
		err = payload.Sync()
	}
	if closeErr := payload.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	// The mode given to OpenFile passes through the umask; the chmod
	// pins the caller's permissions exactly.
	return os.Chmod(filepath.Join(tmp, PayloadName), mode)
}

// Reclaim removes one round of interrupted-write residue from dir — a
// single non-recursive scan — and returns how many directories it
// reclaimed. Payload-mechanism semantics: the interior must hold only
// files this mechanism writes.
func Reclaim(dir string, now time.Time, warn func(string)) int {
	return ReclaimWith(dir, DirPrefix, InteriorKnown, rootRemove, now, warn)
}

// ReclaimWith is the one scan-and-reclaim core. Only entries are touched
// that carry prefix, are real directories of this user in a real
// directory (the scan root itself is never a symlink), are strictly past
// ReclaimAfter, carry a matching marker, hold nothing unknown when
// interior is set, and are unlocked at sweep time — confirmed again after
// the lock is taken, so nothing is removed on stale evidence. Anything
// else stays exactly as it is, and a failed reclamation keeps the residue
// for a later retry. remove is injected so the failure path is testable
// without manufacturing permission holes.
func ReclaimWith(dir, prefix string, interior func(string) bool, remove func(*os.Root, string) error, now time.Time, warn func(string)) int {
	entries, err := readRoot(dir, warn)
	if err != nil {
		return 0
	}
	reclaimed := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, prefix) {
			continue // fresh, foreign, legacy-named entries are never ours
		}
		path := filepath.Join(dir, name)
		info, err := e.Info() // lstat: a symlinked name is never followed
		if err != nil {
			note(warn, "scan", cause(err))
			continue
		}
		if !info.Mode().IsDir() || !SameUser(info) {
			continue
		}
		if now.Sub(info.ModTime()) <= ReclaimAfter {
			continue // a recent residue may still belong to a writer
		}
		lock, path, ok := claim(dir, path, info, interior, now, warn)
		if !ok {
			continue
		}
		// The lock is held until the removal has settled: a concurrent
		// writer can never slip in between the confirmation and the
		// removal, and the marker survives until the very last step.
		err = CleanupWith(path, lock, remove)
		Unlock(lock)
		if err != nil {
			note(warn, "reclaim", cause(err))
			continue
		}
		reclaimed++
	}
	return reclaimed
}

// CleanupWith removes one marked temp directory: every interior entry
// first — the marker always last — so any failed removal keeps the
// ownership marker and the directory stays reclaimable. It verifies the
// passed lock against the marker (same regular file) and anchors every
// interior operation in os.OpenRoot(tmp), so a linked tmp or a directory
// swapped in during the cleanup is never touched. The directory itself
// is removed only when it is empty and still the very inode the cleanup
// opened, by name only — never through RemoveAll. Any doubt leaves
// everything as it is. The error is reduced to a redacted category; the
// object path never surfaces. remove is the per-entry removal, injected
// so the failure path is testable without manufacturing permission
// holes.
func CleanupWith(tmp string, lock *os.File, remove func(*os.Root, string) error) error {
	info, err := os.Lstat(tmp)
	if err != nil {
		return redact(err)
	}
	if !info.Mode().IsDir() {
		return fail("linked")
	}
	root, err := os.OpenRoot(tmp)
	if err != nil {
		return redact(err)
	}
	defer root.Close()
	mark, err := lock.Stat()
	if err != nil {
		return redact(err)
	}
	if !mark.Mode().IsRegular() {
		return fail("unowned")
	}
	current, err := root.Lstat(MarkerName)
	if err != nil {
		return redact(err)
	}
	if !current.Mode().IsRegular() || !os.SameFile(mark, current) {
		return fail("unowned")
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return redact(err)
	}
	// A plain staging directory holds only what this mechanism wrote:
	// the marker and the payload. Anything else means the interior is
	// not ours alone, and the scene is preserved untouched. A model
	// work directory (cv-model-*) is the CLI's workspace and may hold
	// its own subdirectories, so it is exempt.
	if strings.HasPrefix(filepath.Base(tmp), DirPrefix) {
		for _, e := range entries {
			if e.Name() != MarkerName && e.Name() != PayloadName {
				return fail("unknown")
			}
		}
	}
	for _, e := range entries {
		if e.Name() == MarkerName {
			continue
		}
		if err := remove(root, e.Name()); err != nil {
			return redact(err)
		}
	}
	// Every ordinary entry is gone. Before the marker — the last line
	// of ownership evidence — is given up, the directory must still
	// be the very inode this cleanup opened, and the marker must
	// still be the very file the lock was verified against. Any
	// change keeps the marker and stops here.
	fresh, err := os.Lstat(tmp)
	if err != nil {
		return redact(err)
	}
	if !os.SameFile(info, fresh) {
		return fail("changed")
	}
	markNow, err := root.Lstat(MarkerName)
	if err != nil {
		return redact(err)
	}
	if !os.SameFile(mark, markNow) {
		return fail("unowned")
	}
	// The production removal unlinks the marker — never descends into
	// it — while an injected remove stays on the same path for the
	// failure tests.
	if err := remove(root, MarkerName); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return redact(err)
	}
	// The final step removes an empty directory by name only: it must
	// still be the very inode this cleanup opened, and RemoveAll is
	// deliberately avoided so a swapped-in directory is never descended.
	fresh, err = os.Lstat(tmp)
	if err != nil {
		return redact(err)
	}
	if !os.SameFile(info, fresh) {
		return fail("changed")
	}
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return redact(err)
	}
	return nil
}

// rootRemove is the production removal of one anchored entry: the
// ownership marker is unlinked, never descended, and everything else is
// removed recursively.
func rootRemove(root *os.Root, name string) error {
	if name == MarkerName {
		return root.Remove(name)
	}
	return root.RemoveAll(name)
}

// Finish releases one finished write: the anchored cleanup of the marked
// temp directory under its held lock, then Unlock. The returned error,
// if any, is a redacted category — the payload was committed or refused
// before the cleanup started, independently of it.
func Finish(lock *os.File, tmp string) error {
	err := CleanupWith(tmp, lock, rootRemove)
	Unlock(lock)
	return err
}

// Note records one redacted cleanup diagnostic on a single bounded line.
// Callers pass Finish's result; a committed write is never failed for a
// cleanup doubt, the operator only ever sees the category.
func Note(err error) {
	if err == nil {
		return
	}
	os.Stderr.WriteString("tempwrite " + err.Error() + "\n")
}

// cleanupError carries a redacted category so the classification stays
// available until the note is written: a permission failure still reads
// "denied" after the raw cause has been dropped.
type cleanupError struct{ category string }

func (e cleanupError) Error() string { return "tempwrite cleanup " + e.category }

// fail is a cleanup refusal that never had a raw cause.
func fail(category string) error { return cleanupError{category} }

// redact reduces a cleanup failure to a fixed category; the underlying
// text carries the object path and is never surfaced.
func redact(err error) error {
	if err == nil {
		return nil
	}
	var ce cleanupError
	if errors.As(err, &ce) {
		return ce
	}
	return cleanupError{cause(err)}
}

// readRoot lists the scan root without following a symlinked root: a
// root that is itself a link (tmp -> state/proxy, an artifacts root, a
// hash directory) is outside this mechanism's ownership and is never
// scanned.
func readRoot(dir string, warn func(string)) ([]os.DirEntry, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			note(warn, "scan", cause(err))
		}
		return nil, err
	}
	if !info.Mode().IsDir() {
		note(warn, "scan", "linked")
		return nil, fmt.Errorf("not a managed directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		note(warn, "scan", cause(err))
		return nil, err
	}
	return entries, nil
}

// claim takes the marker's flock and re-verifies every ownership fact
// under the lock: the marker is a regular file of this user read bounded
// through the locked descriptor (never through a FIFO or a symlink), the
// path still resolves to that very file (os.SameFile), the directory is
// unchanged, and — strictly re-checked — still past ReclaimAfter. Any
// doubt leaves the residue untouched.
func claim(dir, path string, info fs.FileInfo, interior func(string) bool, now time.Time, warn func(string)) (*os.File, string, bool) {
	own := info.Sys().(*syscall.Stat_t)
	markerPath := filepath.Join(path, MarkerName)
	// O_NONBLOCK so a marker replaced by a FIFO can never wedge the scan.
	lock, err := os.OpenFile(markerPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		note(warn, "open", cause(err))
		return nil, "", false
	}
	if err := flock(lock); err != nil {
		Unlock(lock)
		note(warn, "reclaim", "locked")
		return nil, "", false // an active writer holds it
	}
	mark, err := lock.Stat()
	if err != nil || !mark.Mode().IsRegular() || !SameUser(mark) {
		Unlock(lock)
		note(warn, "reclaim", "unowned")
		return nil, "", false
	}
	current, err := os.Lstat(markerPath)
	if err != nil || !os.SameFile(mark, current) {
		Unlock(lock)
		note(warn, "reclaim", "changed")
		return nil, "", false
	}
	if !markMatches(lock, filepath.Base(path)) {
		Unlock(lock)
		note(warn, "reclaim", "unowned")
		return nil, "", false
	}
	fresh, err := os.Lstat(path)
	if err != nil || !fresh.Mode().IsDir() || !SameUser(fresh) || fresh.Sys().(*syscall.Stat_t).Dev != own.Dev || fresh.Sys().(*syscall.Stat_t).Ino != own.Ino || now.Sub(fresh.ModTime()) <= ReclaimAfter {
		Unlock(lock)
		note(warn, "reclaim", "changed")
		return nil, "", false
	}
	if interior != nil && !interior(path) {
		Unlock(lock)
		note(warn, "reclaim", "unowned")
		return nil, "", false
	}
	return lock, path, true
}

// InteriorKnown reports whether every entry of the residue is a regular
// known file of this mechanism; anything else means the directory is not
// a crash residue of this mechanism and must not be removed.
func InteriorKnown(tmpPath string) bool {
	entries, err := os.ReadDir(tmpPath)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.Name() != MarkerName && e.Name() != PayloadName {
			return false
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

// cause reduces an error to an operator-facing category; the raw text is
// never logged alone.
func cause(err error) string {
	var ce cleanupError
	if errors.As(err, &ce) {
		return ce.category
	}
	switch {
	case errors.Is(err, os.ErrPermission):
		return "denied"
	case errors.Is(err, syscall.EWOULDBLOCK):
		return "locked"
	case errors.Is(err, fs.ErrNotExist):
		return "gone"
	default:
		return "failed"
	}
}

// note keeps the fixed phase and the redacted reason category on one
// bounded line; the object path and any raw error text never surface.
func note(warn func(string), phase, category string) {
	if warn == nil {
		return
	}
	warn(phase + " " + category)
}
