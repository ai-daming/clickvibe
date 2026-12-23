package team

// The auto-wait chain for real model-command failures. A member session
// whose model CLI fails with a typed transient cause — rate limit,
// temporary quota exhaustion, outage, short network error — ends the run
// promptly with the dedicated auto-wait result: the Server persists the
// backoff on the decision, releases the claim and its Runner slot, and
// re-claims the issue when the wait is due. No member loops into another
// failed round, no human to-do is manufactured, and every other breaker
// (timeouts, the #571 hard stops) keeps its own semantics because the
// decision keys on the typed marker alone.

import (
	"context"
	"fmt"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// transientCommand wraps an external command failure whose stderr matched
// a known transient wording, built where the command's own cause is
// assembled. Its message is the wrapped error's, so every existing
// rendering is unchanged.
type transientCommand struct{ err error }

func (e *transientCommand) Error() string   { return e.err.Error() }
func (e *transientCommand) Unwrap() error   { return e.err }
func (e *transientCommand) Transient() bool { return true }

// redactedSessionError carries the tool-endpoint-redacted message of a
// session failure while keeping the typed cause reachable underneath, so
// the wait decision keys on the type instead of re-matching text.
type redactedSessionError struct {
	msg string
	err error
}

func (e *redactedSessionError) Error() string { return e.msg }
func (e *redactedSessionError) Unwrap() error { return e.err }

// extSignal is the set-once marker that an external dependency failed with
// a typed transient cause: a real model command, or one of the Team's own
// project-state reads (the issue, the comment channel, the project base).
// Like the hard-stop halt it is written once and never cleared: the first
// signal decides the run's outcome. logged records that the signal's wait
// result already reached the execution log, so the run's single wait exit
// and the deferred cleanup exit never write the same wait twice — the
// flag is set only after a successful write, so a failed write can retry
// at the next exit.
type extSignal struct {
	cause   string
	read    bool // a transient read of the project's external state, not a model command
	retryAt time.Time
	logged  bool
}

// markExt records the first transient external failure and returns the
// stored signal. Both entry points — a model-command outage and a project
// read outage — share this one core: the first signal wins and the kind is
// frozen with it.
func (t *team) markExt(cause error, read bool, retryAt time.Time) *extSignal {
	t.mu.Lock()
	if t.extWait == nil {
		// The tail keeps the root cause: a model CLI's failure log carries
		// its real cause at the very end, so a head truncation would keep
		// exactly the padding and lose the one line that decides.
		t.extWait = &extSignal{cause: protocol.DiagnosticTail(cause.Error()), read: read, retryAt: retryAt}
		// The first signal also cancels the run's activity context: every
		// other in-flight member — a slow worker round, a co-reviewer of the
		// same invitation — stops at once instead of being waited out to its
		// round bound, and nothing new starts. This is the same cancellation
		// channel the budget watcher uses, so the hard breaker and an
		// external revoke keep their own semantics untouched.
		if t.stopRun != nil {
			t.stopRun()
		}
	}
	t.mu.Unlock()
	return t.extWait
}

// markExtWait records the first transient model-command failure.
func (t *team) markExtWait(cause error) *extSignal { return t.markExtWaitAt(cause, time.Time{}) }

// markExtWaitAt records the first transient model-command failure with an
// optional provider-reported reset timestamp.
func (t *team) markExtWaitAt(cause error, retryAt time.Time) *extSignal {
	return t.markExt(cause, false, retryAt)
}

// markExtReadWait records the first transient failure of a project's
// external read. It shares the set-once signal with the model-command
// outage, so whatever failed first decides the phrasing of the wait.
func (t *team) markExtReadWait(cause error) *extSignal { return t.markExt(cause, true, time.Time{}) }

// The in-place short backoff for transient external project-state reads
// (#687 comments; #742 project base and issue): a read that hits a
// transient upstream failure (HTTP 502/503/429, a short network error)
// retries where it stands, seconds apart, instead of suspending the whole
// in-flight Team and releasing the lease. Only the typed transient marker
// retries; permanent failures (401/403/404) surface immediately. When the
// window is exhausted the last upstream transient error is returned as-is
// and the caller keeps the existing markExtReadWait wait exit untouched.
const commentRetryAttempts = 2

// commentRetryWindow bounds the entire in-place retry window — the 2s and
// 4s backoff sleeps plus every retry read's own I/O — starting when the
// first transient failure is observed. All retry work runs under one
// shared context carrying that deadline, derived from the parent, so a
// hung or slow upstream cannot stretch the window past this bound; a
// parent pause, cancel or budget stop still wins at once, and the
// initial read keeps the parent's own bound untouched.
const commentRetryWindow = 10 * time.Second

// defaultCommentRetryBackoff is the short doubling delay before retry n
// (0-based): 2s, then 4s.
func defaultCommentRetryBackoff(attempt int) time.Duration {
	d := 2 * time.Second
	for i := 0; i < attempt; i++ {
		d *= 2
	}
	return d
}

// commentPollInterval returns this run's comment-channel polling period.
// Non-positive values fall back to the shared production cadence.
func (t *team) commentPollInterval() time.Duration {
	if t.commentPoll > 0 {
		return t.commentPoll
	}
	return commentPoll
}

// readRetryPolicy returns the shared bounded policy for in-place transient
// external reads. The team fields stay comment-prefixed for compatibility
// with the #687 tests; nil or non-positive values fall back to the shared
// defaults so comments, base and issue reads all obey the same bounds.
func (t *team) readRetryPolicy() (attempts int, backoff func(int) time.Duration, window time.Duration) {
	attempts = t.commentRetryAttempts
	if attempts <= 0 {
		attempts = commentRetryAttempts
	}
	backoff = t.commentRetryBackoff
	if backoff == nil {
		backoff = defaultCommentRetryBackoff
	}
	window = t.commentRetryWindow
	if window <= 0 {
		window = commentRetryWindow
	}
	return attempts, backoff, window
}

// readBounded runs one external project-state read and retries it in place
// with the shared bounded short backoff while the failure carries the
// typed transient marker. Each retry logs one bounded, redacted
// observation line that is best-effort: a failed diagnostic write never
// sets t.logErr and can never end a run the retry itself recovered. A
// cancellation (pause, revoke, budget stop) outranks everything — it is
// checked before and immediately after the initial read, and cuts any
// pending note, backoff or retry read short through the shared retry
// context. When the window deadline actually fires (the shared retry
// context ends), the last upstream transient error is preserved for the
// caller's existing wait path — even when a read surfaces
// DeadlineExceeded while the retry context itself is still live; a
// permanent failure or an exhausted window returns the read's own error
// for that same path.
func readBounded[T any](ctx context.Context, t *team, label string, read func(context.Context) (T, error)) (T, error) {
	var zero T
	// The initial read keeps the parent's own bound untouched; the retry
	// window only starts once a first transient failure is observed.
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	v, err := read(ctx)
	if cerr := ctx.Err(); cerr != nil {
		return zero, cerr
	}
	if err == nil || !protocol.IsTransient(err) {
		return v, err
	}
	attempts, backoff, window := t.readRetryPolicy()
	return retryBoundedRead(ctx, t, label, read, err, attempts, backoff, window)
}

// retryBoundedRead runs the in-place backoff retries after the first
// transient read failure. One shared context derived from the parent
// carries the whole window deadline: it covers the backoff sleeps, the
// diagnostic writes and every retry read together, so a hung or slow
// upstream cannot stretch the window past the bound, while a parent
// pause, cancel or budget stop still ends it at once through the derived
// context.
func retryBoundedRead[T any](ctx context.Context, t *team, label string, read func(context.Context) (T, error), first error, attempts int, backoff func(int) time.Duration, window time.Duration) (T, error) {
	var zero T
	rctx, cancel := context.WithDeadline(ctx, time.Now().Add(window))
	defer cancel()
	last := first // the most recent upstream transient failure
	for attempt := 0; ; attempt++ {
		// A parent cancellation is checked before anything new starts in
		// this iteration — including the exhaustion return — so a pause,
		// revoke or budget stop is never delayed by one more note or read.
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		if attempt >= attempts {
			return zero, last // window exhausted: the caller's existing wait exit decides
		}
		wait := backoff(attempt)
		t.logBestEffort(rctx, "team", "system", "note", "",
			fmt.Sprintf("%s read failed (transient), retrying in %s (%d/%d): %s", label, wait, attempt+1, attempts, protocol.DiagnosticTail(last.Error())))
		timer := time.NewTimer(wait)
		select {
		case <-rctx.Done():
			timer.Stop()
			if err := ctx.Err(); err != nil {
				return zero, err
			}
			return zero, last // the window deadline expired during the backoff
		case <-timer.C:
			// timer.C and rctx.Done can be ready in the same wake-up; when
			// the window expired at the same instant, the read must not run:
			// a slow upstream could then be blamed for the window's own
			// expiry instead of the recorded last transient deciding.
			if rctx.Err() != nil {
				if err := ctx.Err(); err != nil {
					return zero, err
				}
				return zero, last
			}
		}
		v, err := read(rctx)
		if cerr := ctx.Err(); cerr != nil {
			return zero, cerr
		}
		if err != nil && rctx.Err() != nil {
			// The window deadline actually fired (mid-read or during the
			// preceding wait): the last upstream transient, not a local
			// timeout, decides the wait wording. A DeadlineExceeded read
			// error with the retry context still live is judged below.
			return zero, last
		}
		if err == nil || !protocol.IsTransient(err) {
			return v, err
		}
		last = err
	}
}

// readCommentsBounded reads the comment channel with the shared bounded
// transient retry.
func (t *team) readCommentsBounded(ctx context.Context) ([]protocol.Comment, error) {
	return readBounded(ctx, t, "comment", t.sink.Comments)
}

// readBaseBounded reads the project's current target revision with the
// shared bounded transient retry, so an integration survives a short
// upstream outage before the existing wait exit is considered.
func (t *team) readBaseBounded(ctx context.Context) (string, error) {
	return readBounded(ctx, t, "base", t.sink.Base)
}

// readIssueBounded reads the issue as the platform currently holds it with
// the shared bounded transient retry, so the version check survives a
// short upstream outage before the existing wait exit is considered.
func (t *team) readIssueBounded(ctx context.Context) (protocol.Issue, error) {
	return readBounded(ctx, t, "issue", t.sink.Issue)
}

// extWaitPending reports a fired signal without firing one.
func (t *team) extWaitPending() *extSignal {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.extWait
}

// extWaitStop reports the run's auto-wait result once the transient
// signal has fired: ok carries whether the run must stop here, err a log
// failure of the wait result itself. parent stays writable after the run
// context's cancellation, so the summary always reaches the log.
func (t *team) extWaitStop(parent context.Context) (res protocol.Result, ok bool, err error) {
	w := t.extWaitPending()
	if w == nil {
		return protocol.Result{}, false, nil
	}
	res, err = t.waitResult(parent, w)
	return res, err == nil, err
}

// waitResult turns the signal into the run's final result: a "wait" status
// the Server persists as an automatic backoff. The summary names what is
// actually unavailable — the model service, or the project's external
// state — and carries the real, bounded, sanitized cause. It claims only
// what the run actually saved: the recorded history and conclusions stay
// in the execution record, while in-flight work that never reached a
// record is not preserved — the resumed execution continues from the saved
// records, never from a promise. The wait log is written once per signal,
// whichever exit reaches it first; a failed write leaves the signal
// unwritten so the next exit retries, and a second exit after a written
// log returns the result without writing again.
func (t *team) waitResult(ctx context.Context, w *extSignal) (protocol.Result, error) {
	head := "模型服务暂时不可用，本次执行已自动暂停"
	if w.read {
		head = "项目外部状态读取暂时失败，本次执行已自动暂停"
	}
	resetNote := ""
	if !w.retryAt.IsZero() {
		resetNote = fmt.Sprintf("\n预计恢复时间：%s", w.retryAt.Format("2006-01-02 15:04:05"))
	}
	summary := fmt.Sprintf("%s；系统将按退避计划到时重新检查；若届时仍符合领取条件将自动继续，无需人工介入。%s\n原因：%s\n已写入执行记录的过程与结论会保留；尚未记录的进行中工作不会保留，恢复后的执行从已保存的记录继续。", head, resetNote, w.cause)
	t.mu.Lock()
	written := w.logged
	t.mu.Unlock()
	if !written {
		if err := t.logf(ctx, "team", "system", "wait", "", oneLine(redactSecrets(summary))); err != nil {
			return protocol.Result{}, err
		}
		t.mu.Lock()
		w.logged = true
		t.mu.Unlock()
	}
	return protocol.Result{Status: "wait", Summary: summary, RetryAt: w.retryAt.UTC()}, nil
}
