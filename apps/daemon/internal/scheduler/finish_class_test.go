package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// pauseFinalizationFixture drives finishTask the way the dispatch loop's
// tracked finalization does (a fresh claim, a non-nil exit, no reclaim) and
// returns the task row and its open attention afterwards.
func pauseFinalizationFixture(t *testing.T, cause error) (store.Task, store.Attention) {
	t.Helper()
	ctx := t.Context()
	db, adopted := claimFinalizationFixture(t)
	finishTask(ctx, db, adopted, cause, false, nil)
	current, err := db.Task(ctx, adopted.ID)
	if err != nil {
		t.Fatal(err)
	}
	attention, err := db.OpenAttention(ctx, adopted.ID)
	if err != nil {
		t.Fatalf("open attention after finalization: %v", err)
	}
	return current, attention
}

// parkedFinalizationFixture drives finishTask with one cause and returns the
// store, the pre-finalization claim and the parked row.
func parkedFinalizationFixture(t *testing.T, cause error, backoff func(int) time.Duration) (*store.Store, store.Task, store.Task) {
	t.Helper()
	ctx := t.Context()
	db, adopted := claimFinalizationFixture(t)
	finishTask(ctx, db, adopted, cause, false, backoff)
	current, err := db.Task(ctx, adopted.ID)
	if err != nil {
		t.Fatal(err)
	}
	return db, adopted, current
}

// pausedWithCause asserts the established reconcile pause shape: the task
// parked in Reconcile with the fixed prompt embedding its stage and cause.
func pausedWithCause(t *testing.T, current store.Task, cause string) {
	t.Helper()
	if current.State != store.Reconcile {
		t.Fatalf("state = %s, want %s", current.State, store.Reconcile)
	}
	if !strings.HasPrefix(current.ReconcileReason, "Execution paused during the ") ||
		!strings.Contains(current.ReconcileReason, " stage: "+cause) {
		t.Fatalf("pause prompt changed: %q", current.ReconcileReason)
	}
}

// assertParkedExternalWait pins the scheduler gate's parked shape: legacy
// queued state with the pinned phase, the ordinary resume action, the overlay
// and episode carrying the class, attempts and due instant, and no attention.
func assertParkedExternalWait(t *testing.T, current store.Task, class, reason, phase string, attempts int) {
	t.Helper()
	if current.State != store.Queued {
		t.Fatalf("state = %s, want queued", current.State)
	}
	if current.ResumeState != phase {
		t.Fatalf("pinned phase = %s, want %s", current.ResumeState, phase)
	}
	if current.ReconcileAction != reconcile.Resume {
		t.Fatalf("resume action = %q, want the ordinary resume", current.ReconcileAction)
	}
	wait := current.ExternalWait
	if wait == nil {
		t.Fatal("parked task lost the external_wait overlay")
	}
	if wait.Phase != phase || wait.Class != class || wait.Reason != reason || wait.Attempts != attempts {
		t.Fatalf("overlay = %+v, want %s/%s/%q attempts=%d", wait, phase, class, reason, attempts)
	}
	if current.WaitEpisode == nil || current.WaitEpisode.Class != class || current.WaitEpisode.Attempts != attempts {
		t.Fatalf("episode = %+v, want class %s attempts %d", current.WaitEpisode, class, attempts)
	}
	if current.WaitDue != wait.NextAttemptAt || wait.NextAttemptAt.IsZero() {
		t.Fatalf("due gate = %s, overlay next attempt = %s", current.WaitDue, wait.NextAttemptAt)
	}
}

// TestFinishTaskBindsFailureClassEvidence pins the scheduler finalization
// gate for the third failure class of issue #454: deterministic and
// unclassified causes keep the exact reconcile-pause shape, and causes that
// carry their own external failure class still store the class beside the
// unchanged prompt. Waitable and needs-human causes no longer reach this
// shape at all — TestFinishTaskParksClassedExternalFailures pins their park.
func TestFinishTaskBindsFailureClassEvidence(t *testing.T) {
	t.Run("bare deadline pauses exactly like before", func(t *testing.T) {
		current, attention := pauseFinalizationFixture(t, context.DeadlineExceeded)
		pausedWithCause(t, current, "context deadline exceeded")
		phase, cause, ok := audit.PauseEvidence(attention)
		if !ok || phase != store.Running || cause.String() != "interrupted: deadline exceeded" {
			t.Fatalf("PauseEvidence = %q %q ok=%v", phase, cause.String(), ok)
		}
		// A bare deadline carries no classification of its own: only evidence.
		// A deadline with typed waitable evidence parks instead — see the park
		// subtests below.
		if _, ok := audit.PauseFailureClass(attention); ok {
			t.Fatal("a bare deadline must not carry a failure class")
		}
	})

	t.Run("deterministic cause stores deterministic", func(t *testing.T) {
		current, attention := pauseFinalizationFixture(t,
			gitexec.WithFailureClass(errors.New("git: couldn't find remote ref"), gitexec.FailureDeterministic))
		pausedWithCause(t, current, "git: couldn't find remote ref")
		if class, ok := audit.PauseFailureClass(attention); !ok || class != gitexec.FailureDeterministic {
			t.Fatalf("PauseFailureClass = %q ok=%v, want deterministic", class, ok)
		}
	})

	t.Run("unclassified plain error stays metadata-only", func(t *testing.T) {
		current, attention := pauseFinalizationFixture(t, errors.New("fixture plain failure"))
		pausedWithCause(t, current, "fixture plain failure")
		if ref := attention.ExternalRefs[store.AttentionCauseRef]; ref != "" {
			t.Fatalf("unclassified exit bound pause evidence: %q", ref)
		}
		if _, ok := audit.PauseFailureClass(attention); ok {
			t.Fatal("unclassified exit must not carry a failure class")
		}
	})

	// A cause can hold several wrapped errors at once. The class must come
	// through that chain to the record, and a cancellation beside it must
	// neither hide the class nor be mistaken for evidence of its own.
	t.Run("class inside a joined chain reaches the record", func(t *testing.T) {
		cause := fmt.Errorf("push: %w: %w",
			gitexec.WithFailureClass(errors.New("couldn't find remote ref"), gitexec.FailureDeterministic), context.Canceled)
		current, attention := pauseFinalizationFixture(t, cause)
		pausedWithCause(t, current, cause.Error())
		if class, ok := audit.PauseFailureClass(attention); !ok || class != gitexec.FailureDeterministic {
			t.Fatalf("PauseFailureClass = %q ok=%v, want deterministic", class, ok)
		}
	})
}

// TestFinishTaskParksClassedExternalFailures pins the scheduler gate of the
// waitable external failure (issue #454): a waitable or needs-human cause
// that escapes the runner parks the task for the automatic admission instead
// of producing a reconcile_required todo, with no attention row and no
// budget consumption.
func TestFinishTaskParksClassedExternalFailures(t *testing.T) {
	t.Run("waitable cause parks waitable", func(t *testing.T) {
		db, before, parked := parkedFinalizationFixture(t,
			gitexec.WithFailureClass(errors.New("push: connection reset by peer"), gitexec.FailureWaitable),
			func(int) time.Duration { return time.Minute })
		assertParkedExternalWait(t, parked, store.WaitClassWaitable, "push: connection reset by peer",
			store.Running, 1)
		if parked.WaitDue.Before(time.Now().UTC()) {
			t.Fatalf("next attempt %s is already due", parked.WaitDue)
		}
		if _, err := db.OpenAttention(t.Context(), before.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("park produced an attention: %v", err)
		}
		if parked.ReviewRounds != before.ReviewRounds || parked.CIRepairRounds != before.CIRepairRounds ||
			parked.BaseDriftRounds != before.BaseDriftRounds {
			t.Fatalf("park consumed budget: %d/%d/%d -> %d/%d/%d",
				before.ReviewRounds, before.CIRepairRounds, before.BaseDriftRounds,
				parked.ReviewRounds, parked.CIRepairRounds, parked.BaseDriftRounds)
		}
	})

	t.Run("needs-human cause parks needs_human", func(t *testing.T) {
		_, _, parked := parkedFinalizationFixture(t,
			gitexec.WithFailureClass(errors.New("gh: HTTP 401: authentication required"), gitexec.FailureNeedsHuman),
			func(int) time.Duration { return time.Minute })
		assertParkedExternalWait(t, parked, store.WaitClassNeedsHuman, "gh: HTTP 401: authentication required",
			store.Running, 1)
	})

	t.Run("nil backoff applies the shared default schedule", func(t *testing.T) {
		_, _, parked := parkedFinalizationFixture(t,
			gitexec.WithFailureClass(errors.New("fetch: connection timed out"), gitexec.FailureWaitable), nil)
		assertParkedExternalWait(t, parked, store.WaitClassWaitable, "fetch: connection timed out",
			store.Running, 1)
		if wait := parked.ExternalWait; time.Until(wait.NextAttemptAt) < 50*time.Second {
			t.Fatalf("first default wait = %s, want the one-minute default", time.Until(wait.NextAttemptAt))
		}
	})
}

// TestFinishTaskWaitReclaimCapacityReclaim drives the full failure → wait →
// reclaim cycle the way dispatch does, and proves the parked wait releases
// its concurrency slot: while one task waits, another task claims and runs,
// and cancellation through the HITL lifecycle stays available.
func TestFinishTaskWaitReclaimCapacityReclaim(t *testing.T) {
	ctx := t.Context()
	db, first := claimFinalizationFixture(t)
	// A second queued task shares the single capacity slot.
	now := time.Now()
	if err := db.CommitDiscovery(ctx, first.Repo, now, []store.Task{{
		Repo: first.Repo, IssueKey: first.Repo + "#2", IssueNumber: 2, State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}

	var attempts int
	backoff := func(n int) time.Duration {
		attempts = n
		// A minute-long interval for every attempt keeps the parked wait
		// deterministically not yet due across the fixture reads below: a
		// short real interval let a shard-load stall past the due instant
		// admit this task into the unrelated claim's slot.
		return time.Minute
	}
	finishTask(ctx, db, first,
		gitexec.WithFailureClass(errors.New("ls-remote: could not resolve host"), gitexec.FailureWaitable),
		false, backoff)
	if attempts != 1 {
		t.Fatalf("first park scheduled attempt %d", attempts)
	}
	parked, err := db.Task(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertParkedExternalWait(t, parked, store.WaitClassWaitable, "ls-remote: could not resolve host",
		store.Running, 1)

	// The parked task holds no slot: the queued second task claims now.
	other, ok, err := db.Claim(ctx, 1, []string{first.Repo})
	if err != nil || !ok || other.IssueNumber != 2 {
		t.Fatalf("parked wait blocked the unrelated claim: %t %+v %v", ok, other, err)
	}

	// The parked task is not claimable even with free capacity: the due
	// gate, not slot exhaustion, is what holds it back.
	if due, ok, err := db.Claim(ctx, 2, []string{first.Repo}); err != nil || ok {
		t.Fatalf("not-yet-due wait claimed with free capacity: %+v %t %v", due, ok, err)
	}

	// After the due instant the same task returns through admission into the
	// pinned phase, the overlay consumed, the episode kept. The due instant
	// is advanced with the product's retry-now primitive instead of a
	// wall-clock sleep, so the admission is deterministic under load; the
	// gate and the consumption it performs are the same ones a naturally
	// due wait passes. The unrelated claim still holds its slot, so the
	// capacity covers both.
	if _, err := db.RetryExternalWait(ctx, first.ID, time.Now().UTC()); err != nil {
		t.Fatalf("advance the parked wait to due: %v", err)
	}
	reclaimed, ok, err := db.Claim(ctx, 2, []string{first.Repo})
	if err != nil || !ok {
		t.Fatalf("due wait not claimable: %t %v", ok, err)
	}
	if reclaimed.ID != first.ID || reclaimed.State != store.Running || reclaimed.ResumeState != "" {
		t.Fatalf("reclaim = %s/%s resume=%q", reclaimed.ID, reclaimed.State, reclaimed.ResumeState)
	}
	if reclaimed.ExternalWait != nil || reclaimed.WaitDue != (time.Time{}) {
		t.Fatalf("reclaim kept the wait overlay: %+v", reclaimed.ExternalWait)
	}
	if reclaimed.WaitEpisode == nil || reclaimed.WaitEpisode.Attempts != 1 {
		t.Fatalf("episode did not survive admission: %+v", reclaimed.WaitEpisode)
	}

	// The second failure parks again on attempt two with the same interval,
	// continuing one and the same episode.
	finishTask(ctx, db, reclaimed,
		gitexec.WithFailureClass(errors.New("ls-remote: could not resolve host"), gitexec.FailureWaitable),
		true, backoff)
	if attempts != 2 {
		t.Fatalf("second park scheduled attempt %d", attempts)
	}
	reparked, err := db.Task(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertParkedExternalWait(t, reparked, store.WaitClassWaitable, "ls-remote: could not resolve host",
		store.Running, 2)
	if !reparked.WaitEpisode.FirstFailedAt.Equal(parked.WaitEpisode.FirstFailedAt) {
		t.Fatalf("episode restarted: %s -> %s", parked.WaitEpisode.FirstFailedAt, reparked.WaitEpisode.FirstFailedAt)
	}

	// Cancellation through the HITL lifecycle stays available for a parked
	// task: the Control API cancel applies without any attention plumbing.
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(ctx, tx, first.ID, "cancel", "control_api", []byte("{}"))
		return err
	}); err != nil {
		t.Fatalf("cancel parked wait: %v", err)
	}
	cancelled, err := db.Task(ctx, first.ID)
	if err != nil || cancelled.State != store.Cancelled {
		t.Fatalf("cancelled state = %s, %v", cancelled.State, err)
	}
	if cancelled.ExternalWait != nil || cancelled.WaitEpisode != nil {
		t.Fatalf("cancellation leaked wait bookkeeping: %+v", cancelled.ExternalWait)
	}
}

// TestFinishTaskRetryExternalWaitAdvancesDue pins the retry-now primitive on
// the scheduler's parked shape: only a parked task is eligible and the due
// instant moves to now without touching the state or pinned phase.
func TestFinishTaskRetryExternalWaitAdvancesDue(t *testing.T) {
	ctx := t.Context()
	db, _, parked := parkedFinalizationFixture(t,
		gitexec.WithFailureClass(errors.New("push: connection reset by peer"), gitexec.FailureWaitable),
		func(int) time.Duration { return time.Hour })
	retried, err := db.RetryExternalWait(ctx, parked.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("retry external wait: %v", err)
	}
	if retried.State != store.Queued || retried.ResumeState != parked.ResumeState {
		t.Fatalf("retry moved the task: %s/%s", retried.State, retried.ResumeState)
	}
	if time.Until(retried.WaitDue) > time.Second {
		t.Fatalf("retry did not advance the due instant: %s", retried.WaitDue)
	}
	// Admission consumes the wait; retrying a task that is no longer waiting
	// conflicts.
	admitted, ok, err := db.Claim(ctx, 1, []string{parked.Repo})
	if err != nil || !ok {
		t.Fatalf("retry-now task not claimable: %t %v", ok, err)
	}
	if _, err := db.RetryExternalWait(ctx, admitted.ID, time.Now().UTC()); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("retry on a non-waiting task = %v, want conflict", err)
	}
}

// TestFinishTaskReclaimRequeueWithoutPark pins the clean reclaim: a reclaim
// without error requeues and never parks.
func TestFinishTaskReclaimRequeueWithoutPark(t *testing.T) {
	ctx := t.Context()
	db, adopted := claimFinalizationFixture(t)
	finishTask(ctx, db, adopted, nil, true, nil)
	current, err := db.Task(ctx, adopted.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != store.Queued || current.ResumeState != store.Running {
		t.Fatalf("reclaim requeue = %s/%s", current.State, current.ResumeState)
	}
	if current.ExternalWait != nil || current.WaitEpisode != nil {
		t.Fatalf("clean reclaim parked: %+v", current.ExternalWait)
	}
}
