package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/scheduler"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

func TestReviewerCIHandoffResumesAfterTerminalLogWrite(t *testing.T) {
	ctx := t.Context()
	engine, task, repo, _, wsDir := newReviewerFixture(t)
	run := seedHotDetachedReview(t, engine, &task, repo, wsDir, &fakeDetachable{})
	const summary = "merge: ci checks not green: compile (FAILURE)"
	writer, err := runlog.Reopen(ctx, engine.Store, engine.LogRoot, run)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Trace(ctx, runlog.Entry{Type: "result", Detail: map[string]any{
		"status": "failed", "summary": summary, "session_id": run.SessionID,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := runlog.Tail(engine.LogRoot, run, 1)
	if err != nil {
		t.Fatal(err)
	}
	writer, err = runlog.Reopen(ctx, engine.Store, engine.LogRoot, run)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if err := engine.finishCIRouteRun(ctx, writer, run, summary); err != nil {
		t.Fatal(err)
	}
	after, err := runlog.Tail(engine.LogRoot, run, 1)
	if err != nil || after.NextOffset != before.NextOffset {
		t.Fatalf("the terminal log record was written again: before=%d after=%d err=%v", before.NextOffset, after.NextOffset, err)
	}
	finished, err := engine.Store.Run(ctx, task.ID, run.ID)
	if err != nil || finished.Status != "failed" || finished.Summary != summary || finished.FinishedAt == nil {
		t.Fatalf("terminal run was not settled: %+v (%v)", finished, err)
	}
}

// exitedShimClient is a shimTransport fake whose child already exited: the
// stdio driver's Close therefore returns nil without signalling anything
// while AckExit still fails — exactly the unconfirmed teardown the committed
// CI handoff paths must catch by proving process absence.
type exitedShimClient struct {
	shimTransport
	acks int
}

func (c *exitedShimClient) Status(context.Context) (shim.Status, error) {
	return shim.Status{Exited: true}, nil
}

func (c *exitedShimClient) AckExit(context.Context) error {
	c.acks++
	return errors.New("fixture: ack refused")
}

func (c *exitedShimClient) Close() error { return nil }

func mustProcessMarker(t *testing.T, pid int) string {
	t.Helper()
	marker, err := sysproc.ProcessMarker(context.Background(), pid)
	if err != nil {
		t.Fatalf("process marker for pid %d: %v", pid, err)
	}
	return marker
}

// TestReviewerCIHandoffTeardownStopsOnUnconfirmedClose proves that a
// committed Reviewer CI handoff whose teardown cannot be confirmed — the
// production stdio driver's Close returns nil while the stored shim identity
// is still a live process — preserves the frozen sidecar, scratch and
// recovery run and blocks the auto-repair successor and Lead progression on
// both the in-process settle path and the already-applied resume path. The
// restart with a definite fake close then settles the same committed fixture
// with exactly-once cleanup before the Running successor reaches its first
// Lead drain boundary.
func TestReviewerCIHandoffTeardownStopsOnUnconfirmedClose(t *testing.T) {
	for _, tc := range []struct {
		name    string
		applied bool
	}{
		{name: "handoff"},
		{name: "applied", applied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
			ctx := t.Context()
			repo.MaxCIRepairRounds = 1
			if tc.applied {
				// The fresh CI failure must hit the afterReview gate after the
				// verdict persists, not the manual readyForApproval shortcut.
				repo.MergePolicy = "auto-if-green"
			}
			engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return repo, nil }
			// The live daemon process stands in for a still-live shim (Close
			// cannot make it absent) while the child identity recorded on the
			// run stays definitely absent: Status already reports the child
			// exited, so only the shim proves the teardown unconfirmed.
			childPID, childMarker := 4194304, "absent-child-marker"
			pid, marker := os.Getpid(), mustProcessMarker(t, os.Getpid())
			initial := &fakeDetachable{events: make(chan SessionEvent), pid: childPID, marker: childMarker}
			run := seedHotDetachedReview(t, engine, &task, repo, wsDir, initial)
			task, err := engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(current *store.Task) error {
				current.ReviewReport = approveVerdictText()
				current.ReviewRounds, current.ReviewedBaseSHA = 1, reviewFrozenBase
				if tc.applied {
					current.ReviewedSHA = reviewCandidateHEAD
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			binding, err := loadReviewContinuation(run, &task)
			if err != nil {
				t.Fatal(err)
			}
			if tc.applied {
				binding.Result = &reviewerTurnResult{Text: approveVerdictText(), SessionID: "sess-1",
					TokensIn: 4, TokensOut: 3}
				if err := saveReviewContinuation(run, binding); err != nil {
					t.Fatal(err)
				}
			}
			host := engine.GitHub.(*fakeReviewGitHub)
			host.pr.ChecksGreen = false
			host.pr.Checks = []merge.CheckEvidence{{Name: "compile", Conclusion: "FAILURE"}}
			meta := shim.Meta{ShimID: "s1", Role: roleReview, TaskID: task.ID, Kind: shim.KindDuplex,
				RunID: strconv.FormatInt(run.ID, 10), Dir: t.TempDir(),
				ShimPID: pid, ShimStartTime: marker, ChildPID: childPID, ChildStartTime: childMarker}
			client := &exitedShimClient{}
			newUnconfirmedDriver := func() *stdioDriver {
				d := newStdioDriver(CLI{}, SessionConfig{Role: repo.Roles.Reviewer}, piProtocol{})
				d.transport = &detachedTransport{meta: meta, client: client}
				// A consumed subscription: the production Close path attempts the
				// AckExit acknowledgement exactly once before returning nil.
				d.done = make(chan struct{})
				close(d.done)
				return d
			}
			// An active auto-repair successor must never start before the
			// Reviewer cleanup: the drain boundary proves the ordering.
			drainCalls := 0
			engine.DrainMode = func(context.Context) (string, error) {
				drainCalls++
				if worktrees.cleanups != 1 {
					t.Fatalf("Lead started before Reviewer cleanup: %d cleanups", worktrees.cleanups)
				}
				return "", ErrHotDetach
			}
			// Stage 1: the unconfirmed close must stop before cleanup on both
			// the in-process settle path and the applied resume path.
			if !tc.applied {
				writer, werr := runlog.Reopen(ctx, engine.Store, engine.LogRoot, run)
				if werr != nil {
					t.Fatal(werr)
				}
				defer writer.Close()
				verdict, perr := review.Parse(approveVerdictText())
				if perr != nil {
					t.Fatal(perr)
				}
				result := &reviewerTurnResult{Text: approveVerdictText(), SessionID: "sess-1"}
				ws := Workspace{Dir: wsDir, BaseSHA: reviewFrozenBase, Branch: task.Branch}
				scratch := Workspace{Dir: binding.ScratchWorkspace, BaseSHA: reviewFrozenBase}
				err = engine.applyDetachedOutcome(ctx, &task, repo, &run, &binding, ws, scratch,
					&reviewerSession{DetachableSession: newUnconfirmedDriver()}, writer, verdict, result, func() {})
			} else {
				engine.Detached.Attach = func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
					return newUnconfirmedDriver(), nil
				}
				probe := resumeProbe{}
				err = engine.ResumeReviewer(ctx, task, meta, probe.ready)
				if probe.calls != 1 {
					t.Fatalf("ready called %d times, want once", probe.calls)
				}
			}
			if err == nil || !errors.Is(err, store.ErrDeferredReviewerCleanup) ||
				!errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("unconfirmed close must stop the committed settle path: %v", err)
			}
			if client.acks != 1 {
				t.Fatalf("AckExit attempts = %d, want exactly one before the unconfirmed nil Close", client.acks)
			}
			if worktrees.cleanups != 0 {
				t.Fatalf("scratch cleaned %d times despite the unconfirmed close", worktrees.cleanups)
			}
			if drainCalls != 0 {
				t.Fatalf("Lead progressed %d times despite the unconfirmed close", drainCalls)
			}
			// The auto-repair route committed durably, the run settled exactly
			// once, and the frozen sidecar and mailbox slot survive for the
			// restart. The deferred cleanup wrote no failure state.
			routed, terr := engine.Store.Task(ctx, task.ID)
			if terr != nil || routed.State != store.Running || routed.ResumeState != "" ||
				routed.CIRepairRounds != 1 || routed.ReviewRounds != 1 || routed.ReviewedSHA != "" {
				t.Fatalf("CI handoff was not committed durably: %+v (%v)", routed, terr)
			}
			if _, aerr := engine.Store.OpenAttention(ctx, task.ID); !errors.Is(aerr, store.ErrNotFound) {
				t.Fatalf("deferred cleanup must not open attention over the committed route: %v", aerr)
			}
			finished, rerr := engine.Store.Run(ctx, task.ID, run.ID)
			// The applied resume finished its same run durably before the CI
			// handoff committed; the fresh settle failed it with the route.
			wantRunStatus := "failed"
			if tc.applied {
				wantRunStatus = "done"
			}
			if rerr != nil || finished.Status != wantRunStatus ||
				!tc.applied && !strings.Contains(finished.Summary, "compile (FAILURE)") {
				t.Fatalf("failed run was not settled: %+v (%v)", finished, rerr)
			}
			saved, serr := loadReviewContinuation(finished, &task)
			if serr != nil {
				t.Fatalf("frozen sidecar must survive the failed teardown: %v", serr)
			}
			// The committed route slot stays intact: the exact correlation key
			// of the saved sidecar still matches the durable mailbox row.
			if held, herr := engine.Store.ReviewerCIRepairHandoff(ctx, task.ID, saved.ciHandoffKey()); herr != nil || !held {
				t.Fatalf("committed mailbox slot lost: %v (%v)", held, herr)
			}
			// The retained proof still verifies for the restart handoff.
			if committed, cerr := CommittedReviewerCIHandoff(ctx, engine.Store, task.ID, meta); cerr != nil || !committed {
				t.Fatalf("committed handoff proof lost: %v (%v)", committed, cerr)
			}
			if !tc.applied {
				// Engine.fail passes the actual post-apply task plus the
				// unconfirmed stdio close error through without a failure write.
				if failErr := engine.fail(ctx, routed, err); failErr != err {
					t.Fatalf("Engine.fail must return the actual deferred error: %v", failErr)
				}
				if _, aerr := engine.Store.OpenAttention(ctx, task.ID); !errors.Is(aerr, store.ErrNotFound) {
					t.Fatalf("Engine.fail wrote attention over the committed route: %v", aerr)
				}
			}
			// Stage 2: the restart settles the same committed fixture with a
			// definite fake close: teardown completes exactly once, ready is
			// signalled nil, and only then does the Running successor reach its
			// first Lead drain boundary, which hot-detaches.
			engine.Detached.Attach = func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
				return &fakeDetachable{events: make(chan SessionEvent), sessionID: "sess-1"}, nil
			}
			probe := resumeProbe{}
			err = engine.ResumeReviewer(ctx, routed, meta, probe.ready)
			if !errors.Is(err, ErrHotDetach) {
				t.Fatalf("restart settle: err = %v, want ErrHotDetach from the Lead drain boundary", err)
			}
			if probe.calls != 1 || probe.err != nil {
				t.Fatalf("ready called %d times with %v, want once with nil", probe.calls, probe.err)
			}
			if drainCalls != 1 {
				t.Fatalf("Lead drain boundaries = %d after the restart, want one after cleanup", drainCalls)
			}
			if worktrees.cleanups != 1 {
				t.Fatalf("scratch cleaned %d times, want once", worktrees.cleanups)
			}
			if _, lerr := loadReviewContinuation(finished, &task); !errors.Is(lerr, os.ErrNotExist) {
				t.Fatalf("settled sidecar should be removed: %v", lerr)
			}
			final, terr := engine.Store.Task(ctx, task.ID)
			if terr != nil || final.State != store.Running || final.ResumeState != "" ||
				final.CIRepairRounds != 1 {
				t.Fatalf("settled task changed: %+v (%v)", final, terr)
			}
		})
	}
}

// TestReviewerCIHandoffCommittedFinishFailureDefersCleanup proves the
// post-commit finish-failure trigger: a committed Reviewer CI handoff whose
// recovery-run finish fails before the teardown defers the cleanup with the
// wrapped sentinel instead of an ordinary review failure, and the restart
// then settles the committed fixture exactly once.
func TestReviewerCIHandoffCommittedFinishFailureDefersCleanup(t *testing.T) {
	engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
	ctx := t.Context()
	repo.MaxCIRepairRounds = 1
	engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return repo, nil }
	run := seedHotDetachedReview(t, engine, &task, repo, wsDir,
		&fakeDetachable{pid: 42, marker: "start-42"})
	task, err := engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(current *store.Task) error {
		current.ReviewReport = approveVerdictText()
		current.ReviewRounds, current.ReviewedBaseSHA = 1, reviewFrozenBase
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := loadReviewContinuation(run, &task)
	if err != nil {
		t.Fatal(err)
	}
	host := engine.GitHub.(*fakeReviewGitHub)
	host.pr.ChecksGreen = false
	host.pr.Checks = []merge.CheckEvidence{{Name: "compile", Conclusion: "FAILURE"}}
	writer, werr := runlog.Reopen(ctx, engine.Store, engine.LogRoot, run)
	if werr != nil {
		t.Fatal(werr)
	}
	// A closed writer makes the committed recovery-run finish fail.
	if cerr := writer.Close(); cerr != nil {
		t.Fatal(cerr)
	}
	verdict, perr := review.Parse(approveVerdictText())
	if perr != nil {
		t.Fatal(perr)
	}
	result := &reviewerTurnResult{Text: approveVerdictText(), SessionID: "sess-1"}
	session := &fakeDetachable{events: make(chan SessionEvent)}
	ws := Workspace{Dir: wsDir, BaseSHA: reviewFrozenBase, Branch: task.Branch}
	scratch := Workspace{Dir: binding.ScratchWorkspace, BaseSHA: reviewFrozenBase}
	err = engine.applyDetachedOutcome(ctx, &task, repo, &run, &binding, ws, scratch,
		&reviewerSession{DetachableSession: session}, writer, verdict, result, func() {})
	if err == nil || !errors.Is(err, store.ErrDeferredReviewerCleanup) ||
		!strings.Contains(err.Error(), "writer closed") {
		t.Fatalf("committed finish failure must defer the cleanup: %v", err)
	}
	routed, terr := engine.Store.Task(ctx, task.ID)
	if terr != nil || routed.State != store.Running || routed.ResumeState != "" ||
		routed.CIRepairRounds != 1 || routed.ReviewRounds != 1 || routed.ReconcileReason != "" {
		t.Fatalf("CI handoff was not committed durably: %+v (%v)", routed, terr)
	}
	if _, aerr := engine.Store.OpenAttention(ctx, task.ID); !errors.Is(aerr, store.ErrNotFound) {
		t.Fatalf("deferred cleanup must not open attention: %v", aerr)
	}
	if held, herr := engine.Store.ReviewerCIRepairHandoff(ctx, task.ID, binding.ciHandoffKey()); herr != nil || !held {
		t.Fatalf("committed mailbox slot lost: %v (%v)", held, herr)
	}
	if worktrees.cleanups != 0 || session.closes != 0 {
		t.Fatalf("teardown must stay untouched: cleanups=%d closes=%d",
			worktrees.cleanups, session.closes)
	}
	unfinished, rerr := engine.Store.Run(ctx, task.ID, run.ID)
	if rerr != nil || unfinished.FinishedAt != nil {
		t.Fatalf("failed finish must leave the run unfinished: %+v (%v)", unfinished, rerr)
	}
	if _, lerr := loadReviewContinuation(unfinished, &task); lerr != nil {
		t.Fatalf("frozen sidecar must survive the failed finish: %v", lerr)
	}
	// Stage 2: the restart settles the same committed fixture with a
	// definite fake close: teardown completes exactly once and only then
	// does the Running successor reach its first Lead drain boundary.
	engine.Detached.Attach = func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
		return &fakeDetachable{events: make(chan SessionEvent), sessionID: "sess-1"}, nil
	}
	drainCalls := 0
	engine.DrainMode = func(context.Context) (string, error) {
		drainCalls++
		if worktrees.cleanups != 1 {
			t.Fatalf("Lead started before Reviewer cleanup: %d cleanups", worktrees.cleanups)
		}
		return "", ErrHotDetach
	}
	meta := shim.Meta{ShimID: "s1", Role: roleReview, TaskID: task.ID, Kind: shim.KindDuplex,
		RunID: strconv.FormatInt(run.ID, 10), Dir: t.TempDir(), ChildPID: 42, ChildStartTime: "start-42"}
	probe := resumeProbe{}
	err = engine.ResumeReviewer(ctx, routed, meta, probe.ready)
	if !errors.Is(err, ErrHotDetach) {
		t.Fatalf("restart settle: err = %v, want ErrHotDetach from the Lead drain boundary", err)
	}
	if probe.calls != 1 || probe.err != nil {
		t.Fatalf("ready called %d times with %v, want once with nil", probe.calls, probe.err)
	}
	if drainCalls != 1 || worktrees.cleanups != 1 {
		t.Fatalf("restart settle boundaries: drains=%d cleanups=%d, want one each",
			drainCalls, worktrees.cleanups)
	}
	if _, lerr := loadReviewContinuation(unfinished, &task); !errors.Is(lerr, os.ErrNotExist) {
		t.Fatalf("settled sidecar should be removed: %v", lerr)
	}
	failed, rerr := engine.Store.Run(ctx, task.ID, run.ID)
	if rerr != nil || failed.Status != "failed" || failed.FinishedAt == nil ||
		!strings.Contains(failed.Summary, "compile (FAILURE)") {
		t.Fatalf("restart did not finish the recovery run: %+v (%v)", failed, rerr)
	}
	final, terr := engine.Store.Task(ctx, task.ID)
	if terr != nil || final.State != store.Running || final.ResumeState != "" ||
		final.CIRepairRounds != 1 {
		t.Fatalf("settled task changed: %+v (%v)", final, terr)
	}
}

func TestReviewerCIHandoffRuntimeSuccessReleasesHold(t *testing.T) {
	engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
	ctx := t.Context()
	repo.MaxCIRepairRounds = 1
	session := &fakeDetachable{pid: 42, marker: "start-42", sessionID: "sess-1"}
	run := seedHotDetachedReview(t, engine, &task, repo, wsDir, session)
	verdictText := approveVerdictText()
	task, err := engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(current *store.Task) error {
		current.ReviewReport = verdictText
		current.ReviewRounds, current.ReviewedBaseSHA = 1, reviewFrozenBase
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := loadReviewContinuation(run, &task)
	if err != nil {
		t.Fatal(err)
	}
	host := engine.GitHub.(*fakeReviewGitHub)
	host.pr.ChecksGreen = false
	host.pr.Checks = []merge.CheckEvidence{{Name: "compile", Conclusion: "FAILURE"}}
	writer, err := runlog.Reopen(ctx, engine.Store, engine.LogRoot, run)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	verdict, err := review.Parse(verdictText)
	if err != nil {
		t.Fatal(err)
	}
	ws := Workspace{Dir: wsDir, BaseSHA: reviewFrozenBase, Branch: task.Branch}
	scratch := Workspace{Dir: binding.ScratchWorkspace, BaseSHA: reviewFrozenBase}
	result := &reviewerTurnResult{Text: verdictText, SessionID: "sess-1"}
	if err := engine.applyDetachedOutcome(ctx, &task, repo, &run, &binding, ws, scratch,
		&reviewerSession{DetachableSession: session}, writer, verdict, result, func() {}); err != nil {
		t.Fatal(err)
	}
	if task.State != store.Running || task.CIRepairRounds != 1 || worktrees.cleanups != 1 {
		t.Fatalf("committed handoff did not complete: %+v, cleanups=%d", task, worktrees.cleanups)
	}
	if reason, held := engine.Store.TaskHold(task.ID); held {
		t.Fatalf("verified runtime cleanup left a hold: %s", reason)
	}
}

// seedReviewerQueueTask inserts one ordinary queued task so the dispatch has
// unrelated FIFO work besides the committed Reviewer CI handoff.
func seedReviewerQueueTask(t *testing.T, db *store.Store, repoKey string, number int,
	position time.Time) store.Task {
	t.Helper()
	ctx := t.Context()
	if _, err := db.GetOrStartCursor(ctx, repoKey, position); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repoKey, position, []store.Task{{
		IssueKey: fmt.Sprintf("%s#%d", repoKey, number), Repo: repoKey, IssueNumber: number,
		Title: "unrelated queued work", State: store.Queued, CreatedAt: position,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	// The dispatcher may claim the task between the insert and this read, so
	// match the seeded identity without a state filter.
	seeded, _, err := db.Tasks(ctx, store.Filter{Repo: repoKey})
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range seeded {
		if task.IssueNumber == number {
			return task
		}
	}
	t.Fatalf("queued task #%d was not seeded", number)
	return store.Task{}
}

func awaitReviewerCondition(t *testing.T, timeout time.Duration, what string, cond func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ok, err := cond()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func awaitExecutedTask(t *testing.T, executions <-chan store.Task, timeout time.Duration,
	issueNumber int) {
	t.Helper()
	select {
	case claimed := <-executions:
		if claimed.IssueNumber != issueNumber {
			t.Fatalf("task #%d admitted, want #%d", claimed.IssueNumber, issueNumber)
		}
	case <-time.After(timeout):
		t.Fatalf("task #%d was never admitted", issueNumber)
	}
}

// lockedBuffer collects the daemon log from the dispatch finalization
// goroutine without racing the test's reads.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// reviewRunWorktrees drives the ordinary Engine.Run review phase over the
// reviewer fixture: the candidate worktree, a static diff and a frozen
// baseline that never drifts.
type reviewRunWorktrees struct {
	*fakeReviewWorktrees
	wsDir  string
	branch string
}

func (f *reviewRunWorktrees) Prepare(context.Context, config.Repo, int) (Workspace, error) {
	return Workspace{Dir: f.wsDir, BaseSHA: reviewFrozenBase, Branch: f.branch}, nil
}

func (f *reviewRunWorktrees) Diff(context.Context, Workspace) (string, error) {
	return "fixture candidate diff", nil
}

func (f *reviewRunWorktrees) ContainsBase(context.Context, Workspace, string) (bool, error) {
	return true, nil
}

// reviewRunGitHub serves the candidate issue for the reviewer prompt.
type reviewRunGitHub struct {
	*fakeReviewGitHub
	issueKey    string
	issueNumber int
}

func (f *reviewRunGitHub) GetIssue(_ context.Context, repo config.Repo, key string) (discovery.Issue, error) {
	if key != f.issueKey {
		return discovery.Issue{}, fmt.Errorf("unexpected issue request %q", key)
	}
	return discovery.Issue{Repo: repo.Repo, Number: f.issueNumber, State: "open", Title: "fixture title", Body: "fixture body"}, nil
}

// gatedReviewerClose proves the CI handoff committed — Close only runs on the
// committed settle path — and blocks the teardown while the test races HITL
// replies and claims against the tracked execution. The released close fails
// with a multiline, credential-bearing synthetic cause so the deferred log
// must fold it into one bounded redacted line.
type gatedReviewerClose struct {
	*fakeDetachable
	entered  chan struct{}
	release  chan struct{}
	canceled <-chan struct{}
}

func (s *gatedReviewerClose) Close() error {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	select {
	case <-s.release:
		return fmt.Errorf("shim close refused: ghp_FIXTURESECRETTOKEN0123456789\nsecond close line")
	case <-s.canceled:
		return errors.New("fixture: close canceled")
	}
}

// TestDispatchOwnedRunsReviewerCIHandoffThroughEngineRun is the real SQLite
// DispatchOwned regression for a committed detached Reviewer CI handoff
// whose verified teardown failed: a parked reviewing task is claimed and run
// through runner Engine.Run, the live CI failure commits the correlated
// handoff (auto-repair Running successor, or the needs_input successor plus
// attention), and the gated close keeps the old execution blocked while a
// real HITL reply queues the correlated successor. The queued reply stays
// out of admission while the old execution is tracked, the deferred marker
// recorded from the wrapped shared sentinel persists for a reply queued
// after the result and frees the sole slot for the active successor, the
// row is preserved untouched with the redacted bounded cause and the restart
// recovery action logged, ordinary errors still reconcile through HITL, and
// the exact committed proof settles the same run once through ResumeReviewer
// before any Lead progression.
func TestDispatchOwnedRunsReviewerCIHandoffThroughEngineRun(t *testing.T) {
	for _, tc := range []struct {
		name      string
		repair    int    // repo.MaxCIRepairRounds: 1 leaves a Running successor, 0 a needs_input successor
		replyWhen string // "before" or "after": the real HITL reply relative to the deferred result
	}{
		{name: "active", repair: 1},
		{name: "queued-reply-before-result", repair: 0, replyWhen: "before"},
		{name: "queued-reply-after-result", repair: 0, replyWhen: "after"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
			ctx := t.Context()
			repo.MaxCIRepairRounds = tc.repair
			repo.MergePolicy = "auto-if-green"
			engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return repo, nil }
			engine.Worktrees = &reviewRunWorktrees{fakeReviewWorktrees: worktrees, wsDir: wsDir,
				branch: task.Branch}
			host := &reviewRunGitHub{fakeReviewGitHub: engine.GitHub.(*fakeReviewGitHub),
				issueKey: task.IssueKey, issueNumber: task.IssueNumber}
			engine.GitHub = host
			session := &gatedReviewerClose{
				fakeDetachable: &fakeDetachable{events: make(chan SessionEvent, 4), pid: 42,
					marker: "start-42", sessionID: "sess-1"},
				entered: make(chan struct{}, 1),
				release: make(chan struct{}),
			}
			// The first live prompt turns the initially green gates into the
			// CI failure that commits the handoff at the post-review gate.
			session.onSend = func() {
				host.pr.ChecksGreen = false
				host.pr.Checks = []merge.CheckEvidence{{Name: "compile", Conclusion: "FAILURE"}}
			}
			session.events <- SessionEvent{Kind: SessionTurnFinished, Text: approveVerdictText(),
				SessionID: "sess-1", Usage: Usage{In: 10, Out: 5}, SourceSeq: 8, SourceIndex: 2}
			engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession { return session }}
			// Park the reviewing task for the ordinary claim: the dispatch
			// admits it and Engine.Run drives the whole review phase.
			task, err := engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(current *store.Task) error {
				current.State, current.ResumeState = store.Queued, store.Reviewing
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}

			executions := make(chan store.Task, 8)
			runErrs := make(chan error, 1)
			wake := make(chan struct{}, 1)
			var logs lockedBuffer
			previousLog := log.Writer()
			log.SetOutput(&logs)
			dispatchCtx, stopDispatch := context.WithCancel(ctx)
			session.canceled = dispatchCtx.Done()
			dispatchDone := make(chan struct{})
			cleanup := func() {
				stopDispatch()
				<-dispatchDone
				log.SetOutput(previousLog)
			}
			t.Cleanup(cleanup)
			go func() {
				defer close(dispatchDone)
				scheduler.DispatchOwned(dispatchCtx, ctx, engine.Store, 1,
					func(context.Context) ([]store.RepoAdmission, error) {
						return []store.RepoAdmission{{Repo: repo.Repo}}, nil
					},
					func(runCtx context.Context, claimed store.Task) error {
						executions <- claimed
						if claimed.ID != task.ID {
							return errors.New("fixture: ordinary execution failure")
						}
						if claimed.State != store.Reviewing {
							return fmt.Errorf("fixture: unexpected successor admission in %s", claimed.State)
						}
						err := engine.Run(runCtx, claimed)
						select {
						case runErrs <- err:
						default:
						}
						return err
					},
					wake, nil)
			}()
			// The claim admits the parked review through Engine.Run. The
			// active successor holds the sole slot, so the unrelated task
			// waits here; the queued routes leave the slot free.
			var unrelated store.Task
			if tc.replyWhen == "" {
				unrelated = seedReviewerQueueTask(t, engine.Store, repo.Repo, 8, time.Now().Add(time.Second))
			}
			awaitExecutedTask(t, executions, 3*time.Second, 7)
			// Close only runs on the committed settle path, so entering it
			// proves the CI handoff is durable while the old execution is
			// still tracked and blocked.
			select {
			case <-session.entered:
			case err := <-runErrs:
				current, _, attention, readErr := engine.Store.TaskDetails(ctx, task.ID)
				t.Fatalf("review execution returned before the gated close: %v, state=%s, attention=%+v, state read error=%v",
					err, current.State, attention, readErr)
			case <-time.After(5 * time.Second):
				t.Fatalf("the committed teardown never reached the gated close:\n%s", logs.String())
			}
			run, rerr := engine.latestRun(ctx, task.ID, roleReview)
			if rerr != nil || run == nil {
				t.Fatalf("the detached reviewer run: %v (%v)", run, rerr)
			}
			meta := shim.Meta{ShimID: "s1", Role: roleReview, TaskID: task.ID, Kind: shim.KindDuplex,
				RunID: strconv.FormatInt(run.ID, 10), Dir: t.TempDir(),
				ChildPID: 42, ChildStartTime: "start-42"}
			committed, terr := engine.Store.Task(ctx, task.ID)
			if terr != nil {
				t.Fatal(terr)
			}
			if tc.repair == 1 {
				if committed.State != store.Running || committed.ResumeState != "" || committed.CIRepairRounds != 1 {
					t.Fatalf("the auto-repair successor was not committed durably: %+v", committed)
				}
				// The common hold is registered before the commit exposes the
				// route, and HITL steering stays accepted while it is held.
				if _, held := engine.Store.TaskHold(task.ID); !held {
					t.Fatal("the committed route must register the hold before the gated close")
				}
				if err := engine.Store.Change(ctx, func(tx *store.Tx) error {
					_, err := hitl.Apply(ctx, tx, task.ID, "steer", hitl.ChannelControlAPI, []byte(`{"text":"prefer the smaller diff"}`))
					return err
				}); err != nil {
					t.Fatalf("the accepted steer must stay accepted while the committed handoff is held: %v", err)
				}
				steered, serr := engine.Store.Task(ctx, task.ID)
				if serr != nil || len(steered.Steering) != 1 || steered.Steering[0] != "prefer the smaller diff" || steered.State != store.Running {
					t.Fatalf("the accepted steer was not durably appended: %+v (%v)", steered, serr)
				}
			} else {
				if committed.State != store.NeedsInput || committed.ResumeState != store.Running {
					t.Fatalf("the needs_input successor was not committed durably: %+v", committed)
				}
				if _, aerr := engine.Store.OpenAttention(ctx, task.ID); aerr != nil {
					t.Fatalf("the correlated attention is missing: %v", aerr)
				}
			}
			human := hitl.ControlAPI{Store: engine.Store}
			replyBody, _ := json.Marshal(map[string]string{"text": "please continue with the fix"})
			reply := func() {
				t.Helper()
				if err := engine.Store.Change(ctx, func(tx *store.Tx) error {
					_, err := hitl.Apply(ctx, tx, task.ID, "reply", human.Name(), replyBody)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			awaitDeferredLog := func() {
				t.Helper()
				awaitReviewerCondition(t, 5*time.Second, "the deferred finalization log", func() (bool, error) {
					for _, line := range strings.Split(logs.String(), "\n") {
						if !strings.Contains(line, "restart the daemon to settle the deferred teardown") {
							continue
						}
						if !strings.Contains(line, task.ID) ||
							!strings.Contains(line, store.ErrDeferredReviewerCleanup.Error()) ||
							!strings.Contains(line, "shim close refused") ||
							!strings.Contains(line, "[REDACTED]") ||
							strings.Contains(line, "ghp_FIXTURESECRETTOKEN0123456789") {
							t.Fatalf("the deferred log must carry the task, the actual redacted bounded cause: %q", line)
						}
						return true, nil
					}
					return false, nil
				})
			}
			if tc.replyWhen == "before" {
				// A real HITL reply queues the correlated successor while the
				// old execution is still blocked in its gated close.
				reply()
				current, cerr := engine.Store.Task(ctx, task.ID)
				if cerr != nil || current.State != store.Queued || current.ResumeState != store.Running ||
					current.ReplyText != "please continue with the fix" {
					t.Fatalf("the reply did not queue the correlated successor: %+v (%v)", current, cerr)
				}
				// A direct Claim — no caller exclusions at all — must also stay
				// fenced off the queued reply through the common hold.
				if direct, directClaimed, derr := engine.Store.Claim(ctx, 1, []string{repo.Repo}); derr != nil || directClaimed {
					t.Fatalf("direct Claim must not consume the queued reply while the old execution owns it: %+v claimed=%t %v", direct, directClaimed, derr)
				}
				unrelated = seedReviewerQueueTask(t, engine.Store, repo.Repo, 8, time.Now().Add(time.Second))
				// The successor row must stay queued while the unrelated FIFO
				// work is admitted: the tracked execution owns the reply.
				select {
				case wake <- struct{}{}:
				default:
				}
				awaitExecutedTask(t, executions, 3*time.Second, 8)
				current, cerr = engine.Store.Task(ctx, task.ID)
				if cerr != nil || current.State != store.Queued {
					t.Fatalf("the queued CI reply was consumed while tracked: %+v (%v)", current, cerr)
				}
			}
			// Freeze the row right before the failing close (post-reply for
			// the before variant) so the post-finalization comparison proves
			// the deferred outcome wrote nothing.
			frozen, ferr := engine.Store.Task(ctx, task.ID)
			if ferr != nil {
				t.Fatal(ferr)
			}
			close(session.release)
			// The first Engine.Run return belongs to the successor: its real
			// committed teardown failure flows to the scheduler unchanged.
			var deferredErr error
			select {
			case deferredErr = <-runErrs:
			case <-time.After(5 * time.Second):
				t.Fatal("Engine.Run did not return the deferred close error")
			}
			if !errors.Is(deferredErr, store.ErrDeferredReviewerCleanup) ||
				errors.Is(deferredErr, ErrHotDetach) ||
				!strings.Contains(deferredErr.Error(), "shim close refused") {
				t.Fatalf("Engine.Run must return the actual gated teardown failure: %v", deferredErr)
			}
			awaitDeferredLog()
			// The deferred outcome wrote no persistent state: the committed
			// row and its mailbox slot or reply evidence are preserved for
			// the restart settle path, revision included.
			routed, terr := engine.Store.Task(ctx, task.ID)
			if terr != nil || routed.Revision != frozen.Revision {
				t.Fatalf("the deferred successor row was mutated: %+v (%v, want revision %d)", routed, terr, frozen.Revision)
			}
			if tc.repair == 1 {
				if routed.State != store.Running || routed.ResumeState != "" ||
					routed.CIRepairRounds != 1 || routed.ReconcileReason != "" {
					t.Fatalf("the deferred successor row was mutated: %+v", routed)
				}
			} else if tc.replyWhen == "after" {
				if routed.State != store.NeedsInput || routed.ResumeState != store.Running {
					t.Fatalf("the deferred needs_input successor row was mutated: %+v", routed)
				}
			} else {
				if routed.State != store.Queued || routed.ResumeState != store.Running ||
					routed.ReplyText != "please continue with the fix" || routed.ReconcileReason != "" {
					t.Fatalf("the deferred queued successor row was mutated: %+v", routed)
				}
			}
			if tc.repair == 1 {
				if _, aerr := engine.Store.OpenAttention(ctx, task.ID); !errors.Is(aerr, store.ErrNotFound) {
					t.Fatalf("the deferred outcome must not open attention over the committed route: %v", aerr)
				}
			} else {
				// The pre-reply needs_input route keeps exactly its correlated
				// attention; no reconcile attention was added.
				attention, aerr := engine.Store.OpenAttention(ctx, task.ID)
				if aerr != nil || attention.Kind != store.NeedsInput || !attention.HasReviewerCIHandoff() {
					t.Fatalf("the deferred outcome changed the open attention: %+v (%v)", attention, aerr)
				}
			}
			if worktrees.cleanups != 0 {
				t.Fatalf("scratch cleaned %d times despite the failed close", worktrees.cleanups)
			}
			if tc.replyWhen == "after" {
				// A reply queued AFTER the result stays unadmitted: the local
				// deferred exclusion persists for the dispatch lifetime.
				reply()
				unrelated = seedReviewerQueueTask(t, engine.Store, repo.Repo, 8, time.Now().Add(time.Second))
				select {
				case wake <- struct{}{}:
				default:
				}
				awaitExecutedTask(t, executions, 3*time.Second, 8)
			} else if tc.replyWhen == "" {
				// The durable active successor must not strand the sole slot:
				// once the deferred marker is recorded, its committed Running
				// row no longer counts against the only slot.
				select {
				case wake <- struct{}{}:
				default:
				}
				awaitExecutedTask(t, executions, 3*time.Second, 8)
			}
			// The unrelated execution error still reconciles through the
			// scheduler's HITL path before the dispatch stops.
			awaitReviewerCondition(t, 5*time.Second, "the ordinary reconcile", func() (bool, error) {
				ordinary, oerr := engine.Store.Task(ctx, unrelated.ID)
				return oerr == nil && ordinary.State == store.Reconcile, nil
			})
			cleanup()
			select {
			case claimed := <-executions:
				t.Fatalf("unexpected extra admission: task #%d in %s", claimed.IssueNumber, claimed.State)
			default:
			}
			routed, err = engine.Store.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			// The exact committed proof selects the same run for the restart.
			if proved, cerr := CommittedReviewerCIHandoff(ctx, engine.Store, task.ID, meta); cerr != nil || !proved {
				t.Fatalf("committed handoff proof lost: %v (%v)", proved, cerr)
			}
			finished, ferr := engine.Store.Run(ctx, task.ID, run.ID)
			if ferr != nil || finished.Status != "failed" || finished.FinishedAt == nil ||
				!strings.Contains(finished.Summary, "compile (FAILURE)") {
				t.Fatalf("the reviewer run was not settled exactly once: %+v (%v)", finished, ferr)
			}
			settledRun := *run
			// The restart settles the same committed fixture with a definite
			// fake close: cleanup completes exactly once before any Lead
			// progression, and the active successor then runs through
			// Engine.Run up to its first Lead drain boundary while the queued
			// reply successor keeps waiting in the queue.
			engine.Detached.Attach = func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
				return &fakeDetachable{events: make(chan SessionEvent), sessionID: "sess-1"}, nil
			}
			drainCalls := 0
			engine.DrainMode = func(context.Context) (string, error) {
				drainCalls++
				if worktrees.cleanups != 1 {
					t.Fatalf("Lead started before Reviewer cleanup: %d cleanups", worktrees.cleanups)
				}
				return "", ErrHotDetach
			}
			restartProbe := resumeProbe{}
			settleErr := engine.ResumeReviewer(ctx, routed, meta, restartProbe.ready)
			if tc.repair == 1 {
				if !errors.Is(settleErr, ErrHotDetach) {
					t.Fatalf("restart settle: err = %v, want ErrHotDetach from the Lead drain boundary", settleErr)
				}
				if restartProbe.calls != 1 || restartProbe.err != nil {
					t.Fatalf("ready called %d times with %v, want once with nil", restartProbe.calls, restartProbe.err)
				}
				if drainCalls != 1 || worktrees.cleanups != 1 {
					t.Fatalf("restart settle boundaries: drains=%d cleanups=%d, want one each",
						drainCalls, worktrees.cleanups)
				}
				final, ferr := engine.Store.Task(ctx, task.ID)
				if ferr != nil || final.State != store.Running || final.CIRepairRounds != 1 {
					t.Fatalf("the settled successor changed: %+v (%v)", final, ferr)
				}
			} else {
				if settleErr != nil {
					t.Fatalf("restart settle: err = %v, want nil", settleErr)
				}
				if restartProbe.calls != 1 || restartProbe.err != nil {
					t.Fatalf("ready called %d times with %v, want once with nil", restartProbe.calls, restartProbe.err)
				}
				if drainCalls != 0 || worktrees.cleanups != 1 {
					t.Fatalf("restart settle boundaries: drains=%d cleanups=%d, want zero drains and one cleanup",
						drainCalls, worktrees.cleanups)
				}
				final, ferr := engine.Store.Task(ctx, task.ID)
				if ferr != nil || final.State != store.Queued || final.ResumeState != store.Running ||
					final.ReplyText != "please continue with the fix" {
					t.Fatalf("the settled queued successor changed: %+v (%v)", final, ferr)
				}
			}
			if _, lerr := loadReviewContinuation(settledRun, &task); !errors.Is(lerr, os.ErrNotExist) {
				t.Fatalf("settled sidecar should be removed: %v", lerr)
			}
		})
	}
}

// syntheticContinuation writes a committed sidecar for a synthetic run and
// returns both.
func syntheticContinuation(t *testing.T) (store.Run, string) {
	t.Helper()
	run := store.Run{LogPath: filepath.Join(t.TempDir(), "review.ndjson")}
	sidecar := continuationPath(run)
	if err := os.WriteFile(sidecar, []byte("binding fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	return run, sidecar
}

// interruptedReviewRemoval drives a real Git worktree to the on-disk
// boundary a daemon process interruption leaves behind: the review checkout
// registration is fully removed while its managed temp and the committed
// sidecar stay. It returns the fixture run and its sidecar path.
func interruptedReviewRemoval(t *testing.T, w *Worktrees, lead, scratch Workspace) (store.Run, string) {
	t.Helper()
	ctx := t.Context()
	if _, err := w.git(ctx, nil, lead.Dir, "worktree", "remove", "--force", scratch.Dir); err != nil {
		t.Fatal(err)
	}
	if _, err := w.git(ctx, nil, lead.Dir, "worktree", "prune"); err != nil {
		t.Fatal(err)
	}
	return syntheticContinuation(t)
}

// TestReviewerCIHandoffCleanupAfterInterruptedGitRemoval is the real-Git
// regression for a committed Reviewer CI handoff settle that finds its
// scratch already removed by an interrupted earlier pass: once the exact
// NUL-separated worktree listing proves no registration remains, the settle
// must finish the interrupted removal with the same validated managed temp
// cleanup as CleanupReview before deleting the continuation — leaving
// nothing behind for an uninterrupted cleanup either.
func TestReviewerCIHandoffCleanupAfterInterruptedGitRemoval(t *testing.T) {
	w := newManagedWorktrees(t)
	ctx := t.Context()
	lead := mustPrepare(t, w, 276)
	cli := CLI{StateDir: w.StateDir}
	control := prepareManagedReview(t, w, lead)
	controlPaths, _, err := cli.prepareManagedPaths(ctx, control.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.CleanupReview(ctx, lead, control); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(controlPaths.tempDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("uninterrupted cleanup did not remove temp: %v", err)
	}

	sibling := prepareManagedReview(t, w, lead)
	siblingPaths, _, err := cli.prepareManagedPaths(ctx, sibling.Dir)
	if err != nil {
		t.Fatal(err)
	}
	leadPaths, _, err := cli.prepareManagedPaths(ctx, lead.Dir)
	if err != nil {
		t.Fatal(err)
	}
	scratch := prepareManagedReview(t, w, lead)
	paths, _, err := cli.prepareManagedPaths(ctx, scratch.Dir)
	if err != nil {
		t.Fatal(err)
	}
	run, sidecar := interruptedReviewRemoval(t, w, lead, scratch)
	engine := Engine{Worktrees: w}
	if err := engine.cleanupReviewerCIHandoffFiles(ctx, lead, scratch, run); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(sidecar); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("continuation did not settle: %v", err)
	}
	if _, err := os.Lstat(paths.tempDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("handoff reported success and removed continuation, but review TMPDIR remains: stat error=%v", err)
	}
	for _, path := range []string{sibling.Dir, siblingPaths.tempDir, leadPaths.tempDir} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("interrupted cleanup affected %s: %v", path, err)
		}
	}
}

// TestReviewerCIHandoffCleanupRefusesStillRegisteredScratch proves a missing
// review scratch whose Git worktree registration survives an interrupted
// removal keeps the whole committed handoff frozen: the cleanup refuses with
// the registration evidence while the continuation and managed temp stay for
// the recovery pass.
func TestReviewerCIHandoffCleanupRefusesStillRegisteredScratch(t *testing.T) {
	w := newManagedWorktrees(t)
	ctx := t.Context()
	lead := mustPrepare(t, w, 15)
	scratch := prepareManagedReview(t, w, lead)
	paths, _, err := (CLI{StateDir: w.StateDir}).prepareManagedPaths(ctx, scratch.Dir)
	if err != nil {
		t.Fatal(err)
	}
	run, sidecar := syntheticContinuation(t)
	// Only the checkout directory is gone; the Git registration remains.
	if err := os.RemoveAll(scratch.Dir); err != nil {
		t.Fatal(err)
	}
	engine := Engine{Worktrees: w}
	err = engine.cleanupReviewerCIHandoffFiles(ctx, lead, scratch, run)
	if err == nil || !strings.Contains(err.Error(), "still has a Git worktree registration") {
		t.Fatalf("missing scratch with a live registration must be refused: %v", err)
	}
	if _, lerr := os.Lstat(sidecar); lerr != nil {
		t.Fatalf("refused cleanup must keep the continuation: %v", lerr)
	}
	if _, lerr := os.Lstat(paths.tempDir); lerr != nil {
		t.Fatalf("refused cleanup must keep the managed temp: %v", lerr)
	}
}

// TestReviewerCIHandoffCleanupSurfacesGitListingError proves a local Git
// listing failure while the scratch is missing surfaces the Git diagnostic
// evidence and keeps the frozen continuation and managed temp instead of
// guessing that the interrupted removal already finished.
func TestReviewerCIHandoffCleanupSurfacesGitListingError(t *testing.T) {
	w := newManagedWorktrees(t)
	ctx := t.Context()
	lead := mustPrepare(t, w, 16)
	scratch := prepareManagedReview(t, w, lead)
	paths, _, err := (CLI{StateDir: w.StateDir}).prepareManagedPaths(ctx, scratch.Dir)
	if err != nil {
		t.Fatal(err)
	}
	run, sidecar := syntheticContinuation(t)
	if err := os.RemoveAll(scratch.Dir); err != nil {
		t.Fatal(err)
	}
	// Break the task worktree so the exact-path listing cannot decide the
	// registration question at all.
	if err := os.Remove(filepath.Join(lead.Dir, ".git")); err != nil {
		t.Fatal(err)
	}
	engine := Engine{Worktrees: w}
	err = engine.cleanupReviewerCIHandoffFiles(ctx, lead, scratch, run)
	if err == nil || !strings.Contains(err.Error(), "worktree list") || !strings.Contains(err.Error(), "not a git repository") {
		t.Fatalf("Git listing failure must surface its diagnostic evidence: %v", err)
	}
	if _, lerr := os.Lstat(sidecar); lerr != nil {
		t.Fatalf("failed listing must keep the continuation: %v", lerr)
	}
	if _, lerr := os.Lstat(paths.tempDir); lerr != nil {
		t.Fatalf("failed listing must keep the managed temp: %v", lerr)
	}
}

// TestReviewerCIHandoffCleanupMissingScratchWithoutStateDir pins the
// unmanaged behavior: without a StateDir the Git registration check still
// runs and, once unregistered, only the continuation is removed.
func TestReviewerCIHandoffCleanupMissingScratchWithoutStateDir(t *testing.T) {
	w := newWorktrees(t, newOriginRepo(t))
	ctx := context.Background()
	lead := mustPrepare(t, w, 17)
	scratch, err := w.PrepareReview(ctx, lead, gitT(t, lead.Dir, "rev-parse", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(scratch.Dir); err != nil {
		t.Fatal(err)
	}
	if _, err := w.git(ctx, nil, lead.Dir, "worktree", "prune", "--expire=now"); err != nil {
		t.Fatal(err)
	}
	run, sidecar := syntheticContinuation(t)
	engine := Engine{Worktrees: w}
	if err := engine.cleanupReviewerCIHandoffFiles(ctx, lead, scratch, run); err != nil {
		t.Fatalf("no-StateDir missing-scratch cleanup: %v", err)
	}
	if _, lerr := os.Lstat(sidecar); !errors.Is(lerr, os.ErrNotExist) {
		t.Fatalf("continuation should be removed: %v", lerr)
	}
}

// TestReviewerCIHandoffCleanupSkipsManagedTempForInjectedWorktrees pins the
// injected Worktrees behavior: the missing-scratch branch must not call
// CleanupReview and only settles the continuation.
func TestReviewerCIHandoffCleanupSkipsManagedTempForInjectedWorktrees(t *testing.T) {
	engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
	ctx := t.Context()
	session := &fakeDetachable{pid: 42, marker: "start-42"}
	run := seedHotDetachedReview(t, engine, &task, repo, wsDir, session)
	binding, err := loadReviewContinuation(run, &task)
	if err != nil {
		t.Fatal(err)
	}
	scratch := Workspace{Dir: binding.ScratchWorkspace}
	if err := os.RemoveAll(scratch.Dir); err != nil {
		t.Fatal(err)
	}
	if err := engine.cleanupReviewerCIHandoffFiles(ctx, Workspace{Dir: wsDir}, scratch, run); err != nil {
		t.Fatalf("injected missing-scratch cleanup: %v", err)
	}
	if worktrees.cleanups != 0 {
		t.Fatalf("injected CleanupReview was called %d times", worktrees.cleanups)
	}
	if _, lerr := loadReviewContinuation(run, &task); !errors.Is(lerr, os.ErrNotExist) {
		t.Fatalf("continuation should be removed: %v", lerr)
	}
}

// newShortStateWorktrees is newManagedWorktrees with a short canonical
// state root. The bounded single-line hold reason carries the absolute
// managed temp target, and macOS canonical temp roots (/private/var/
// folders/... plus the test-name directory) alone overflow the summary
// budget and truncate the errno out of the cause. Production state roots
// are short (e.g. /var/lib/clickvibe), so emulate their length.
func newShortStateWorktrees(t *testing.T) *Worktrees {
	t.Helper()
	state, err := os.MkdirTemp("/tmp", "cv-review-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	state, err = filepath.EvalSymlinks(state)
	if err != nil {
		t.Fatal(err)
	}
	origin := newOriginRepo(t)
	return &Worktrees{
		StateDir: state, Root: filepath.Join(state, "worktrees"),
		resolveURL: func(config.Repo) string { return origin },
	}
}

// TestReviewerCIHandoffSettleTempFailureDefersThenRetries is the real-Git
// regression for a committed settle whose interrupted-removal temp cleanup
// fails deterministically: the deferred settle must retain the continuation
// and the obstruction while recording the redacted single-line hold reason,
// and the retry must finish the removal exactly once — releasing the hold
// and deleting the continuation only after the temp cleanup succeeds — while
// sibling review temps and the task TMPDIR survive.
func TestReviewerCIHandoffSettleTempFailureDefersThenRetries(t *testing.T) {
	w := newShortStateWorktrees(t)
	ctx := t.Context()
	lead := mustPrepare(t, w, 12)
	sibling := prepareManagedReview(t, w, lead)
	cli := CLI{StateDir: w.StateDir}
	siblingPaths, _, err := cli.prepareManagedPaths(ctx, sibling.Dir)
	if err != nil {
		t.Fatal(err)
	}
	scratch := prepareManagedReview(t, w, lead)
	paths, _, err := cli.prepareManagedPaths(ctx, scratch.Dir)
	if err != nil {
		t.Fatal(err)
	}
	leadPaths, _, err := cli.prepareManagedPaths(ctx, lead.Dir)
	if err != nil {
		t.Fatal(err)
	}
	run, sidecar := interruptedReviewRemoval(t, w, lead, scratch)
	// Populate the review TMPDIR, park it beside itself, and obstruct the
	// leaf with a plain file: symlink leaves are safely unlinked without
	// following, so a non-directory leaf is the deterministic filesystem
	// failure.
	if err := os.WriteFile(filepath.Join(paths.tempDir, "leftover"), []byte("leftover"), 0o600); err != nil {
		t.Fatal(err)
	}
	saved := paths.tempDir + ".saved"
	if err := os.Rename(paths.tempDir, saved); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.tempDir, []byte("obstruction"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The reviewer fixture provides the durable Store and task identity the
	// committed settle path reads and holds.
	engine, task, _, _, _ := newReviewerFixture(t)
	engine.Worktrees = w
	old := reviewerExecution{task: task, run: run}
	notifies := 0
	err = engine.settleReviewerCIHandoff(ctx, old, lead, scratch, nil, nil, func() { notifies++ })
	if !errors.Is(err, store.ErrDeferredReviewerCleanup) || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("deterministic temp failure must defer the cleanup with its cause: %v", err)
	}
	if notifies != 0 {
		t.Fatal("a failed cleanup must not notify or release the hold")
	}
	content, lerr := os.ReadFile(sidecar)
	if lerr != nil || string(content) != "binding fixture" {
		t.Fatalf("continuation contents must survive the failed temp cleanup: %q (%v)", content, lerr)
	}
	if info, lerr := os.Lstat(paths.tempDir); lerr != nil || !info.Mode().IsRegular() {
		t.Fatalf("the obstructing leaf must survive the failed cleanup: %v (%v)", info, lerr)
	}
	if _, lerr := os.Stat(saved); lerr != nil {
		t.Fatalf("the parked populated TMPDIR must survive the failed cleanup: %v", lerr)
	}
	reason, held := engine.Store.TaskHold(task.ID)
	if !held || !strings.Contains(reason, "not a directory") || strings.ContainsAny(reason, "\r\n") {
		t.Fatalf("committed settle must record the redacted single-line hold reason: %q held=%t", reason, held)
	}
	// The retry finishes the interrupted removal exactly once: restore the
	// populated TMPDIR so the removal proves real contents are removed.
	if err := os.Remove(paths.tempDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(saved, paths.tempDir); err != nil {
		t.Fatal(err)
	}
	if err := engine.settleReviewerCIHandoff(ctx, old, lead, scratch, nil, nil, func() { notifies++ }); err != nil {
		t.Fatalf("retry settle: %v", err)
	}
	if notifies != 1 {
		t.Fatalf("notify called %d times, want once after the successful cleanup", notifies)
	}
	if _, stillHeld := engine.Store.TaskHold(task.ID); stillHeld {
		t.Fatal("the verified cleanup must release the hold")
	}
	if _, lerr := os.Lstat(sidecar); !errors.Is(lerr, os.ErrNotExist) {
		t.Fatalf("continuation must be deleted only after the temp cleanup: %v", lerr)
	}
	if _, lerr := os.Lstat(paths.tempDir); !errors.Is(lerr, os.ErrNotExist) {
		t.Fatalf("retry did not remove the populated review TMPDIR: %v", lerr)
	}
	for _, path := range []string{sibling.Dir, siblingPaths.tempDir, leadPaths.tempDir} {
		if _, serr := os.Stat(path); serr != nil {
			t.Fatalf("retry affected %s: %v", path, serr)
		}
	}
}
