package team

// The bounded in-place transient retry for the Team's project-state reads
// (#742): integration reads the project base and the version check reads
// the issue with the same bounded defaults #687 gave the comment channel.
// A short upstream burst recovers where the Team stands without firing the
// auto-wait signal; a persistent outage falls through to the existing wait
// exit with the original, redacted, bounded tail cause; a permanent failure
// or cancellation never waits.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// flakyReadSink injects scripted Base/Issue behaviour while delegating
// every other Sink operation to memSink. The first read of each op inspects
// the context so tests can prove the initial read keeps the parent's own
// bound (no retry-window deadline). Faults run without the sink lock so
// they can block on the read context.
type flakyReadSink struct {
	*memSink
	mu                    sync.Mutex
	baseCalls             int
	issueCalls            int
	baseFault             func(call int, ctx context.Context) (string, error)
	issueFault            func(call int, ctx context.Context) (protocol.Issue, error)
	firstBaseHasDeadline  bool
	firstIssueHasDeadline bool
}

func (s *flakyReadSink) Base(ctx context.Context) (string, error) {
	s.mu.Lock()
	s.baseCalls++
	n, fault := s.baseCalls, s.baseFault
	if n == 1 {
		_, s.firstBaseHasDeadline = ctx.Deadline()
	}
	s.mu.Unlock()
	if fault != nil {
		return fault(n, ctx)
	}
	return s.memSink.Base(ctx)
}

func (s *flakyReadSink) Issue(ctx context.Context) (protocol.Issue, error) {
	s.mu.Lock()
	s.issueCalls++
	n, fault := s.issueCalls, s.issueFault
	if n == 1 {
		_, s.firstIssueHasDeadline = ctx.Deadline()
	}
	s.mu.Unlock()
	if fault != nil {
		return fault(n, ctx)
	}
	return s.memSink.Issue(ctx)
}

func (s *flakyReadSink) counts() (base, issue int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.baseCalls, s.issueCalls
}

func (s *flakyReadSink) firstDeadlines() (base, issue bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.firstBaseHasDeadline, s.firstIssueHasDeadline
}

// fastReadRetry shrinks the shared bounded retry policy for one Run so a
// regression exercises the real entry point without spending seconds in
// each backoff sleep. The production defaults remain untouched.
func fastReadRetry(attempts int) RunOption {
	return func(t *team) {
		t.commentRetryAttempts = attempts
		t.commentRetryBackoff = fastRetry(attempts)
		t.commentRetryWindow = 2 * time.Second
	}
}

// directReadTeam builds the fields the Base/Issue entry points need so the
// regressions below exercise integrateResults and observeIssue directly.
func directReadTeam(s protocol.Sink) *team {
	j := protocol.Job{Issue: protocol.Issue{ID: "I-1", Title: "add feature", Body: "do it"}}
	j.Digest = protocol.Digest(j.Issue)
	return &team{
		sink: s, session: "retry-test", job: j,
		inbox: map[string][]msg{}, members: map[string]*member{},
	}
}

func retryNoteCount(sink *memSink, label string) int {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	n := 0
	for _, ev := range sink.events {
		if ev.Kind == "note" && strings.Contains(ev.Text, label+" read failed (transient)") {
			n++
		}
	}
	return n
}

func retryNotes(sink *memSink, label string) []protocol.Event {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	var out []protocol.Event
	for _, ev := range sink.events {
		if ev.Kind == "note" && strings.Contains(ev.Text, label+" read failed (transient)") {
			out = append(out, ev)
		}
	}
	return out
}

// The shared policy is literally the #687 comment-retry policy unless a
// test overrides it, so Base and Issue use the same bounded defaults.
func TestReadRetryPolicySharedDefaults(t *testing.T) {
	t.Parallel()
	tm := &team{}
	attempts, backoff, window := tm.readRetryPolicy()
	if attempts != commentRetryAttempts || window != commentRetryWindow {
		t.Fatalf("shared defaults drifted: attempts=%d window=%s", attempts, window)
	}
	if got := backoff(0); got != 2*time.Second {
		t.Fatalf("first backoff = %s, want 2s", got)
	}
	if got := backoff(1); got != 4*time.Second {
		t.Fatalf("second backoff = %s, want 4s", got)
	}
	tm.commentRetryAttempts, tm.commentRetryWindow = 3, time.Minute
	tm.commentRetryBackoff = fastRetry(3)
	attempts, backoff, window = tm.readRetryPolicy()
	if attempts != 3 || window != time.Minute || backoff(0) != 5*time.Millisecond {
		t.Fatalf("test overrides must apply to every read: attempts=%d window=%s backoff=%s", attempts, window, backoff(0))
	}
}

// Through the real Run entry point: integration reads the project base,
// hits two transient 503s, recovers inside the bounded window and the Team
// continues to its next Lead decision without firing the auto-wait signal.
func TestBaseReadRecoversInPlaceAndTeamContinues(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/base-retry"
	base := j.Base
	sink := &flakyReadSink{
		memSink: &memSink{repo: repo},
		baseFault: func(call int, _ context.Context) (string, error) {
			if call <= 2 {
				return "", &sinkTransientErr{msg: sinkCause}
			}
			return base, nil
		},
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_integrate","arguments":{}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"integration survived the transient base outage"}}`,
	})
	res, err := Run(t.Context(), j, protocol.Models{Lead: lead}, dir, sink, fastReadRetry(2))
	if err != nil || res.Status != "no_changes" || res.Summary != "integration survived the transient base outage" {
		t.Fatalf("the recovered base read must let the Team continue: %v %+v", err, res)
	}
	if baseCalls, _ := sink.counts(); baseCalls != 3 {
		t.Fatalf("two transient failures then one success = 3 base reads, got %d", baseCalls)
	}
	if sink.hasEvent("wait", "") {
		t.Fatalf("a recovered read must not fire the auto-wait exit: %v", sink.kinds())
	}
	if sink.hasEvent("note", "read project target failed") {
		t.Fatalf("a recovered base read must not surface as a read failure: %v", sink.kinds())
	}
	if n := retryNoteCount(sink.memSink, "base"); n != 2 {
		t.Fatalf("each in-place retry logs one observation, got %d", n)
	}
}

// Through the real Run entry point: the loop-top issue read hits two
// transient failures, recovers inside the bounded window and the in-flight
// Team reaches its Lead decision normally.
func TestIssueReadRecoversInPlaceAndTeamContinues(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/issue-retry"
	j.Digest = protocol.Digest(j.Issue)
	issue := j.Issue
	sink := &flakyReadSink{
		memSink: &memSink{repo: repo, issue: &issue},
		issueFault: func(call int, _ context.Context) (protocol.Issue, error) {
			if call <= 2 {
				return protocol.Issue{}, &sinkTransientErr{msg: sinkCause}
			}
			return issue, nil
		},
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_no_changes","arguments":{"summary":"issue read recovered in place"}}`,
	})
	res, err := Run(t.Context(), j, protocol.Models{Lead: lead}, dir, sink, fastReadRetry(2))
	if err != nil || res.Status != "no_changes" || res.Summary != "issue read recovered in place" {
		t.Fatalf("the recovered issue read must let the Team continue: %v %+v", err, res)
	}
	if _, issueCalls := sink.counts(); issueCalls != 4 {
		t.Fatalf("two failures + recovery + no_changes check = 4 issue reads, got %d", issueCalls)
	}
	if sink.hasEvent("wait", "") {
		t.Fatalf("a recovered read must not fire the auto-wait exit: %v", sink.kinds())
	}
	if sink.hasEvent("failure", "") {
		t.Fatalf("a recovered read must not fail the Team: %v", sink.kinds())
	}
	if n := retryNoteCount(sink.memSink, "issue"); n != 2 {
		t.Fatalf("each in-place retry logs one observation, got %d", n)
	}
}

// A long, credential-shaped upstream cause: the retry notes and the wait
// result must keep the bounded redacted tail, never the leaked token or an
// unbounded body.
func longTransientCause(label string) string {
	return "HEAD_ONLY_MARKER " + strings.Repeat("padding ", 100) + label +
		": HTTP 503: GnuTLS, handshake failed: The TLS connection was non-properly terminated. token=super-secret-tail"
}

func assertRedactedTail(t *testing.T, label, text string) {
	t.Helper()
	if !strings.Contains(text, label) || !strings.Contains(text, "non-properly terminated") {
		t.Fatalf("%s diagnostic must keep the tail cause: %q", label, text)
	}
	if strings.Contains(text, "super-secret-tail") {
		t.Fatalf("%s diagnostic leaked the credential: %q", label, text)
	}
	if strings.Contains(text, "HEAD_ONLY_MARKER") {
		t.Fatalf("%s diagnostic must keep the bounded tail, not the head: %q", label, text)
	}
	if strings.ContainsAny(text, "\r\n") {
		t.Fatalf("%s diagnostic must stay on one line: %q", label, text)
	}
	if n := len([]rune(text)); n > 500 {
		t.Fatalf("%s diagnostic must stay bounded, got %d runes: %q", label, n, text)
	}
}

// Through integrateResults: a persistent transient base outage exhausts the
// bounded window, keeps the original upstream transient (never a local
// timeout), fires the existing external-read wait signal and preserves the
// redacted bounded tail in the wait result and retry observations.
func TestBaseReadExhaustedWindowPreservesTransientCause(t *testing.T) {
	t.Parallel()
	long := longTransientCause("base")
	sink := &flakyReadSink{
		memSink: &memSink{repo: "r"},
		baseFault: func(int, context.Context) (string, error) {
			return "", &sinkTransientErr{msg: long}
		},
	}
	tm := directReadTeam(sink)
	tm.commentRetryAttempts, tm.commentRetryBackoff, tm.commentRetryWindow = 2, fastRetry(2), time.Second
	start := time.Now()
	_, done, err := tm.integrateResults(t.Context(), operation{})
	if done || err == nil || !protocol.IsTransient(err) || err.Error() != long {
		t.Fatalf("the exhausted window must return the last upstream transient: done=%v err=%v", done, err)
	}
	if baseCalls, _ := sink.counts(); baseCalls != 3 {
		t.Fatalf("one initial read plus %d retries = 3, got %d", commentRetryAttempts, baseCalls)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("the fast retry test must stay bounded, took %s", elapsed)
	}
	w := tm.extWaitPending()
	if w == nil || !w.read {
		t.Fatalf("the exhausted base read must fire the external-read wait signal: %+v", w)
	}
	assertRedactedTail(t, "base", w.cause)
	notes := retryNotes(sink.memSink, "base")
	if len(notes) != 2 {
		t.Fatalf("each in-place retry logs one observation, got %d: %+v", len(notes), notes)
	}
	for _, ev := range notes {
		assertRedactedTail(t, "base", ev.Text)
	}
	res, err := tm.waitResult(context.Background(), w)
	if err != nil || res.Status != "wait" {
		t.Fatalf("the existing wait exit must produce the auto-wait result: %v %+v", err, res)
	}
	if !strings.Contains(res.Summary, "GnuTLS") || strings.Contains(res.Summary, "super-secret-tail") {
		t.Fatalf("the wait summary must carry the redacted cause: %q", res.Summary)
	}
	if !sink.hasEvent("wait", "GnuTLS") || sink.hasEvent("wait", "super-secret-tail") {
		t.Fatalf("the wait log must carry the redacted cause: %+v", sink.events)
	}
}

// Through observeIssue: a persistent transient issue outage exhausts the
// bounded window, keeps the original upstream transient, fires the same
// external-read wait signal and preserves the redacted bounded tail.
func TestIssueReadExhaustedWindowPreservesTransientCause(t *testing.T) {
	t.Parallel()
	long := longTransientCause("issue")
	sink := &flakyReadSink{
		memSink: &memSink{repo: "r"},
		issueFault: func(int, context.Context) (protocol.Issue, error) {
			return protocol.Issue{}, &sinkTransientErr{msg: long}
		},
	}
	tm := directReadTeam(sink)
	tm.commentRetryAttempts, tm.commentRetryBackoff, tm.commentRetryWindow = 2, fastRetry(2), time.Second
	changed, err := tm.observeIssue(t.Context())
	if changed || err == nil || !protocol.IsTransient(err) || err.Error() != long {
		t.Fatalf("the exhausted window must return the last upstream transient: changed=%v err=%v", changed, err)
	}
	if _, issueCalls := sink.counts(); issueCalls != 3 {
		t.Fatalf("one initial read plus %d retries = 3, got %d", commentRetryAttempts, issueCalls)
	}
	w := tm.extWaitPending()
	if w == nil || !w.read {
		t.Fatalf("the exhausted issue read must fire the external-read wait signal: %+v", w)
	}
	assertRedactedTail(t, "issue", w.cause)
	notes := retryNotes(sink.memSink, "issue")
	if len(notes) != 2 {
		t.Fatalf("each in-place retry logs one observation, got %d: %+v", len(notes), notes)
	}
	for _, ev := range notes {
		assertRedactedTail(t, "issue", ev.Text)
	}
	res, err := tm.waitResult(context.Background(), w)
	if err != nil || res.Status != "wait" || !strings.Contains(res.Summary, "GnuTLS") || strings.Contains(res.Summary, "super-secret-tail") {
		t.Fatalf("the existing wait exit must carry the redacted cause: %v %+v", err, res)
	}
}

// When the retry window deadline fires during a hung retry read, the
// original upstream transient — not the local DeadlineExceeded — decides
// the result for both Base and Issue.
func TestReadWindowTimeoutPreservesOriginalTransient(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		read func(t *testing.T, sink *flakyReadSink, tm *team, ctx context.Context)
	}{
		{
			name: "base",
			read: func(t *testing.T, sink *flakyReadSink, tm *team, ctx context.Context) {
				t.Helper()
				_, _, err := tm.integrateResults(ctx, operation{})
				if err == nil || !protocol.IsTransient(err) || !strings.Contains(err.Error(), "503 original base") || strings.Contains(err.Error(), "deadline") {
					t.Fatalf("window timeout must preserve the upstream base transient, got %v", err)
				}
				if baseCalls, _ := sink.counts(); baseCalls != 2 {
					t.Fatalf("one initial read plus one deadline-cut retry = 2, got %d", baseCalls)
				}
			},
		},
		{
			name: "issue",
			read: func(t *testing.T, sink *flakyReadSink, tm *team, ctx context.Context) {
				t.Helper()
				_, err := tm.observeIssue(ctx)
				if err == nil || !protocol.IsTransient(err) || !strings.Contains(err.Error(), "503 original issue") || strings.Contains(err.Error(), "deadline") {
					t.Fatalf("window timeout must preserve the upstream issue transient, got %v", err)
				}
				if _, issueCalls := sink.counts(); issueCalls != 2 {
					t.Fatalf("one initial read plus one deadline-cut retry = 2, got %d", issueCalls)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cause := "HTTP 503: 503 original " + tc.name
			sink := &flakyReadSink{memSink: &memSink{repo: "r"}}
			if tc.name == "base" {
				sink.baseFault = func(call int, ctx context.Context) (string, error) {
					if call == 1 {
						return "", &sinkTransientErr{msg: cause}
					}
					<-ctx.Done()
					return "", ctx.Err()
				}
			} else {
				sink.issueFault = func(call int, ctx context.Context) (protocol.Issue, error) {
					if call == 1 {
						return protocol.Issue{}, &sinkTransientErr{msg: cause}
					}
					<-ctx.Done()
					return protocol.Issue{}, ctx.Err()
				}
			}
			tm := directReadTeam(sink)
			tm.commentRetryAttempts, tm.commentRetryBackoff, tm.commentRetryWindow = 2, fastRetry(2), 60*time.Millisecond
			start := time.Now()
			tc.read(t, sink, tm, t.Context())
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("the window deadline must bound the retry, took %s", elapsed)
			}
			w := tm.extWaitPending()
			if w == nil || !w.read || !strings.Contains(w.cause, "503 original "+tc.name) {
				t.Fatalf("the wait cause must keep the original upstream transient: %+v", w)
			}
		})
	}
}

// The retry window is anchored only after the first transient failure: the
// initial Base and Issue reads run on the parent's own bound, without the
// shared window deadline.
func TestReadWindowStartsAfterFirstTransient(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, sink *flakyReadSink, tm *team) error
	}{
		{
			name: "base",
			run: func(t *testing.T, sink *flakyReadSink, tm *team) error {
				got, err := tm.readBaseBounded(t.Context())
				if err == nil && got != "base-ok" {
					t.Fatalf("recovered base = %q", got)
				}
				return err
			},
		},
		{
			name: "issue",
			run: func(t *testing.T, sink *flakyReadSink, tm *team) error {
				_, err := tm.readIssueBounded(t.Context())
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := &flakyReadSink{memSink: &memSink{repo: "r"}}
			if tc.name == "base" {
				sink.baseFault = func(call int, ctx context.Context) (string, error) {
					if call == 1 {
						select {
						case <-time.After(50 * time.Millisecond):
						case <-ctx.Done():
							return "", ctx.Err()
						}
						return "", &sinkTransientErr{msg: sinkCause}
					}
					return "base-ok", nil
				}
			} else {
				sink.issueFault = func(call int, ctx context.Context) (protocol.Issue, error) {
					if call == 1 {
						select {
						case <-time.After(50 * time.Millisecond):
						case <-ctx.Done():
							return protocol.Issue{}, ctx.Err()
						}
						return protocol.Issue{}, &sinkTransientErr{msg: sinkCause}
					}
					return protocol.Issue{ID: "I-1", Title: "add feature", Body: "do it"}, nil
				}
			}
			tm := directReadTeam(sink)
			tm.commentRetryAttempts, tm.commentRetryBackoff, tm.commentRetryWindow = 1, fastRetry(1), time.Second
			if err := tc.run(t, sink, tm); err != nil {
				t.Fatalf("a slow initial read must not consume the retry window: %v", err)
			}
			firstBase, firstIssue := sink.firstDeadlines()
			hadDeadline := firstIssue
			if tc.name == "base" {
				hadDeadline = firstBase
			}
			if hadDeadline {
				t.Fatal("the initial read must run on the parent context, without the retry window deadline")
			}
			baseCalls, issueCalls := sink.counts()
			reads := issueCalls
			if tc.name == "base" {
				reads = baseCalls
			}
			if reads != 2 {
				t.Fatalf("one slow read plus one in-place retry = 2, got %d", reads)
			}
		})
	}
}

// A permanent failure never spends any backoff for either entry point and
// keeps the existing non-transient semantics.
func TestReadPermanentFailureNoRetry(t *testing.T) {
	t.Parallel()
	t.Run("base", func(t *testing.T) {
		sink := &flakyReadSink{
			memSink: &memSink{repo: "r"},
			baseFault: func(int, context.Context) (string, error) {
				return "", &plainSinkErr{msg: "base: HTTP 401: Bad credentials token=base-secret"}
			},
		}
		tm := directReadTeam(sink)
		backoffs := 0
		tm.commentRetryAttempts = 2
		tm.commentRetryBackoff = func(int) time.Duration { backoffs++; return 5 * time.Millisecond }
		tm.commentRetryWindow = time.Second
		start := time.Now()
		_, done, err := tm.integrateResults(t.Context(), operation{})
		if done || err != nil {
			t.Fatalf("a permanent base failure keeps its note-and-continue semantics: done=%v err=%v", done, err)
		}
		if baseCalls, _ := sink.counts(); baseCalls != 1 {
			t.Fatalf("a permanent base failure must not retry, got %d reads", baseCalls)
		}
		if backoffs != 0 || time.Since(start) > time.Second {
			t.Fatalf("a permanent base failure must not enter backoff: backoffs=%d elapsed=%s", backoffs, time.Since(start))
		}
		if w := tm.extWaitPending(); w != nil {
			t.Fatalf("a permanent base failure must not fire the auto-wait signal: %+v", w)
		}
		if !sink.hasEvent("note", "read project target failed") || sink.hasEvent("note", "base-secret") {
			t.Fatalf("the permanent base failure must be noted, redacted: %+v", sink.events)
		}
	})
	t.Run("issue", func(t *testing.T) {
		sink := &flakyReadSink{
			memSink: &memSink{repo: "r"},
			issueFault: func(int, context.Context) (protocol.Issue, error) {
				return protocol.Issue{}, &plainSinkErr{msg: "issue: HTTP 401: Bad credentials token=issue-secret"}
			},
		}
		tm := directReadTeam(sink)
		backoffs := 0
		tm.commentRetryAttempts = 2
		tm.commentRetryBackoff = func(int) time.Duration { backoffs++; return 5 * time.Millisecond }
		tm.commentRetryWindow = time.Second
		start := time.Now()
		changed, err := tm.observeIssue(t.Context())
		if changed || err == nil || !strings.Contains(err.Error(), "401") {
			t.Fatalf("a permanent issue failure must surface immediately: changed=%v err=%v", changed, err)
		}
		if _, issueCalls := sink.counts(); issueCalls != 1 {
			t.Fatalf("a permanent issue failure must not retry, got %d reads", issueCalls)
		}
		if backoffs != 0 || time.Since(start) > time.Second {
			t.Fatalf("a permanent issue failure must not enter backoff: backoffs=%d elapsed=%s", backoffs, time.Since(start))
		}
		if w := tm.extWaitPending(); w != nil {
			t.Fatalf("a permanent issue failure must not fire the auto-wait signal: %+v", w)
		}
	})
}

// Cancellation outranks the retry for both Base and Issue: a pre-canceled
// context never reads at all, and a cancellation landing during the backoff
// or a hung retry read ends the call promptly with the context error, never
// the recorded transient.
func TestReadCancellationPriority(t *testing.T) {
	t.Parallel()
	entry := map[string]func(tm *team, ctx context.Context) error{
		"base": func(tm *team, ctx context.Context) error {
			_, _, err := tm.integrateResults(ctx, operation{})
			return err
		},
		"issue": func(tm *team, ctx context.Context) error {
			_, err := tm.observeIssue(ctx)
			return err
		},
	}
	for _, name := range []string{"base", "issue"} {
		call := entry[name]
		t.Run(name+"/before-read", func(t *testing.T) {
			sink := &flakyReadSink{memSink: &memSink{repo: "r"}}
			setFaults(sink, name, func(call int, ctx context.Context) error {
				return &sinkTransientErr{msg: sinkCause}
			})
			tm := directReadTeam(sink)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			start := time.Now()
			err := call(tm, ctx)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("a pre-canceled context must return at once: %v", err)
			}
			baseCalls, issueCalls := sink.counts()
			reads := issueCalls
			if name == "base" {
				reads = baseCalls
			}
			if reads != 0 || time.Since(start) > time.Second {
				t.Fatalf("no read may start under a canceled context: reads=%d elapsed=%s", reads, time.Since(start))
			}
			if w := tm.extWaitPending(); w != nil {
				t.Fatalf("a canceled context must not fire the auto-wait signal: %+v", w)
			}
		})
		t.Run(name+"/during-initial-read", func(t *testing.T) {
			sink := &flakyReadSink{memSink: &memSink{repo: "r"}}
			setFaults(sink, name, func(call int, ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			})
			tm := directReadTeam(sink)
			tm.commentRetryAttempts = 2
			tm.commentRetryWindow = time.Second
			tm.commentRetryBackoff = fastRetry(2)
			ctx, cancel := context.WithCancel(context.Background())
			go func() {
				time.Sleep(150 * time.Millisecond)
				cancel()
			}()
			start := time.Now()
			err := call(tm, ctx)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("a cancellation during the initial read must end at once: %v", err)
			}
			baseCalls, issueCalls := sink.counts()
			reads := issueCalls
			if name == "base" {
				reads = baseCalls
			}
			if reads != 1 || time.Since(start) > time.Second {
				t.Fatalf("only the initial read may run: reads=%d elapsed=%s", reads, time.Since(start))
			}
			if w := tm.extWaitPending(); w != nil {
				t.Fatalf("a canceled context must not fire the auto-wait signal: %+v", w)
			}
		})
		t.Run(name+"/during-backoff", func(t *testing.T) {
			sink := &flakyReadSink{memSink: &memSink{repo: "r"}}
			setFaults(sink, name, func(call int, ctx context.Context) error {
				return &sinkTransientErr{msg: sinkCause}
			})
			tm := directReadTeam(sink)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var once sync.Once
			tm.commentRetryAttempts = 3
			tm.commentRetryWindow = time.Second
			tm.commentRetryBackoff = func(int) time.Duration {
				once.Do(cancel)
				return 5 * time.Millisecond
			}
			start := time.Now()
			err := call(tm, ctx)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("a cancellation during backoff must outrank the transient: %v", err)
			}
			baseCalls, issueCalls := sink.counts()
			reads := issueCalls
			if name == "base" {
				reads = baseCalls
			}
			if reads != 1 || time.Since(start) > time.Second {
				t.Fatalf("no retry read may run after cancellation: reads=%d elapsed=%s", reads, time.Since(start))
			}
			if w := tm.extWaitPending(); w != nil {
				t.Fatalf("a canceled context must not fire the auto-wait signal: %+v", w)
			}
		})
		t.Run(name+"/during-retry-io", func(t *testing.T) {
			sink := &flakyReadSink{memSink: &memSink{repo: "r"}}
			setFaults(sink, name, func(call int, ctx context.Context) error {
				if call == 1 {
					return &sinkTransientErr{msg: sinkCause}
				}
				<-ctx.Done()
				return ctx.Err()
			})
			tm := directReadTeam(sink)
			tm.commentRetryAttempts = 2
			tm.commentRetryWindow = time.Second
			tm.commentRetryBackoff = fastRetry(2)
			ctx, cancel := context.WithCancel(context.Background())
			go func() {
				time.Sleep(150 * time.Millisecond)
				cancel()
			}()
			start := time.Now()
			err := call(tm, ctx)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("a cancellation during a hung retry read must end promptly: %v", err)
			}
			baseCalls, issueCalls := sink.counts()
			reads := issueCalls
			if name == "base" {
				reads = baseCalls
			}
			if reads != 2 {
				t.Fatalf("the initial read plus the hung retry = 2, got %d", reads)
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("the canceled retry read must end promptly, took %s", elapsed)
			}
			if w := tm.extWaitPending(); w != nil {
				t.Fatalf("a canceled context must not fire the auto-wait signal: %+v", w)
			}
		})
	}
}

// A permanent failure that follows one transient failure is returned as
// the final error and never masked by the recorded transient or another
// retry.
func TestReadFinalPermanentErrorAfterTransient(t *testing.T) {
	t.Parallel()
	t.Run("base", func(t *testing.T) {
		sink := &flakyReadSink{
			memSink: &memSink{repo: "r"},
			baseFault: func(call int, _ context.Context) (string, error) {
				if call == 1 {
					return "", &sinkTransientErr{msg: sinkCause}
				}
				return "", &plainSinkErr{msg: "base: HTTP 401: Bad credentials"}
			},
		}
		tm := directReadTeam(sink)
		tm.commentRetryAttempts, tm.commentRetryBackoff, tm.commentRetryWindow = 2, fastRetry(2), time.Second
		_, done, err := tm.integrateResults(t.Context(), operation{})
		if done || err != nil {
			t.Fatalf("the final permanent base failure keeps note-and-continue semantics: done=%v err=%v", done, err)
		}
		if baseCalls, _ := sink.counts(); baseCalls != 2 {
			t.Fatalf("one transient + one permanent read = 2, got %d", baseCalls)
		}
		if w := tm.extWaitPending(); w != nil {
			t.Fatalf("a final permanent failure must not fire the wait signal: %+v", w)
		}
		if !sink.hasEvent("note", "401") {
			t.Fatalf("the final permanent cause must surface: %+v", sink.events)
		}
	})
	t.Run("issue", func(t *testing.T) {
		sink := &flakyReadSink{
			memSink: &memSink{repo: "r"},
			issueFault: func(call int, _ context.Context) (protocol.Issue, error) {
				if call == 1 {
					return protocol.Issue{}, &sinkTransientErr{msg: sinkCause}
				}
				return protocol.Issue{}, &plainSinkErr{msg: "issue: HTTP 401: Bad credentials"}
			},
		}
		tm := directReadTeam(sink)
		tm.commentRetryAttempts, tm.commentRetryBackoff, tm.commentRetryWindow = 2, fastRetry(2), time.Second
		changed, err := tm.observeIssue(t.Context())
		if changed || err == nil || protocol.IsTransient(err) || !strings.Contains(err.Error(), "401") {
			t.Fatalf("the final permanent issue failure must surface as-is: changed=%v err=%v", changed, err)
		}
		if _, issueCalls := sink.counts(); issueCalls != 2 {
			t.Fatalf("one transient + one permanent read = 2, got %d", issueCalls)
		}
		if w := tm.extWaitPending(); w != nil {
			t.Fatalf("a final permanent failure must not fire the wait signal: %+v", w)
		}
	})
}

func setFaults(sink *flakyReadSink, name string, errFor func(call int, ctx context.Context) error) {
	if name == "base" {
		sink.baseFault = func(call int, ctx context.Context) (string, error) {
			return "", errFor(call, ctx)
		}
		return
	}
	sink.issueFault = func(call int, ctx context.Context) (protocol.Issue, error) {
		return protocol.Issue{}, errFor(call, ctx)
	}
}
