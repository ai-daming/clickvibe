package node

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
)

const (
	teamLogName = "team.log"
	// teamLogCap bounds one session's log. Entries are single bounded
	// lines at the obs boundary, so the cap holds thousands of lifecycle
	// and failure records; a team that outgrows it loses later
	// diagnostics, never business function.
	teamLogCap = 1 << 20
	// teamLogSealedNote is the JSON line left behind when the cap is
	// reached, so a truncated log still says why it ends.
	teamLogSealedNote = "{\"component\":\"runner\",\"msg\":\"team log cap reached; later entries dropped\"}\n"
)

// The child holds spool.lock throughout logging. sweepRuntime therefore
// protects a live team across runner upgrades and reclaims its log with the spool.
// openTeamLog opens the claim directory's team.log for the team process
// that holds the claim's spool lock. Any failure returns a discarded
// logger and a no-op closer: degraded diagnostics, unaffected business.
func openTeamLog(dir, token, claim string) (*slog.Logger, io.Closer) {
	f, err := os.OpenFile(filepath.Join(dir, teamLogName), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return slog.New(slog.DiscardHandler), nopCloser{}
	}
	info, err := f.Stat()
	if err != nil || info.Size() >= teamLogCap {
		return slog.New(slog.DiscardHandler), f
	}
	return obs.New(newBoundedWriter(f, teamLogCap-info.Size()), "runner", token, claim), f
}

type nopCloser struct{}

func (nopCloser) Close() error { return nil }

// boundedWriter caps a log stream without rotation machinery: past the cap
// it leaves one sealed note and drops further writes, so a chatty or
// failing team can never fill the disk.
type boundedWriter struct {
	mu     sync.Mutex
	w      io.Writer
	max    int64
	n      int64
	sealed bool
}

func newBoundedWriter(w io.Writer, max int64) *boundedWriter {
	return &boundedWriter{w: w, max: max}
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

func (b *boundedWriter) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sealed {
		return len(p), nil
	}
	if b.n+int64(len(p)) > b.max-int64(len(teamLogSealedNote)) {
		b.sealed = true
		if b.n+int64(len(teamLogSealedNote)) <= b.max {
			_, _ = b.w.Write([]byte(teamLogSealedNote))
		}
		return len(p), nil
	}
	n, err := b.w.Write(p)
	b.n += int64(n)
	return n, err
}
