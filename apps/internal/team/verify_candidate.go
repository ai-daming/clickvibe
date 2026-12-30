package team

// The read-only sandbox verification behind candidate publication: the
// reviewed worktree must still be clean and pinned to the candidate SHA.
// A sandbox process that dies transiently — the host killed the sandbox,
// or the attempt hit its bound — is not a candidate change and retries in
// place under the shared bounded short backoff. A real dirty worktree or
// a moved HEAD is a candidate fact that no retry can clear and is never
// retried; any other git failure — the sandbox refusing to launch or git
// exiting with its own nonzero status — is a permanent failure of this
// phase and surfaces immediately with its real cause.

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// verifyAttemptBound bounds one sandbox verification attempt. The retry
// window above it stays the shared readRetryPolicy bound; this per-attempt
// bound only stops one hung git read.
const verifyAttemptBound = 30 * time.Second

// candidateChangedError is a fact observed about the candidate tree itself:
// the worktree is dirty or HEAD moved off the reviewed SHA. It is never
// transient — no retry can clear it and publication must never pass it.
type candidateChangedError struct{ msg string }

func (e *candidateChangedError) Error() string { return e.msg }

// verifyCandidate asserts the reviewed worktree is still clean and pinned
// to the candidate SHA. Only a trusted transient sandbox failure — the
// attempt's own deadline actually fired, or the sandbox process died to a
// signal instead of exiting with git's own status — carries the typed
// transient marker and retries in place through readBounded, with parent
// cancellation (pause, revoke, budget stop) still winning at once. A real
// dirty worktree or moved HEAD is a candidateChangedError and is never
// retried; every other failure is permanent and surfaces immediately.
func (t *team) verifyCandidate(ctx context.Context, wt, cand string) error {
	build := t.verifyBoundary
	if build == nil {
		build = isolatedCommand(sandboxCommand)
	}
	return verifyCandidateWith(build, verifyAttemptBound, ctx, t, wt, cand)
}

// verifyCandidateWith is verifyCandidate over an explicit sandbox boundary
// and per-attempt bound, so tests inject real sandbox failures through the
// production command wrapper instead of a mutable package-level hook.
func verifyCandidateWith(build isolatedCommand, bound time.Duration, ctx context.Context, t *team, wt, cand string) error {
	_, err := readBounded(ctx, t, "candidate sandbox verify", func(ctx context.Context) (struct{}, error) {
		return struct{}{}, verifyCandidateAttempt(build, bound, ctx, wt, cand)
	})
	return err
}

// verifyCandidateAttempt runs one bounded read-only sandbox verification:
// the private clone must be clean and pinned to the candidate SHA.
func verifyCandidateAttempt(build isolatedCommand, bound time.Duration, ctx context.Context, wt, cand string) error {
	actx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	st, err := build.privateGit(actx, wt, "", "status", "--porcelain")
	if err != nil {
		return classifySandboxVerifyError(err, actx)
	}
	if strings.TrimSpace(st) != "" {
		return &candidateChangedError{msg: fmt.Sprintf("worktree dirty: %s", oneLine(st))}
	}
	head, err := build.privateGit(actx, wt, "", "rev-parse", "HEAD")
	if err != nil {
		return classifySandboxVerifyError(err, actx)
	}
	if strings.TrimSpace(head) != cand {
		return &candidateChangedError{msg: fmt.Sprintf("head moved from %s to %s", short(cand), short(strings.TrimSpace(head)))}
	}
	return nil
}

// classifySandboxVerifyError judges one sandbox git failure from trusted
// process evidence only. The attempt's own deadline actually firing, and
// an exit status in the wrapper's fatal-signal encoding, are transient
// facts a retry may clear. The real sandbox wrapper keeps the process
// cause reachable underneath its rendered message, so the exit status
// stays evidence; git's own failures and a sandbox launch refusal are
// permanent and keep their real cause without any transient marker. A
// parent cancellation is judged upstream: readBounded checks it ahead of
// every classification, and its cancellation outranks any process error.
//
// The generic command wrapper also marks failures transient from stderr
// wording ("timed out", "connection reset", ...). That text is not trusted
// evidence for this verification gate: only process evidence above may
// make it retryable. A text-marked failure keeps its rendered cause but is
// returned without the transient marker so it cannot enter the retry or
// auto-wait path.
func classifySandboxVerifyError(err error, actx context.Context) error {
	if errors.Is(actx.Err(), context.DeadlineExceeded) {
		return &transientCommand{err: fmt.Errorf("candidate sandbox verify: %v", err)}
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && sandboxFatalSignalExit(ee) {
		return &transientCommand{err: fmt.Errorf("candidate sandbox verify: %v", err)}
	}
	if protocol.IsTransient(err) {
		return errors.New(err.Error())
	}
	return err
}

// sandboxFatalSignalExit reports whether a sandbox process tree died to a
// fatal signal, judged from the wait status alone. The sandbox wrapper
// itself killed by a signal — the OOM-killer or host-intervention case
// that surfaces as `bwrap: signal: killed` — exits with no status at all
// (Go reports the wait as signalled, exit code -1). A wrapper that
// survives but whose inner command died to a fatal signal reports the
// POSIX fatal-signal convention as its own exit status 128+signal (143
// for SIGTERM, 137 for SIGKILL). The read-only status and rev-parse reads
// only ever exit with git's own codes — 0, 1 and the fatal 128 — so both
// shapes are trusted transient evidence, and git's own status stays
// permanent.
func sandboxFatalSignalExit(ee *exec.ExitError) bool {
	if ee.ProcessState != nil {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return true
		}
	}
	return ee.ExitCode() > 128
}
