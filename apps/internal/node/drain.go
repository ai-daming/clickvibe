package node

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func cleanFailure(msg, token string) string {
	if token != "" {
		msg = strings.ReplaceAll(msg, token, "[redacted]")
	}
	return p.Diagnostic(msg)
}

// executionFailureSummary renders the single bounded, redacted summary the
// Runner reports for a failed team run. The Team's model-call errors already
// carry only the phase and the short actual cause; for any longer error the
// summary keeps both ends — the failure phase at the head and the root cause
// at the tail — inside the protocol diagnostic bound, so a long stderr log
// can never push the real exit reason out of the user-visible result. The
// shared execution sanitization redacts claim paths, credentials and the
// explicit runtime, server, claim and token secrets.
func executionFailureSummary(err error, secrets ...string) string {
	if err == nil {
		return ""
	}
	const prefix = "execution: "
	const budget = 400
	return prefix + p.ExecutionDiagnosticSummary(err.Error(), budget-len([]rune(prefix)), secrets...)
}

// validClaimName reports whether a runtime directory name is a claim this
// system created: 48 hex characters, the same format the Server mints and
// the drain recovers. Anything else in the runtime root is foreign state
// and is never touched by recovery paths.
func validClaimName(name string) bool {
	if len(name) != 48 {
		return false
	}
	_, err := hex.DecodeString(name)
	return err == nil
}

// drain sends unacknowledged event IDs only. An interrupted result is never
// resubmitted by a replacement runner. The Server decides who owns the work.
func (c *Client) drain(ctx context.Context) error {
	dirs, err := os.ReadDir(c.dir)
	if err != nil {
		return err
	}
	var failed error
	for _, entry := range dirs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !entry.IsDir() || !validClaimName(entry.Name()) {
			continue
		}
		dir := filepath.Join(c.dir, entry.Name())
		inside, e := os.ReadDir(dir)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			failed = errors.Join(failed, e)
			continue
		}
		pending, diagnostic, sent, locked := false, false, false, false
		for _, file := range inside {
			name := file.Name()
			pending = pending || pendingEntry(name)
			diagnostic = diagnostic || name == teamLogName || name == teamDiagnosticPending
			sent = sent || name == teamDiagnosticSent
			locked = locked || name == "spool.lock"
		}
		diagnostic = diagnostic && !sent && locked
		if !pending && !diagnostic {
			continue
		}
		guard, e := lockTask(filepath.Join(dir, "spool.lock"))
		if errors.Is(e, syscall.EWOULDBLOCK) {
			continue
		}
		if e != nil {
			failed = errors.Join(failed, e)
			continue
		}
		claim := NewClient(c.server, c.token, entry.Name(), dir)
		claim.runnerID, claim.runnerName = c.runnerID, c.runnerName
		if diagnostic {
			attempt, cancel := context.WithTimeout(ctx, time.Second)
			e = claim.sendTeamDiagnostic(attempt)
			cancel()
			failed = errors.Join(failed, claim.localFailure(e))
		}
		if pending {
			e = claim.flush(ctx)
		} else {
			e = nil
		}
		guard.Close()
		failed = errors.Join(failed, e)
	}
	return failed
}
