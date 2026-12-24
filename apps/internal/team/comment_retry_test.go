package team

// The in-place short backoff for transient comment-channel reads (#687).
// A comment poll that hits a typed transient failure — the GitHub HTTP 503
// the #637 postmortem recorded — retries where it stands, on the bounded
// 2s/4s window, and the Team keeps running without suspending the in-flight
// run or releasing the lease. Only a window exhausted under a persistently
// failing upstream falls through to the existing auto-wait exit, and a
// permanent failure or a cancellation never retries at all.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// flakyCommentsSink serves the first `fails` Comments reads as a typed
// transient failure (the #637 wording) — or, when perm is set, every read
// as that permanent failure — and counts every read. When blockAfter is
// set, every read after the failures blocks until its context ends and
// returns that context error, modelling a hung upstream retry read.
type flakyCommentsSink struct {
	*memSink
	mu                   sync.Mutex
	fails                int
	perm                 error
	blockAfter           int
	slowFirst            time.Duration // delay the first read, modelling a slow initial poll
	blockLog             bool          // block best-effort observation writes until their context ends
	firstReadHasDeadline bool
	calls                int
}

func (s *flakyCommentsSink) Comments(ctx context.Context) ([]protocol.Comment, error) {
	s.mu.Lock()
	s.calls++
	n, fails, perm := s.calls, s.fails, s.perm
	slowFirst := s.slowFirst
	if n == 1 {
		_, s.firstReadHasDeadline = ctx.Deadline()
	}
	s.mu.Unlock()
	if perm != nil {
		return nil, perm
	}
	if slowFirst > 0 && n == 1 {
		select {
		case <-time.After(slowFirst):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if n <= fails {
		return nil, &sinkTransientErr{msg: sinkCause}
	}
	if blockAfter := s.blockAfter; blockAfter > 0 && n > fails && n <= fails+blockAfter {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.memSink.Comments(ctx)
}

func (s *flakyCommentsSink) Log(ctx context.Context, e protocol.Event) error {
	if s.blockLog && e.Kind == "note" {
		<-ctx.Done()
		return ctx.Err()
	}
	return s.memSink.Log(ctx, e)
}

func (s *flakyCommentsSink) reads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func retryTeam(s protocol.Sink) *team {
	return &team{sink: s, session: "retry-test"}
}

// A transient comment read recovers inside the bounded window: the retry
// happens in place, succeeds, and the comments come back without an error
// — the Team never sees the failure.
func TestReadCommentsBoundedRecoversInPlace(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sink := &flakyCommentsSink{memSink: &memSink{repo: "r", comments: []protocol.Comment{{ID: "u1", Role: "user", Text: "carry on"}}}, fails: 2}
		tm := retryTeam(sink)
		start := time.Now()
		cs, err := tm.readCommentsBounded(context.Background())
		if err != nil {
			t.Fatalf("a transient 2-failure burst must recover in place: %v", err)
		}
		if len(cs) != 1 || cs[0].ID != "u1" {
			t.Fatalf("the recovered read must return the comments: %+v", cs)
		}
		if n := sink.reads(); n != 3 {
			t.Fatalf("two transient failures then one success = 3 reads, got %d", n)
		}
		if elapsed := time.Since(start); elapsed < 5*time.Second || elapsed > 20*time.Second {
			t.Fatalf("the in-place window waits the 2s+4s backoff, took %s", elapsed)
		}
		// Every retry logged exactly one bounded, single-line observation.
		noted := 0
		for _, ev := range sink.events {
			if ev.Kind == "note" && strings.Contains(ev.Text, "comment read failed") {
				noted++
				if strings.ContainsAny(ev.Text, "\r\n") {
					t.Fatalf("the retry observation stays on one line: %q", ev.Text)
				}
				if len(ev.Text) > 500 {
					t.Fatalf("the retry observation stays bounded: %d runes", len(ev.Text))
				}
			}
		}
		if noted != 2 {
			t.Fatalf("each in-place retry logs one observation, got %d", noted)
		}
	})
}

// A persistent transient failure exhausts the bounded window and returns
// the read's own error: the caller keeps the existing auto-wait exit, and
// the total added latency stays bounded.
func TestReadCommentsBoundedExhaustsWindow(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sink := &flakyCommentsSink{memSink: &memSink{repo: "r"}, fails: 100}
		tm := retryTeam(sink)
		start := time.Now()
		cs, err := tm.readCommentsBounded(context.Background())
		if err == nil || !protocol.IsTransient(err) {
			t.Fatalf("the exhausted window hands the transient error to the caller's wait exit: %v", err)
		}
		if cs != nil {
			t.Fatal("no comments may be returned over a persistent outage")
		}
		if n := sink.reads(); n != commentRetryAttempts+1 {
			t.Fatalf("one read plus %d in-place retries, got %d reads", commentRetryAttempts, n)
		}
		if elapsed := time.Since(start); elapsed > 20*time.Second {
			t.Fatalf("the in-place window must stay bounded (2s+4s), took %s", elapsed)
		}
	})
}

// A permanent failure (401 wording without the typed marker) never
// retries: the first failing read surfaces at once, with no backoff spent.
func TestReadCommentsBoundedPermanentFailureNoRetry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sink := &flakyCommentsSink{memSink: &memSink{repo: "r"}, perm: &plainSinkErr{msg: "comments: HTTP 401: Bad credentials"}}
		tm := retryTeam(sink)
		start := time.Now()
		_, err := tm.readCommentsBounded(context.Background())
		if err == nil || !strings.Contains(err.Error(), "401") {
			t.Fatalf("the permanent failure must surface as-is: %v", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("a permanent failure must not spend any backoff, took %s", elapsed)
		}
		if n := sink.reads(); n != 1 {
			t.Fatalf("one read only, got %d", n)
		}
	})
}

// A cancelled context cuts the pending backoff short: the retry loop
// returns the context error without another read.
func TestReadCommentsBoundedCancellationIsPrompt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sink := &flakyCommentsSink{memSink: &memSink{repo: "r"}, fails: 100}
		tm := retryTeam(sink)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(500 * time.Millisecond) // land inside the first 2s backoff
			cancel()
		}()
		start := time.Now()
		_, err := tm.readCommentsBounded(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the pending backoff must end at the cancellation: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("the cancellation must cut the backoff short, took %s", elapsed)
		}
	})
}

// ---- full-window deadline, parent-cancel priority, best-effort notes ----

// The internal deadline bounds the entire retry window — sleeps and retry
// I/O alike. A retry read that hangs until the window deadline ends the
// loop with the last upstream transient error, never a local timeout, so
// the caller's wait wording names the real upstream cause.
func TestReadCommentsBoundedInternalDeadlineDuringRetryIO(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sink := &flakyCommentsSink{memSink: &memSink{repo: "r"}, fails: 1, blockAfter: 10}
		tm := retryTeam(sink)
		start := time.Now()
		cs, err := tm.readCommentsBounded(context.Background())
		if cs != nil {
			t.Fatal("no comments may be returned over a hung retry read")
		}
		if !protocol.IsTransient(err) || !strings.Contains(err.Error(), "503") {
			t.Fatalf("the internal deadline must preserve the last upstream transient, got %v", err)
		}
		if elapsed := time.Since(start); elapsed < 9*time.Second || elapsed > 15*time.Second {
			t.Fatalf("the whole retry window (backoffs + retry I/O) must stay inside %s, took %s", commentRetryWindow, elapsed)
		}
		if n := sink.reads(); n != 2 {
			t.Fatalf("one read plus one deadline-cut retry, got %d reads", n)
		}
	})
}

// A parent cancellation wins even during a hung retry read: the derived
// retry context ends at once and the context error is returned, not a
// deadline or a transient.
func TestReadCommentsBoundedParentCancelDuringRetryIO(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sink := &flakyCommentsSink{memSink: &memSink{repo: "r"}, fails: 1, blockAfter: 10}
		tm := retryTeam(sink)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(300 * time.Millisecond) // land inside the hung retry read
			cancel()
		}()
		start := time.Now()
		_, err := tm.readCommentsBounded(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the parent cancellation must end the hung retry read: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("the cancellation must cut the retry read short, took %s", elapsed)
		}
	})
}

// A cancelled parent is checked before any read: nothing is read at all
// and the context error comes back at once.
func TestReadCommentsBoundedParentCancelBeforeRead(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sink := &flakyCommentsSink{memSink: &memSink{repo: "r"}, fails: 1}
		tm := retryTeam(sink)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		start := time.Now()
		_, err := tm.readCommentsBounded(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a cancelled parent must return at once: %v", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("the pre-cancelled parent must not read, took %s", elapsed)
		}
		if n := sink.reads(); n != 0 {
			t.Fatalf("no read may start under a cancelled parent, got %d", n)
		}
	})
}

// ---- window anchored after the first transient, first-read cancellation, blocked observation ----

// The retry window is anchored only after the first transient failure: a
// slow initial read runs on the parent's own bound (no deadline) and does
// not eat into the window, which still covers the retry that follows.
func TestReadCommentsBoundedWindowStartsAfterFirstTransient(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sink := &flakyCommentsSink{memSink: &memSink{repo: "r", comments: []protocol.Comment{{ID: "u1", Role: "user", Text: "carry on"}}}, fails: 1, slowFirst: 400 * time.Millisecond}
		tm := retryTeam(sink)
		tm.commentRetryAttempts, tm.commentRetryBackoff = 1, fastRetry(1)
		start := time.Now()
		cs, err := tm.readCommentsBounded(context.Background())
		if err != nil {
			t.Fatalf("a slow initial read must not consume the retry window: %v", err)
		}
		if len(cs) != 1 || cs[0].ID != "u1" {
			t.Fatalf("the recovered read must return the comments: %+v", cs)
		}
		sink.mu.Lock()
		hadDeadline := sink.firstReadHasDeadline
		sink.mu.Unlock()
		if hadDeadline {
			t.Fatal("the initial read must run on the parent context, without the retry window deadline")
		}
		if n := sink.reads(); n != 2 {
			t.Fatalf("one slow read plus one in-place retry = 2 reads, got %d", n)
		}
		if elapsed := time.Since(start); elapsed < 400*time.Millisecond || elapsed > 5*time.Second {
			t.Fatalf("the slow initial read plus fast retry must finish promptly, took %s", elapsed)
		}
	})
}

// A cancellation during the very first read ends the call at once with the
// context error: no retry window is opened, no further read happens.
func TestReadCommentsBoundedCancelDuringInitialRead(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sink := &flakyCommentsSink{memSink: &memSink{repo: "r"}, fails: 0, blockAfter: 1}
		tm := retryTeam(sink)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(300 * time.Millisecond) // land inside the initial read
			cancel()
		}()
		start := time.Now()
		_, err := tm.readCommentsBounded(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a cancellation during the initial read must end the call: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("the cancellation must cut the initial read short, took %s", elapsed)
		}
		if n := sink.reads(); n != 1 {
			t.Fatalf("only the initial read may run, got %d", n)
		}
	})
}

// A best-effort observation write that blocks until its context ends must
// not wedge the retry loop: the write runs under the shared retry context,
// so a parent cancellation ends it and the loop returns the context error
// instead of hanging on a stuck diagnostic sink.
func TestReadCommentsBoundedBlockedObservationYieldsToCancel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sink := &flakyCommentsSink{memSink: &memSink{repo: "r", comments: []protocol.Comment{{ID: "u1", Role: "user", Text: "carry on"}}}, fails: 1, blockLog: true}
		tm := retryTeam(sink)
		tm.commentRetryAttempts, tm.commentRetryBackoff = 2, fastRetry(2)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(300 * time.Millisecond) // land inside the blocked observation write
			cancel()
		}()
		start := time.Now()
		_, err := tm.readCommentsBounded(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a blocked observation write must yield to the cancellation: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("the blocked write must end with the parent cancellation, took %s", elapsed)
		}
	})
}

// retryAbsorbTeam builds the fields the real comment-read entry points
// need, so the regressions below exercise absorbComments itself.
func retryAbsorbTeam(s protocol.Sink) *team {
	return &team{sink: s, session: "retry-test", seen: map[string]string{}, inbox: map[string][]msg{}}
}

func fastRetry(attempts int) func(attempt int) time.Duration {
	return func(int) time.Duration { return 5 * time.Millisecond }
}

// Through the real absorbComments entry point: a transient burst recovers
// in place, the comments are absorbed, no auto-wait signal fires — even
// though the retry's observation write fails. The diagnostic write is
// best-effort: its failure must not set t.logErr and end a recovered run.
func TestAbsorbCommentsRecoveredInPlaceSurvivesFailingObservation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sink := &flakyCommentsSink{memSink: &memSink{repo: "r", failOn: 1, comments: []protocol.Comment{{ID: "u1", Role: "user", Text: "carry on"}}}, fails: 1}
		tm := retryAbsorbTeam(sink)
		tm.commentRetryAttempts, tm.commentRetryBackoff = 1, fastRetry(1)
		if err := tm.absorbComments(t.Context()); err != nil {
			t.Fatalf("the transient burst must recover in place through absorbComments: %v", err)
		}
		if w := tm.extWaitPending(); w != nil {
			t.Fatalf("a recovered read must not fire the auto-wait signal: %+v", w)
		}
		if err := tm.firstLogErr(); err != nil {
			t.Fatalf("a failed observation write must never end the run: %v", err)
		}
		if len(tm.job.Feedback) == 0 || !strings.Contains(tm.job.Feedback, "carry on") {
			t.Fatalf("the recovered comments must be absorbed: %q", tm.job.Feedback)
		}
		for _, ev := range sink.events {
			if ev.Kind == "note" && strings.Contains(ev.Text, "comment read failed") {
				t.Fatal("the failed observation write must not leave a note behind")
			}
		}
	})
}

// Through the real absorbComments entry point and the existing waitResult:
// a persistently failing upstream exhausts the in-place window, the typed
// signal fires, and the run ends with the same auto-wait result carrying
// the sanitized upstream cause.
func TestAbsorbCommentsPersistentTransientEndsWithWaitResult(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sink := &flakyCommentsSink{memSink: &memSink{repo: "r"}, fails: 100}
		tm := retryAbsorbTeam(sink)
		tm.commentRetryAttempts, tm.commentRetryBackoff = 1, fastRetry(1)
		if err := tm.absorbComments(t.Context()); err == nil || !protocol.IsTransient(err) {
			t.Fatalf("the exhausted window must surface the transient error from absorbComments: %v", err)
		}
		w := tm.extWaitPending()
		if w == nil || !w.read {
			t.Fatalf("the exhausted window must fire the external-read wait signal: %+v", w)
		}
		res, err := tm.waitResult(context.Background(), w)
		if err != nil {
			t.Fatalf("the wait result must write cleanly: %v", err)
		}
		if res.Status != "wait" {
			t.Fatalf("the run must end with the auto-wait status: %+v", res)
		}
		if !strings.Contains(res.Summary, "503") || !strings.Contains(res.Summary, "外部状态") {
			t.Fatalf("the wait summary must carry the bounded upstream cause: %q", res.Summary)
		}
	})
}

// Through the real absorbComments entry point: a transient burst that
// recovers inside the in-place window never fires the auto-wait signal —
// the Team keeps running with its context intact.
func TestAbsorbCommentsTransientBurstRecoversInPlace(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sink := &flakyCommentsSink{memSink: &memSink{repo: "r", comments: []protocol.Comment{{ID: "u1", Role: "user", Text: "carry on"}}}, fails: 2}
		tm := retryAbsorbTeam(sink)
		tm.commentRetryAttempts, tm.commentRetryBackoff = 2, fastRetry(2)
		if err := tm.absorbComments(t.Context()); err != nil {
			t.Fatalf("the transient burst must recover in place: %v", err)
		}
		if w := tm.extWaitPending(); w != nil {
			t.Fatalf("a recovered read must not fire the auto-wait signal: %+v", w)
		}
		if !strings.Contains(tm.job.Feedback, "carry on") {
			t.Fatalf("the recovered comments must be absorbed: %+v", tm.job.Feedback)
		}
	})
}

// The window deadline firing during a backoff sleep returns the last
// upstream transient, and the retry read never runs even when the timer
// would also have been ready: the backoff here spans the whole remaining
// window, so the derived deadline deterministically expires first. A
// shrunken window keeps the test fast; the default policy is untouched.
func TestReadCommentsBoundedWindowExpiryDuringBackoffSkipsRead(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sink := &flakyCommentsSink{memSink: &memSink{repo: "r"}, fails: 100}
		tm := retryTeam(sink)
		tm.commentRetryAttempts = 2
		tm.commentRetryWindow = 40 * time.Millisecond
		tm.commentRetryBackoff = func(int) time.Duration { return 80 * time.Millisecond } // strictly past the 40ms window
		cs, err := tm.readCommentsBounded(context.Background())
		if !protocol.IsTransient(err) || !strings.Contains(fmt.Sprint(err), "503") {
			t.Fatalf("the expired window must surface the last upstream transient: %v", err)
		}
		if cs != nil {
			t.Fatalf("no comments must be returned on expiry: %+v", cs)
		}
		if got := sink.reads(); got != 1 {
			t.Fatalf("the retry read must not run once the window expired: %d reads", got)
		}
	})
}

// A parent cancellation landing during a backoff sleep leaves timer.C and
// rctx.Done both ready — whichever the select picks, the parent's
// cancellation must win over the last transient and no retry read may run.
// The cancellation is triggered from the commentRetryBackoff hook, which
// runs only after the code has entered the backoff phase (the entry and
// per-attempt ctx.Err checks have already passed), so it can never fire
// before the first read completes, and the outcome stays deterministic
// even though the select branch is not.
func TestReadCommentsBoundedCancelDuringBackoffBeatsTransient(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		sink := &flakyCommentsSink{memSink: &memSink{repo: "r"}, fails: 100, blockAfter: 100}
		tm := retryTeam(sink)
		tm.commentRetryAttempts = 3
		tm.commentRetryWindow = time.Second
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var once sync.Once
		tm.commentRetryBackoff = func(int) time.Duration {
			once.Do(cancel) // land inside the first backoff, after it has definitely begun
			return 5 * time.Millisecond
		}
		cs, err := tm.readCommentsBounded(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the parent cancellation must outrank the last transient: %v", err)
		}
		if cs != nil {
			t.Fatalf("no comments must be returned on cancellation: %+v", cs)
		}
		if got := sink.reads(); got != 1 {
			t.Fatalf("no retry read may run once the parent is cancelled: %d reads", got)
		}
	})
}
