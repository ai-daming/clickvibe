package runner

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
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
			if err == nil || !errors.Is(err, errDeferredReviewerCleanup) ||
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
	if err == nil || !errors.Is(err, errDeferredReviewerCleanup) ||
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
