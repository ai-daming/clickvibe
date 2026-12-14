package hitl

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// parkedWaitFixture claims a queued task and parks it on one external
// failure, returning the parked snapshot and the park's instants.
func parkedWaitFixture(t *testing.T, class string) (context.Context, *store.Store, store.Task, time.Time) {
	t.Helper()
	ctx, db, task := fixture(t, store.Queued)
	claimed, ok, err := db.Claim(ctx, 1, []string{testRepo})
	if err != nil || !ok || claimed.ID != task.ID {
		t.Fatalf("claim: %t (%v)", ok, err)
	}
	failedAt := time.Now().UTC().Add(-time.Hour)
	parked, err := db.ParkExternalWait(ctx, claimed, store.ExternalWaitPark{
		Class: class, CauseKey: "push timed out",
		Reason:   "push to remote timed out after 90s",
		FailedAt: failedAt, NextAttempt: failedAt.Add(5 * time.Minute),
		ResumePhase: store.Running, ResumeAction: reconcile.Resume,
	})
	if err != nil {
		t.Fatalf("park: %v", err)
	}
	return ctx, db, parked, failedAt
}

func applyAction(t *testing.T, ctx context.Context, db *store.Store, id, action, channel string, raw []byte) (store.Task, error) {
	t.Helper()
	var task store.Task
	err := db.Change(ctx, func(tx *store.Tx) error {
		var err error
		task, err = Apply(ctx, tx, id, action, channel, raw)
		return err
	})
	return task, err
}

// seedIssueTask seeds one fresh issue into the store so tests that need
// several distinct task rows in one database avoid the fixture's fixed key.
func seedIssueTask(t *testing.T, ctx context.Context, db *store.Store, repo string, number int, state string) store.Task {
	t.Helper()
	now := time.Now().UTC().Add(time.Duration(number) * time.Second)
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{{
		IssueKey: repo + "#" + itoa(number), Repo: repo, IssueNumber: number,
		Title: "seeded task", State: state, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{Repo: repo})
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if task.IssueNumber == number {
			return task
		}
	}
	t.Fatalf("seeded issue #%d not found among %d tasks", number, len(tasks))
	return store.Task{}
}

func itoa(n int) string {
	return strconv.Itoa(n)
}

// Retry-now advances only a genuinely waiting task's due instants to now.
// The overlay, the pinned ordinary resume action, the attempt count and any
// pending-effect journal survive untouched: a retry is not a recovery
// authorization, and no attention or mailbox entry appears.
func TestRetryNowOnlyWaitingTasks(t *testing.T) {
	ctx, db, parked, failedAt := parkedWaitFixture(t, store.WaitClassWaitable)
	before := time.Now().UTC()

	retried, err := applyAction(t, ctx, db, parked.ID, ActionRetryNow, ChannelControlAPI, nil)
	if err != nil {
		t.Fatalf("retry_now: %v", err)
	}
	if retried.State != store.Queued || retried.ResumeState != store.Running ||
		retried.ExternalWait == nil || !retried.ExternalWait.NextAttemptAt.After(before) ||
		!retried.ExternalWait.FirstFailedAt.Equal(failedAt) || retried.ExternalWait.Attempts != 1 ||
		retried.ExternalWait.Class != store.WaitClassWaitable {
		t.Fatalf("retried snapshot: %+v %+v", retried, retried.ExternalWait)
	}
	if retried.ReconcileAction != reconcile.Resume || retried.PendingEffect != "" ||
		retried.ReconcileReason != "" {
		t.Fatalf("retry moved recovery bookkeeping: %+v", retried)
	}
	readBack, err := db.Task(ctx, parked.ID)
	if err != nil || readBack.ExternalWait == nil || readBack.WaitDue.IsZero() ||
		!readBack.WaitDue.Equal(retried.ExternalWait.NextAttemptAt) {
		t.Fatalf("read-back: %+v err=%v", readBack, err)
	}

	// The save emits the ordinary task.updated event carrying the overlay:
	// the task's LAST update is the retry, so its frame advertises the
	// advanced next attempt to every stream consumer.
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var last []byte
	for _, ev := range events {
		if ev.Type == "task.updated" && ev.TaskID == parked.ID {
			last = ev.Payload
		}
	}
	var payload struct {
		ExternalWait *store.ExternalWait `json:"external_wait"`
		State        string              `json:"state"`
		Revision     int64               `json:"revision"`
	}
	if len(last) == 0 || json.Unmarshal(last, &payload) != nil {
		t.Fatalf("task.updated payload %s", last)
	}
	if payload.ExternalWait == nil || payload.State != store.Queued || payload.Revision != retried.Revision ||
		!payload.ExternalWait.NextAttemptAt.After(before) ||
		!payload.ExternalWait.FirstFailedAt.Equal(failedAt) {
		t.Fatalf("task.updated lost the advanced overlay: %s", last)
	}

	// Everything that is not genuinely waiting conflicts.
	for i, tc := range []struct {
		name  string
		state string
	}{
		{"fresh queued", store.Queued},
		{"running", store.Running},
		{"reviewing", store.Reviewing},
		{"needs input", store.NeedsInput},
		{"reconcile", store.Reconcile},
	} {
		t.Run("reject-"+tc.name, func(t *testing.T) {
			other := seedIssueTask(t, ctx, db, testRepo, 100+i, tc.state)
			if _, err := applyAction(t, ctx, db, other.ID, ActionRetryNow, ChannelControlAPI, nil); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("retry_now on %s = %v, want conflict", tc.state, err)
			}
		})
	}
	t.Run("unknown task", func(t *testing.T) {
		if _, err := applyAction(t, ctx, db, "t-missing", ActionRetryNow, ChannelControlAPI, nil); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("retry_now on a missing task = %v", err)
		}
	})
	t.Run("needs-human waiting retries too", func(t *testing.T) {
		_, nhDB, nhParked, _ := parkedWaitFixture(t, store.WaitClassNeedsHuman)
		retried, err := applyAction(t, ctx, nhDB, nhParked.ID, ActionRetryNow, ChannelControlAPI, nil)
		if err != nil || retried.ExternalWait == nil ||
			retried.ExternalWait.Class != store.WaitClassNeedsHuman {
			t.Fatalf("needs-human retry_now: %+v err=%v", retried, err)
		}
	})
	t.Run("github comment channel never offers it", func(t *testing.T) {
		if _, err := applyAction(t, ctx, db, parked.ID, ActionRetryNow, ChannelGitHubComment, nil); !errors.Is(err, ErrInvalid) {
			t.Fatalf("retry_now via %s = %v, want invalid", ChannelGitHubComment, err)
		}
	})
}

// A waiting task with an uncertain journal retries like any other waiting
// task: the journal is preserved verbatim and the task keeps waiting.
func TestRetryNowKeepsPendingEffectJournal(t *testing.T) {
	ctx, db, parked, _ := parkedWaitFixture(t, store.WaitClassWaitable)
	if _, err := db.UpdateTask(ctx, parked.ID, store.Queued, func(task *store.Task) error {
		task.PendingEffect = "push:abc123"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := time.Now().UTC()
	retried, err := applyAction(t, ctx, db, parked.ID, ActionRetryNow, ChannelControlAPI, nil)
	if err != nil {
		t.Fatalf("retry_now with journal: %v", err)
	}
	if retried.PendingEffect != "push:abc123" || retried.ExternalWait == nil ||
		!retried.ExternalWait.NextAttemptAt.After(before) || retried.ReconcileAction != reconcile.Resume {
		t.Fatalf("journal or authorization moved by retry: %+v %+v", retried, retried.ExternalWait)
	}
}

// Concurrent retries serialize through the store's revision-CAS save: each
// committed retry re-reads the row inside its own transaction, so no retry
// is lost and every failure is a plain conflict.
func TestRetryNowSerializesWithItself(t *testing.T) {
	ctx, db, parked, _ := parkedWaitFixture(t, store.WaitClassWaitable)
	const rounds = 8
	results := make(chan error, rounds)
	for range rounds {
		go func() {
			var err error
			err = db.Change(ctx, func(tx *store.Tx) error {
				_, err := Apply(ctx, tx, parked.ID, ActionRetryNow, ChannelControlAPI, nil)
				return err
			})
			results <- err
		}()
	}
	applied := 0
	for range rounds {
		if err := <-results; err == nil {
			applied++
		} else if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("concurrent retry_now failed with %v", err)
		}
	}
	final, err := db.Task(ctx, parked.ID)
	if err != nil || final.ExternalWait == nil || !final.ExternalWait.NextAttemptAt.After(time.Now().UTC().Add(-time.Minute)) {
		t.Fatalf("final wait state after %d applied retries: %+v err=%v", applied, final, err)
	}
}

// mergedPartialFixture drives a fixture task to the merged partial-delivery
// shape the continue action starts from.
func mergedPartialFixture(t *testing.T) (context.Context, *store.Store, store.Task) {
	t.Helper()
	ctx, db, task := fixture(t, store.Merged)
	merged, err := db.UpdateTask(ctx, task.ID, store.Merged, func(task *store.Task) error {
		task.Branch = "clickvibe/issue-6"
		task.PRNumber = 17
		task.PRURL = "https://github.com/example/project/pull/17"
		task.ReviewedSHA = "abc123"
		task.PartialDelivery = &store.TaskPartialDelivery{
			TurnID: 7, Deferred: []string{"真实机构验收"}, Remaining: "- [ ] 真实机构验收",
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return ctx, db, merged
}

// Continue starts the next round of a merged partial delivery through the
// store transition inside the caller's transaction, and everything else is
// refused with the typed continue-unavailable conflict that names the phase.
func TestContinueStartsNextRound(t *testing.T) {
	ctx, db, merged := mergedPartialFixture(t)

	continued, err := applyAction(t, ctx, db, merged.ID, "continue", ChannelControlAPI, nil)
	if err != nil {
		t.Fatalf("continue: %v", err)
	}
	if continued.State != store.Queued || continued.PRNumber != 0 || continued.PartialDelivery != nil {
		t.Fatalf("continued task = %+v, want a fresh queued round", continued)
	}
	if len(continued.DeliveryHistory) != 1 || continued.DeliveryHistory[0].Round != 1 ||
		continued.DeliveryHistory[0].PRNumber != 17 || !continued.DeliveryHistory[0].MergedAt.Equal(merged.UpdatedAt) {
		t.Fatalf("history = %+v, want the finished round recorded at %v", continued.DeliveryHistory, merged.UpdatedAt)
	}
	if continued.Revision != merged.Revision+1 {
		t.Fatalf("revision = %d, want %d", continued.Revision, merged.Revision+1)
	}

	for i, tc := range []struct {
		name  string
		state string
	}{
		{"queued", store.Queued},
		{"running", store.Running},
		{"needs input", store.NeedsInput},
		{"reviewing", store.Reviewing},
		{"reconcile", store.Reconcile},
		{"cancelled", store.Cancelled},
	} {
		t.Run("reject-"+tc.name, func(t *testing.T) {
			other := seedIssueTask(t, ctx, db, testRepo, 200+i, tc.state)
			if _, err := applyAction(t, ctx, db, other.ID, "continue", ChannelControlAPI, nil); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("continue on %s = %v, want conflict", tc.state, err)
			}
			var unavailable *store.ContinueUnavailableError
			err = db.Change(ctx, func(tx *store.Tx) error {
				_, err := tx.ContinuePartialDeliveryRound(other.ID)
				return err
			})
			if !errors.As(err, &unavailable) || err.Error() != store.ContinueUnavailableMessage(tc.state) {
				t.Fatalf("refusal = %v, want %q", err, store.ContinueUnavailableMessage(tc.state))
			}
		})
	}
	t.Run("merged without a record", func(t *testing.T) {
		plain := seedIssueTask(t, ctx, db, testRepo, 300, store.Merged)
		if _, err := applyAction(t, ctx, db, plain.ID, "continue", ChannelControlAPI, nil); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("continue on a merged task without a record = %v, want conflict", err)
		}
	})
	t.Run("unknown task", func(t *testing.T) {
		if _, err := applyAction(t, ctx, db, "t-missing", "continue", ChannelControlAPI, nil); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("continue on a missing task = %v, want ErrNotFound", err)
		}
	})
}
