package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// failFixture drives Engine.fail with one cause through the seeded reviewing
// task and returns the paused task row and its open attention. Only
// deterministic and unclassified causes reach this shape; classed external
// failures park through parkFixture instead.
func failFixture(t *testing.T, cause error) (store.Task, store.Attention) {
	t.Helper()
	engine, task, _, _, _ := newReviewerFixture(t)
	if err := engine.fail(t.Context(), task, cause); err != nil {
		t.Fatal(err)
	}
	current, err := engine.Store.Task(t.Context(), task.ID)
	if err != nil || current.State != store.Reconcile || current.ResumeState != store.Reviewing {
		t.Fatalf("reconcile state = %s resume=%s err=%v", current.State, current.ResumeState, err)
	}
	attention, err := engine.Store.OpenAttention(t.Context(), task.ID)
	if err != nil || attention.Kind != store.AttentionReconcile {
		t.Fatalf("attention = %+v, %v", attention, err)
	}
	return current, attention
}

// parkFixture drives Engine.fail with one cause through the seeded reviewing
// task and returns the engine, the parked task row and the pre-failure
// snapshot. The engine carries a fixed one-minute backoff so assertions on the
// next attempt stay exact; per-attempt derivations beyond the first attempt
// build on the returned engine and row.
func parkFixture(t *testing.T, cause error) (*Engine, store.Task, store.Task) {
	t.Helper()
	engine, task, _, _, _ := newReviewerFixture(t)
	engine.ExternalBackoff = func(int) time.Duration { return time.Minute }
	before := task
	if err := engine.fail(t.Context(), task, cause); err != nil {
		t.Fatal(err)
	}
	parked, err := engine.Store.Task(t.Context(), before.ID)
	if err != nil {
		t.Fatal(err)
	}
	return engine, before, parked
}

func waitableCause(detail string) error {
	return gitexec.WithFailureClass(errors.New(detail), gitexec.FailureWaitable)
}

func needsHumanCause(detail string) error {
	return gitexec.WithFailureClass(errors.New(detail), gitexec.FailureNeedsHuman)
}

// assertExternalWaitPark pins the durable parked shape of one external
// failure: legacy queued state with the pinned phase, the ordinary resume
// action, the overlay and episode carrying the class and bounded reason, the
// due gate set, and no human attention of any kind.
func assertExternalWaitPark(t *testing.T, parked store.Task, class, reason, phase string, attempts int) {
	t.Helper()
	if parked.State != store.Queued {
		t.Fatalf("state = %s, want queued", parked.State)
	}
	if parked.ResumeState != phase {
		t.Fatalf("pinned phase = %s, want %s", parked.ResumeState, phase)
	}
	if parked.ReconcileAction != reconcile.Resume {
		t.Fatalf("resume action = %q, want the ordinary resume", parked.ReconcileAction)
	}
	wait := parked.ExternalWait
	if wait == nil {
		t.Fatal("parked task lost the external_wait overlay")
	}
	if wait.Phase != phase || wait.Class != class || wait.Reason != reason || wait.Attempts != attempts {
		t.Fatalf("overlay = %+v, want %s/%s/%q attempts=%d", wait, phase, class, reason, attempts)
	}
	episode := parked.WaitEpisode
	if episode == nil || episode.Class != class || episode.Attempts != attempts {
		t.Fatalf("episode = %+v, want class %s attempts %d", episode, class, attempts)
	}
	if !episode.FirstFailedAt.Equal(wait.FirstFailedAt) || !parked.WaitDue.Equal(wait.NextAttemptAt) {
		t.Fatalf("episode/overlay clocks disagree: %+v vs %+v due %s", episode, wait, parked.WaitDue)
	}
	if wait.NextAttemptAt.IsZero() {
		t.Fatal("next attempt instant missing")
	}
}

// TestEngineFailParksClassedExternalFailures pins the runner gate of the
// waitable external failure (issue #454): a waitable or needs-human cause
// parks the task into the queued state with the overlay, the episode and the
// pinned phase, releases the human attention machinery entirely, keeps every
// budget counter and the Lead session untouched, and preserves the pending
// effect and any recorded explicit consent marker (which never rides the
// automatic admission). Deterministic and unclassified causes keep the
// reconcile pause with their class evidence.
func TestEngineFailParksClassedExternalFailures(t *testing.T) {
	t.Run("waitable cause parks without human attention", func(t *testing.T) {
		engine, before, parked := parkFixture(t, waitableCause("push: connection reset by peer"))
		assertExternalWaitPark(t, parked, store.WaitClassWaitable, "push: connection reset by peer",
			store.Reviewing, 1)
		if parked.WaitDue.Before(time.Now().UTC()) {
			t.Fatalf("next attempt %s is already due", parked.WaitDue)
		}
		if _, err := engine.Store.OpenAttention(t.Context(), parked.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("waitable park produced an attention: %v", err)
		}
		// No budget, no session churn: the wait must be free for the task.
		if parked.ReviewRounds != before.ReviewRounds || parked.CIRepairRounds != before.CIRepairRounds ||
			parked.BaseDriftRounds != before.BaseDriftRounds || parked.ConsecutiveDesignTrips != before.ConsecutiveDesignTrips {
			t.Fatalf("park consumed budget: rounds %d/%d drift %d trips %d -> %d/%d drift %d trips %d",
				before.ReviewRounds, before.CIRepairRounds, before.BaseDriftRounds, before.ConsecutiveDesignTrips,
				parked.ReviewRounds, parked.CIRepairRounds, parked.BaseDriftRounds, parked.ConsecutiveDesignTrips)
		}
		if parked.LeadSessionID != before.LeadSessionID {
			t.Fatalf("lead session changed: %q -> %q", before.LeadSessionID, parked.LeadSessionID)
		}
	})

	t.Run("needs-human cause parks and joins its repair group", func(t *testing.T) {
		engine, _, parked := parkFixture(t, needsHumanCause("remote: HTTP 401: authentication required"))
		assertExternalWaitPark(t, parked, store.WaitClassNeedsHuman, "remote: HTTP 401: authentication required",
			store.Reviewing, 1)
		if _, err := engine.Store.OpenAttention(t.Context(), parked.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("parked task produced an attention: %v", err)
		}
		// The cause group's creation event is durable for the notification
		// consumers; the group key derives from the repair category only.
		events, _, _, err := engine.Store.Events(t.Context(), 0)
		if err != nil {
			t.Fatal(err)
		}
		joined := false
		for _, event := range events {
			// Cause-group events are group-scoped: the payload carries the
			// member list, the event row carries no task binding.
			if event.Type == store.EventWaitNeedsHuman && strings.Contains(string(event.Payload), parked.ID) {
				joined = true
			}
		}
		if !joined {
			t.Fatalf("needs-human park produced no %s event", store.EventWaitNeedsHuman)
		}
	})

	t.Run("pending effect and explicit consent survive, consent never rides the wait", func(t *testing.T) {
		engine, task, _, _, _ := newReviewerFixture(t)
		engine.ExternalBackoff = func(int) time.Duration { return time.Minute }
		// Record an uncertain merge write with a confirmed recovery marker the
		// way a paused task would carry it; the park must keep the journal and
		// downgrade the action to the ordinary resume.
		const head = "0123456789abcdef0123456789abcdef01234567"
		if _, err := engine.Store.UpdateTask(t.Context(), task.ID, task.State, func(t *store.Task) error {
			t.PendingEffect = "merge:" + head
			t.ReconcileAction = "verify_merge:" + head
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		fresh, err := engine.Store.Task(t.Context(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		task = fresh
		if err := engine.fail(t.Context(), task, waitableCause("fetch: connection timed out")); err != nil {
			t.Fatal(err)
		}
		parked, err := engine.Store.Task(t.Context(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		assertExternalWaitPark(t, parked, store.WaitClassWaitable, "fetch: connection timed out",
			store.Merging, 1)
		if parked.PendingEffect != "merge:"+head {
			t.Fatalf("pending effect journal lost: %q", parked.PendingEffect)
		}
	})

	t.Run("deterministic cause still reconciles with its class evidence", func(t *testing.T) {
		current, attention := failFixture(t,
			gitexec.WithFailureClass(errors.New("fixture couldn't find remote ref"), gitexec.FailureDeterministic))
		if !strings.Contains(current.ReconcileReason, "fixture couldn't find remote ref") {
			t.Fatalf("pause prompt lost the cause: %q", current.ReconcileReason)
		}
		if class, ok := audit.PauseFailureClass(attention); !ok || class != gitexec.FailureDeterministic {
			t.Fatalf("PauseFailureClass = %q ok=%v, want deterministic", class, ok)
		}
		if current.ExternalWait != nil || current.WaitEpisode != nil {
			t.Fatalf("deterministic pause leaked wait bookkeeping: %+v", current.ExternalWait)
		}
	})

	t.Run("unclassified plain cause stores no class", func(t *testing.T) {
		current, attention := failFixture(t, errors.New("fixture plain failure"))
		if !strings.Contains(current.ReconcileReason, "fixture plain failure") {
			t.Fatalf("pause prompt lost the cause: %q", current.ReconcileReason)
		}
		phase, cause, ok := audit.PauseEvidence(attention)
		if !ok || phase != store.Reviewing || cause.String() != "[withheld: stored failure detail]" {
			t.Fatalf("PauseEvidence = %q %q ok=%v", phase, cause.String(), ok)
		}
		if _, ok := audit.PauseFailureClass(attention); ok {
			t.Fatal("an unclassified cause must not carry a failure class")
		}
		if current.ExternalWait != nil {
			t.Fatalf("unclassified cause parked: %+v", current.ExternalWait)
		}
	})

	t.Run("a cancellation-shaped cause never parks", func(t *testing.T) {
		engine, task, _, _, _ := newReviewerFixture(t)
		// With a live context, a cancellation-shaped cause keeps its existing
		// handling; what must never happen is an external wait.
		if err := engine.fail(t.Context(), task, context.Canceled); err != nil {
			t.Fatal(err)
		}
		current, err := engine.Store.Task(t.Context(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.ExternalWait != nil || current.WaitEpisode != nil || current.WaitDue != (time.Time{}) {
			t.Fatalf("cancellation parked the task: overlay=%+v episode=%+v due=%s",
				current.ExternalWait, current.WaitEpisode, current.WaitDue)
		}
	})
}

// TestEngineFailWaitReclaimEscalation drives the full failure → wait →
// reclaim cycle through the real admission path: the first park waits one
// configured interval, the due claim restores the interrupted phase and keeps
// the episode, and the next failure escalates to the second interval on
// attempt two without consuming any budget.
//
// The timing is stable by construction: the configured intervals are hours
// long, so no scheduling delay can cross the first due gate and early
// admission is provably refused; the due instant then moves with the
// production retry-now primitive carrying an explicit past instant instead of
// a real-time sleep. Both persisted backoff intervals are asserted against
// their own failure instants.
func TestEngineFailWaitReclaimEscalation(t *testing.T) {
	ctx := t.Context()
	engine, task, _, _, _ := newReviewerFixture(t)
	// Long and distinguishable: attempt one waits an hour, attempt two two
	// hours, so each persisted interval identifies its attempt exactly.
	engine.ExternalBackoff = func(attempt int) time.Duration {
		if attempt == 1 {
			return time.Hour
		}
		return 2 * time.Hour
	}
	beforeFail := time.Now().UTC()
	if err := engine.fail(ctx, task, waitableCause("ls-remote: connection timed out")); err != nil {
		t.Fatal(err)
	}
	afterFail := time.Now().UTC()
	parked, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertExternalWaitPark(t, parked, store.WaitClassWaitable, "ls-remote: connection timed out",
		store.Reviewing, 1)
	// Persisted backoff interval one: the due instant sits exactly the
	// attempt-one interval past the failure instant the park recorded.
	if got := parked.WaitDue.Sub(parked.WaitEpisode.FirstFailedAt); got != time.Hour {
		t.Fatalf("attempt-one backoff interval = %s, want 1h", got)
	}
	if parked.WaitDue.Before(beforeFail.Add(time.Hour)) || parked.WaitDue.After(afterFail.Add(time.Hour)) {
		t.Fatalf("attempt-one due %s outside the failure window [%s+1h, %s+1h]",
			parked.WaitDue, beforeFail, afterFail)
	}

	// Before the due instant the parked task holds no claim: it is queued and
	// out of every slot count, so admission has nothing to hand out. The gate
	// sits an hour out, so no scheduling delay can cross it here.
	if _, ok, err := engine.Store.Claim(ctx, 1, []string{parked.Repo}); err != nil || ok {
		t.Fatalf("not-yet-due wait claimed: %t %v", ok, err)
	}
	// The due gate then moves with the production retry-now primitive, given
	// an explicit instant in the past to stand in for the elapsed wait — no
	// real-time sleep, no race with the load on the machine.
	due := time.Now().UTC().Add(-time.Minute)
	retried, err := engine.Store.RetryExternalWait(ctx, parked.ID, due)
	if err != nil {
		t.Fatal(err)
	}
	if !retried.WaitDue.Equal(due) {
		t.Fatalf("retry-now due = %s, want the explicit instant %s", retried.WaitDue, due)
	}
	// After the due instant the claim restores the interrupted phase like any
	// parked reclaim, clears the overlay and keeps the episode.
	claimed, ok, err := engine.Store.Claim(ctx, 1, []string{parked.Repo})
	if err != nil || !ok {
		t.Fatalf("due wait not claimable: %t %v", ok, err)
	}
	if claimed.State != store.Reviewing || claimed.ResumeState != "" ||
		claimed.ExternalWait != nil || claimed.WaitDue != (time.Time{}) {
		t.Fatalf("reclaimed task = %s resume=%q overlay=%+v", claimed.State, claimed.ResumeState, claimed.ExternalWait)
	}
	if claimed.WaitEpisode == nil || claimed.WaitEpisode.Attempts != 1 {
		t.Fatalf("episode did not survive admission: %+v", claimed.WaitEpisode)
	}
	if claimed.ReviewRounds != task.ReviewRounds || claimed.CIRepairRounds != task.CIRepairRounds {
		t.Fatalf("reclaim consumed budget: %d/%d -> %d/%d",
			task.ReviewRounds, task.CIRepairRounds, claimed.ReviewRounds, claimed.CIRepairRounds)
	}

	// The same external failure on the next attempt parks again: attempt two,
	// second interval, one and the same episode.
	beforeSecondFail := time.Now().UTC()
	if err := engine.fail(ctx, claimed, waitableCause("ls-remote: connection timed out")); err != nil {
		t.Fatal(err)
	}
	afterSecondFail := time.Now().UTC()
	reparked, err := engine.Store.Task(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertExternalWaitPark(t, reparked, store.WaitClassWaitable, "ls-remote: connection timed out",
		store.Reviewing, 2)
	if reparked.WaitEpisode.FirstFailedAt != parked.WaitEpisode.FirstFailedAt {
		t.Fatalf("episode restarted on the second failure: %s -> %s",
			parked.WaitEpisode.FirstFailedAt, reparked.WaitEpisode.FirstFailedAt)
	}
	// Persisted backoff interval two: the escalated due sits exactly the
	// attempt-two interval past the second failure, never past the first.
	if reparked.WaitDue.Before(beforeSecondFail.Add(2*time.Hour)) ||
		reparked.WaitDue.After(afterSecondFail.Add(2*time.Hour)) {
		t.Fatalf("attempt-two due %s outside the second failure window [%s+2h, %s+2h]",
			reparked.WaitDue, beforeSecondFail, afterSecondFail)
	}
}

// TestEngineClearWaitEpisodeOnProgress pins the successful progress reset: a
// completed phase clears the episode, so a later external failure starts a
// fresh episode at the first interval with a fresh notice clock instead of
// escalating the old one.
func TestEngineClearWaitEpisodeOnProgress(t *testing.T) {
	ctx := t.Context()
	engine, task, _, _, _ := newReviewerFixture(t)
	engine.ExternalBackoff = func(int) time.Duration { return time.Millisecond }
	if err := engine.fail(ctx, task, waitableCause("fetch: early eof")); err != nil {
		t.Fatal(err)
	}
	parked, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if parked.WaitEpisode == nil {
		t.Fatal("fixture parked without an episode")
	}
	// The due admission restores the active phase; the completed review phase
	// then proves progress and clears the episode.
	time.Sleep(2 * time.Millisecond)
	claimed, ok, err := engine.Store.Claim(ctx, 1, []string{parked.Repo})
	if err != nil || !ok {
		t.Fatalf("due wait not claimable: %t %v", ok, err)
	}
	engine.clearWaitEpisode(ctx, &claimed)
	if claimed.WaitEpisode != nil {
		t.Fatalf("progress left the episode behind: %+v", claimed.WaitEpisode)
	}
	// A stale snapshot is a guarded no-op, not a failure.
	stale := claimed
	stale.WaitEpisode = &store.WaitEpisode{Attempts: 3}
	engine.clearWaitEpisode(ctx, &stale)

	// The next failure starts fresh at attempt one.
	if err := engine.fail(ctx, claimed, waitableCause("fetch: early eof")); err != nil {
		t.Fatal(err)
	}
	reparked, err := engine.Store.Task(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertExternalWaitPark(t, reparked, store.WaitClassWaitable, "fetch: early eof", store.Reviewing, 1)
}
