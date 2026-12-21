package node

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
)

const (
	teamLogName = "team.log"
	// teamLogCap bounds one live team log and teamLogKeep bounds how many
	// compressed histories survive a rotation. Together they cap the
	// per-claim log footprint well below the sweep's own bounds while
	// keeping a week of diagnosable history. Past the cap the writer
	// rotates instead of dropping: the live log is compressed into the
	// newest history and a fresh file continues, so rotation itself is
	// the only capacity lever and no diagnostics are lost.
	teamLogCap  = 50 << 20
	teamLogKeep = 7
)

// Production rotation notes go through obs.New into the live log
// itself, written straight to the currently held fd past the cap; only a
// low-level unit test injects its own standalone diagnostic writer.
// A failed rotation keeps the held fd — while it is still this system's
// single-link regular file — so the failure note and later output stay
// readable in the live log itself.
//
// note() is called only while the logger's mutex is held (from
// Write/rotateAndNote) or during construction before any other goroutine
// can reach the logger, so its direct fd access stays race-free.
// The child holds spool.lock throughout logging. sweepRuntime therefore
// protects a live team across runner upgrades and reclaims its log with
// the spool, compressed histories included. The compressed archives and
// the live log share one lifecycle — the claim directory's — so there is
// never a second log or a second reclaim mechanism.
//
// openTeamLog opens the claim directory's team.log for the team process
// that holds the claim's spool lock, wrapped in the obs boundary for the
// JSONL format, the attribution and the redaction. Any failure returns a
// discarded logger and a no-op closer: degraded diagnostics, unaffected
// business and unaffected renewal or delivery.
func openTeamLog(dir, token, claim string) (*slog.Logger, io.Closer) {
	l, err := newTeamLog(dir, claim, teamLogCap, teamLogKeep, gzipFile)
	if err != nil {
		return slog.New(slog.DiscardHandler), nopCloser{}
	}
	// Rotation notes share the team log's own lifecycle and redaction:
	// obs.New writes one JSON record per note through diagWriter straight
	// into the currently held live log fd, so the note is always findable
	// where an operator already looks, without recursion and without the
	// lost child stderr.
	l.diagLog = obs.New(diagWriter{l}, "runner", token, claim)
	// A live log already at the cap rotates here, after the diag wiring,
	// so the very first rotation is already recorded in the fresh log.
	if l.n >= l.cap {
		l.rotateAndNote()
	}
	return obs.New(l, "runner", token, claim), l
}

// diagWriter feeds the production rotation notes into the live log's
// currently held fd, appending past the cap; the caller already holds the
// logger mutex, so the direct access stays race-free and writing through
// l.Write can never recurse.
type diagWriter struct{ l *teamLogger }

func (w diagWriter) Write(p []byte) (int, error) {
	if w.l.f == nil {
		return len(p), nil
	}
	n, err := w.l.f.Write(p)
	w.l.n += int64(n)
	return n, err
}

type nopCloser struct{}

func (nopCloser) Close() error { return nil }

// gzipFile compresses src into dst. The caller always passes a unique
// temporary dst, so an interrupted compression leaves at most a stray
// temporary behind and never a truncated archive under the real name.
// The archive carries this program's provenance marker in its header, so
// a rotation only ever shifts archives this system itself produced.
const gzipMark = "clickvibe-teamlog"

func gzipFile(src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.Remove(dst)
		}
	}()
	zw := gzip.NewWriter(out)
	zw.Comment = gzipMark
	_, cerr := io.Copy(zw, in)
	if e := zw.Close(); cerr == nil {
		cerr = e
	}
	if e := out.Close(); cerr == nil {
		cerr = e
	}
	return cerr
}

// gzipOurs reports whether path is a gzip archive this system produced:
// any same-name object without the provenance marker — plain text, a
// foreign gzip, anything else — is not a managed history and is never
// shifted or overwritten.
func gzipOurs(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return false
	}
	return zr.Header.Comment == gzipMark
}

// Preserve the caller's error chain without logging private model output in --once.
type runFailure struct{ error }

func (e runFailure) Unwrap() error        { return e.error }
func (e runFailure) LogValue() slog.Value { return slog.StringValue(teamFailureClass(e.error)) }

// teamFailureClass reduces an untrusted run failure to the fixed operation
// category plus the allowed context deadline, cancel and revoked classes.
// The raw error may carry private chat, model prompts or an HTTP response
// body, so no wording of it is ever recorded; the redacted cause survives
// only in the archived result summary.
func teamFailureClass(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "team execution failed: context deadline exceeded"
	case errors.Is(err, context.Canceled):
		return "team execution failed: context canceled"
	case errors.Is(err, ErrRevoked):
		return "team execution failed: claim revoked"
	}
	return "team execution failed"
}

// errNotRegular marks a foreign object in the rotation path.
var errNotRegular = errors.New("not a regular file")

// teamLogger is the rotating writer behind one team's log. Past the cap
// it archives the live log as the newest compressed history and a fresh
// file continues, so the input stays continuous; a failed rotation keeps
// appending to the held fd — while it is still this system's single-link
// regular file — and defers with one bounded, redacted note in the live
// log itself — losing diagnostics is worse than an oversized log — and
// retries once the log has grown by another cap.
type teamLogger struct {
	mu       sync.Mutex
	dir      string
	label    string
	cap      int64
	keep     int
	compress func(src, dst string) error
	f        *os.File
	n        int64
	stuck    bool
	retryAt  int64
	closed   bool
	// diagLog receives the rotation notes in production through obs.New
	// into the live log itself; diag lets a low-level unit test inject a
	// standalone writer instead. Both are nil until openTeamLog wires them
	// or a test sets them; notes are dropped only when neither exists.
	diagLog *slog.Logger
	diag    io.Writer
}

// newTeamLog opens the live log with explicit bounds. It refuses a live
// log that is not a regular file — a symlink is not this system's state
// and is never written through.
func newTeamLog(dir, claim string, cap int64, keep int, compress func(string, string) error) (*teamLogger, error) {
	l := &teamLogger{dir: dir, label: claimLabel(claim), cap: cap, keep: keep, compress: compress}
	if fi, err := os.Lstat(filepath.Join(dir, teamLogName)); err == nil && !owned(fi) {
		l.note("live log of %s is not a regular file, keeping it untouched", l.label)
		return nil, errNotRegular
	}
	if err := l.openAppend(); err != nil {
		l.note("live log of %s cannot be opened, keeping it untouched: %v", l.label, err)
		return nil, err
	}
	return l, nil
}

// openAppend opens (or reopens) the live log for appending and resyncs
// the in-memory size with the file. O_NOFOLLOW refuses to follow a live
// log swapped for a symlink while the logger is running, and the opened
// object itself is re-checked: hard links and special files are foreign
// state and are never written through, so nothing escapes the directory.
func (l *teamLogger) openAppend() error {
	if l.f != nil {
		l.f.Close()
		l.f = nil
	}
	const openFlags = os.O_WRONLY | os.O_CREATE | os.O_APPEND | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	f, err := os.OpenFile(filepath.Join(l.dir, teamLogName), openFlags, 0600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	if !owned(info) {
		f.Close()
		return errNotRegular
	}
	l.f = f
	l.n = info.Size()
	return nil
}

// note emits one bounded, redacted diagnostic. In production it goes
// through the obs boundary into the live log itself; a low-level unit
// test may inject its own writer. The claim directory's path never
// reaches the line, and the text stays one bounded line. Called only
// while the logger mutex is held or during construction.
func (l *teamLogger) note(format string, args ...any) {
	msg := sweepNote(l.dir, l.label, "team log "+format, args...)
	if l.diag != nil {
		fmt.Fprintf(l.diag, "%s\n", msg)
		return
	}
	if l.diagLog != nil {
		l.diagLog.Warn(msg)
	}
}

// owned reports whether fi is an object this system owns: a plain
// regular file with exactly one link. Symlinks, directories, devices and
// hard links (other holders of the same inode) are foreign state and are
// never moved, replaced or written through.
func owned(fi os.FileInfo) bool {
	if !fi.Mode().IsRegular() {
		return false
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Nlink == 1
	}
	return true
}

// Write rotates before the write that would cross the cap. In stuck mode
// writes keep appending past the cap and rotation is retried only once
// the log has grown by another cap, so a persistent failure cannot spin
// on every write.
func (l *teamLogger) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, errors.New("team log is closed")
	}
	if (!l.stuck && l.n+int64(len(b)) > l.cap) ||
		(l.stuck && l.retryAt > 0 && l.n >= l.retryAt) {
		l.rotateAndNote()
	}
	if l.f == nil {
		if err := l.openAppend(); err != nil {
			// The live log cannot be reopened — foreign object or permission
			// trouble. The output is dropped rather than failing the caller;
			// one bounded note per cap of growth keeps the retry queryable
			// without flooding, and a later openAppend succeeds as before.
			if l.retryAt == 0 || l.n >= l.retryAt {
				l.note("live log of %s cannot be reopened, dropping output until it is writable again: %v", l.label, err)
				l.retryAt = l.n + l.cap
			}
			return len(b), nil
		}
	}
	n, err := l.f.Write(b)
	l.n += int64(n)
	return n, err
}

// rotateAndNote runs one rotation and records the outcome. On failure
// the rotation is deferred: the retry deadline is measured against the
// real on-disk size, so it accounts for whatever append happened since.
func (l *teamLogger) rotateAndNote() {
	before, archived, stage, err := l.rotate()
	if err != nil {
		l.stuck = true
		// The held fd stays valid across most failures: keep appending to
		// the original file so the failure note and later output stay
		// readable in the live log; an object swapped for a hard link or
		// anything foreign is retired and never written through.
		l.keepLive()
		if l.retryAt == 0 || l.n >= l.retryAt {
			l.retryAt = l.n + l.cap
			l.note("rotation deferred at %s, %d bytes archived, appending until retry: %v", stage, archived, err)
		}
		return
	}
	l.stuck = false
	l.retryAt = 0
	if archived > 0 {
		l.noteRotation(before, archived)
	}
}

// keepLive re-verifies the held fd before the logger keeps appending
// past a failed rotation: only a still-regular, single-link object is
// this system's own; anything else is closed and Write reopens.
func (l *teamLogger) keepLive() {
	if l.f == nil {
		return
	}
	info, err := l.f.Stat()
	if err != nil || !owned(info) {
		l.f.Close()
		l.f = nil
	}
}

// Close releases the live log; the compressed histories stay for the
// sweep to reclaim with the whole claim directory.
func (l *teamLogger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}

// rotate archives the live log as the newest compressed history. The
// held fd stays open through every risky stage: a failing rotation keeps
// appending to the original single-link file, so the deferred note and
// later output stay readable in the live log. The path is pre-checked
// first — the live log and every compressed history must be absent or
// owned — so a foreign object stops the rotation before anything moves
// and no unknown same-name object is ever overwritten. The live log is
// compressed into its own unique temporary object first, so a failing
// compression keeps the live file intact for appending; the finished
// archive is then installed and only afterwards is the original removed
// and the fd reopened, so an interrupted rotation leaves at worst the
// pre-rotation state plus one stray temporary. Every failure returns the
// stage and the redacted cause; rotateAndNote turns them into the one
// bounded diagnostic.
func (l *teamLogger) rotate() (before, archived int64, stage string, err error) {
	live := filepath.Join(l.dir, teamLogName)
	before, liveSize := int64(0), int64(0)
	if fi, serr := os.Lstat(live); serr == nil {
		if !owned(fi) {
			return 0, 0, "the live log is not a regular file", errNotRegular
		}
		liveSize = fi.Size()
		before += liveSize
	} else if !errors.Is(serr, os.ErrNotExist) {
		return 0, 0, "the live log is unreadable", serr
	}
	for i := 1; i <= l.keep; i++ {
		path := filepath.Join(l.dir, fmt.Sprintf("%s.%d.gz", teamLogName, i))
		fi, serr := os.Lstat(path)
		if errors.Is(serr, os.ErrNotExist) {
			continue
		}
		if serr != nil {
			return 0, 0, fmt.Sprintf("archive %d is unreadable", i), serr
		}
		if !owned(fi) {
			return 0, 0, fmt.Sprintf("archive %d is not a regular file", i), errNotRegular
		}
		// A same-name object without this program's provenance marker is
		// not a managed history: it is never shifted or overwritten, so an
		// unknown gzip or plain text stays exactly where it is.
		if !gzipOurs(path) {
			return 0, 0, fmt.Sprintf("archive %d has no provenance marker", i), errNotRegular
		}
		before += fi.Size()
	}
	if liveSize == 0 {
		if err := l.openAppend(); err != nil {
			return before, 0, "reopening the live log failed", err
		}
		return before, 0, "", nil
	}
	// Compress first: the source stays at its own path until the archive
	// is finished, so a failure here leaves the live log appendable.
	tmp, err := os.CreateTemp(l.dir, teamLogName+".rot-*.gz")
	if err != nil {
		return 0, 0, "creating the archive failed", err
	}
	tmpName := tmp.Name()
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return 0, 0, "creating the archive failed", err
	}
	if err := l.compress(live, tmpName); err != nil {
		os.Remove(tmpName)
		return 0, 0, "compressing the live log failed", err
	}
	// Shift the chain oldest first; every object passed the pre-check
	// above, so the only eviction is the bounded oldest generation.
	for i := l.keep - 1; i >= 1; i-- {
		src := filepath.Join(l.dir, fmt.Sprintf("%s.%d.gz", teamLogName, i))
		if _, serr := os.Lstat(src); errors.Is(serr, os.ErrNotExist) {
			continue
		}
		if serr := os.Rename(src, filepath.Join(l.dir, fmt.Sprintf("%s.%d.gz", teamLogName, i+1))); serr != nil {
			os.Remove(tmpName)
			return 0, 0, fmt.Sprintf("shifting archive %d failed", i), serr
		}
	}
	// Install the finished archive, then drop the original, then reopen:
	// an interruption between the steps leaves the history installed and
	// the live log at its own path, so the next rotation re-archives it
	// and nothing is lost.
	if err := os.Rename(tmpName, filepath.Join(l.dir, fmt.Sprintf("%s.1.gz", teamLogName))); err != nil {
		os.Remove(tmpName)
		return 0, 0, "installing the archive failed", err
	}
	if err := os.Remove(live); err != nil {
		return before, liveSize, "removing the archived live log failed", err
	}
	if err := l.openAppend(); err != nil {
		return before, liveSize, "reopening the live log failed", err
	}
	return before, liveSize, "", nil
}

// noteRotation records the actual reclaim: the total bytes the live log
// and its histories occupied before the rotation minus what they occupy
// after it, measured on disk, so a chain shift alone never counts as
// reclaimed bytes. Bounded and without the claim path.
func (l *teamLogger) noteRotation(before, archived int64) {
	after := int64(0)
	count := 0
	for i := 1; i <= l.keep; i++ {
		if fi, err := os.Stat(filepath.Join(l.dir, fmt.Sprintf("%s.%d.gz", teamLogName, i))); err == nil && fi.Mode().IsRegular() {
			after += fi.Size()
			count++
		}
	}
	if l.f != nil {
		if info, err := l.f.Stat(); err == nil {
			after += info.Size()
		}
	}
	l.note("rotated %s: %d bytes archived, %d bytes reclaimed across %d archives", l.label, archived, max(0, before-after), count)
}
