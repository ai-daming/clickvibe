package hitl

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

const cancelJournalEffect = "push:abc123"

// seedJournal adds an uncertain remote-write journal to the task the way an
// interrupted delivery would have left it before the park.
func seedJournal(t *testing.T, ctx context.Context, db *store.Store, id, state string) {
	t.Helper()
	if _, err := db.UpdateTask(ctx, id, state, func(task *store.Task) error {
		task.PendingEffect = cancelJournalEffect
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func waitEvents(t *testing.T, db *store.Store) []store.Event {
	t.Helper()
	events, _, _, err := db.Events(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func lastTaskUpdateFor(t *testing.T, events []store.Event, id string) json.RawMessage {
	t.Helper()
	var last json.RawMessage
	for _, ev := range events {
		if ev.Type == "task.updated" && ev.TaskID == id {
			last = ev.Payload
		}
	}
	if last == nil {
		t.Fatalf("no task.updated event for %s", id)
	}
	return last
}

// Cancelling a genuinely external-waiting task that carries an uncertain
// journal terminates the task, keeps the journal as durable evidence on the
// cancelled row, clears the wait bookkeeping and its needs-human group
// membership, and never touches a remote. The final task.updated frame
// shows the cancelled state without the wait overlay.
func TestCancelExternalWaitWithUncertainJournal(t *testing.T) {
	ctx, db, parked, _ := parkedWaitFixture(t, store.WaitClassNeedsHuman)
	seedJournal(t, ctx, db, parked.ID, store.Queued)

	cancelled, err := applyAction(t, ctx, db, parked.ID, reconcile.Cancel, ChannelControlAPI, nil)
	if err != nil {
		t.Fatalf("cancel waiting task with journal: %v", err)
	}
	if cancelled.State != store.Cancelled {
		t.Fatalf("cancelled state = %s", cancelled.State)
	}
	// Evidence preserved: the uncertain journal stays on the row for audit;
	// only the actionable reconcile bookkeeping clears.
	if cancelled.PendingEffect != cancelJournalEffect {
		t.Fatalf("cancelled journal evidence lost: %+v", cancelled)
	}
	if cancelled.ReconcileReason != "" || cancelled.ReconcileAction != "" {
		t.Fatalf("cancelled task kept reconcile bookkeeping: %+v", cancelled)
	}
	if cancelled.ExternalWait != nil {
		t.Fatalf("cancelled task still advertises the wait overlay: %+v", cancelled.ExternalWait)
	}

	readBack, err := db.Task(ctx, parked.ID)
	if err != nil || readBack.State != store.Cancelled || readBack.ExternalWait != nil ||
		readBack.WaitEpisode != nil || !readBack.WaitDue.IsZero() {
		t.Fatalf("read-back after cancel: %+v err=%v", readBack, err)
	}

	// No human attention exists at any point, before or after the cancel.
	if _, err := db.OpenAttention(ctx, parked.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("waiting task grew an attention: %v", err)
	}

	// The needs-human cause group disbands: the leave emits the membership
	// update with an empty list, and the last task.updated frame is the
	// cancelled state without the overlay.
	var membersEvent, emptyMembers bool
	for _, ev := range waitEvents(t, db) {
		if ev.Type != store.EventWaitNeedsHumanMember {
			continue
		}
		var payload struct {
			Members []store.WaitGroupMember `json:"members"`
		}
		if json.Unmarshal(ev.Payload, &payload) != nil {
			t.Fatalf("members event %s", ev.Payload)
		}
		membersEvent = true
		emptyMembers = emptyMembers || len(payload.Members) == 0
	}
	if !membersEvent || !emptyMembers {
		t.Fatalf("needs-human group did not disband on cancel (members event %t)", membersEvent)
	}
	var payload struct {
		State        string              `json:"state"`
		ExternalWait *store.ExternalWait `json:"external_wait"`
	}
	if err := json.Unmarshal(lastTaskUpdateFor(t, waitEvents(t, db), parked.ID), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.State != store.Cancelled || payload.ExternalWait != nil {
		t.Fatalf("final frame after cancel: %s", lastTaskUpdateFor(t, waitEvents(t, db), parked.ID))
	}
}

// A waiting task without a journal cancels the same way: the overlay and
// episode clear, no attention appears, and the pinned ordinary resume
// action drops with the terminal state.
func TestCancelExternalWaitWithoutJournal(t *testing.T) {
	ctx, db, parked, _ := parkedWaitFixture(t, store.WaitClassWaitable)

	cancelled, err := applyAction(t, ctx, db, parked.ID, reconcile.Cancel, ChannelControlAPI, nil)
	if err != nil {
		t.Fatalf("cancel waiting task: %v", err)
	}
	if cancelled.State != store.Cancelled || cancelled.ExternalWait != nil ||
		cancelled.ReconcileAction != "" || cancelled.PendingEffect != "" {
		t.Fatalf("cancel result: %+v", cancelled)
	}
	readBack, err := db.Task(ctx, parked.ID)
	if err != nil || readBack.WaitEpisode != nil || !readBack.WaitDue.IsZero() {
		t.Fatalf("read-back after journal-free cancel: %+v err=%v", readBack, err)
	}
}

// The journal guard keeps its scope: only the genuine wait lifts it. A
// journaled task in any non-waiting shape still conflicts, leaves the row
// untouched, and never half-applies — including inconsistent half-cleared
// wait shapes that admission never produces.
func TestCancelJournalGuardKeepsNonWaitingShapes(t *testing.T) {
	ctx, db, parked, _ := parkedWaitFixture(t, store.WaitClassWaitable)

	t.Run("running with journal", func(t *testing.T) {
		other := seedIssueTask(t, ctx, db, testRepo, 201, store.Running)
		seedJournal(t, ctx, db, other.ID, store.Running)
		if _, err := applyAction(t, ctx, db, other.ID, reconcile.Cancel, ChannelControlAPI, nil); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("cancel running journal task = %v", err)
		}
		got, err := db.Task(ctx, other.ID)
		if err != nil || got.State != store.Running || got.PendingEffect != cancelJournalEffect {
			t.Fatalf("rejected cancel mutated the row: %+v err=%v", got, err)
		}
	})
	t.Run("queued with journal and no overlay", func(t *testing.T) {
		other := seedIssueTask(t, ctx, db, testRepo, 202, store.Queued)
		seedJournal(t, ctx, db, other.ID, store.Queued)
		if _, err := applyAction(t, ctx, db, other.ID, reconcile.Cancel, ChannelControlAPI, nil); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("cancel queued journal task = %v", err)
		}
		got, err := db.Task(ctx, other.ID)
		if err != nil || got.State != store.Queued || got.PendingEffect != cancelJournalEffect {
			t.Fatalf("rejected cancel mutated the row: %+v err=%v", got, err)
		}
	})
	clearOverlay := func(t *testing.T, id string) {
		t.Helper()
		if err := db.Change(ctx, func(tx *store.Tx) error {
			_, err := tx.Exec(`UPDATE tasks SET external_wait_json='', wait_next_attempt_at=0 WHERE id=?`, id)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("journal without the parked overlay", func(t *testing.T) {
		seedJournal(t, ctx, db, parked.ID, store.Queued)
		clearOverlay(t, parked.ID)
		if _, err := applyAction(t, ctx, db, parked.ID, reconcile.Cancel, ChannelControlAPI, nil); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("cancel overlay-less journal task = %v", err)
		}
		got, err := db.Task(ctx, parked.ID)
		if err != nil || got.State != store.Queued || got.PendingEffect != cancelJournalEffect {
			t.Fatalf("rejected cancel mutated the row: %+v err=%v", got, err)
		}
	})
	t.Run("overlay without the due instant", func(t *testing.T) {
		// A dedicated store keeps the claim FIFO deterministic: this shape
		// needs the claimed snapshot to park with in the first place.
		ctx, db, claimed := freshClaimedFixture(t)
		so := claimed
		parkedOther, err := db.ParkExternalWait(ctx, so, store.ExternalWaitPark{
			Class: store.WaitClassWaitable, CauseKey: "push timed out",
			Reason: "push to remote timed out after 90s", FailedAt: time.Now().UTC(),
			NextAttempt: time.Now().UTC().Add(time.Hour), ResumePhase: store.Running,
			ResumeAction: reconcile.Resume,
		})
		if err != nil {
			t.Fatal(err)
		}
		seedJournal(t, ctx, db, parkedOther.ID, store.Queued)
		if err := db.Change(ctx, func(tx *store.Tx) error {
			_, err := tx.Exec(`UPDATE tasks SET wait_next_attempt_at=0 WHERE id=?`, parkedOther.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := applyAction(t, ctx, db, parkedOther.ID, reconcile.Cancel, ChannelControlAPI, nil); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("cancel undued overlay journal task = %v", err)
		}
		got, err := db.Task(ctx, parkedOther.ID)
		if err != nil || got.State != store.Queued || got.PendingEffect != cancelJournalEffect ||
			got.ExternalWait == nil {
			t.Fatalf("rejected cancel mutated the row: %+v err=%v", got, err)
		}
	})
}

// mergeLaneFixture parks a merge-phase task the way a waitable Git-lane
// failure after publication enqueueing would, and gives the lane its
// durable queued entry.
func mergeLaneFixture(t *testing.T) (context.Context, *store.Store, store.Task, store.MergeQueueEntry) {
	t.Helper()
	ctx, db, parked, _ := parkedWaitFixture(t, store.WaitClassWaitable)
	head := strings.Repeat("a", 40)
	if _, err := db.UpdateTask(ctx, parked.ID, store.Queued, func(task *store.Task) error {
		task.ResumeState = store.Merging
		task.ReviewedSHA = head
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	entry, err := db.EnqueueMerge(ctx, store.MergeQueueEntry{
		Lane: "main", TaskID: parked.ID, Ref: "task-6", Head: head, Managed: true,
	})
	if err != nil {
		t.Fatalf("enqueue merge: %v", err)
	}
	return ctx, db, parked, entry
}

// While the merge-phase task waits on the external failure its lane entry is
// retained with its identity but authorizes nothing: eligibility skips it
// and the publishing claim refuses it as a wait, not a revocation. Once the
// task is cancelled the queue continuation can no longer publish it either:
// the authorization re-check refuses the publishing claim, and pruning moves
// the stranded entry to repair with the revocation reason.
func TestCancelledWaitingTaskCannotPublishMergeQueue(t *testing.T) {
	ctx, db, parked, entry := mergeLaneFixture(t)

	// Pre-cancel: the waiting hand-off keeps its entry retained but
	// ineligible — no batch may pick it up, and a direct publishing claim is
	// refused as a wait (never as a lost authorization) until the scheduler
	// claims the task and clears the overlay.
	ready, err := db.MergeQueueEligibleEntries(ctx, entry.Lane, 5)
	if err != nil || len(ready) != 0 {
		t.Fatalf("waiting hand-off entry must not be eligible: %+v err=%v", ready, err)
	}
	held, err := db.MergeQueueEntry(ctx, entry.Lane, parked.ID)
	if err != nil || held.State != store.MergeQueued || held.Seq != entry.Seq ||
		held.Head != entry.Head || held.Reason != "" || !held.Managed {
		t.Fatalf("waiting hand-off entry must stay retained untouched: %+v vs %+v err=%v", held, entry, err)
	}
	if err := db.SetMergeQueueState(ctx, []store.MergeQueueEntry{entry},
		store.MergeQueued, store.MergePublishing, "base", entry.Head, ""); !errors.Is(err, store.ErrMergeQueueWaiting) {
		t.Fatalf("publish claim while waiting = %v, want ErrMergeQueueWaiting", err)
	}

	cancelled, err := applyAction(t, ctx, db, parked.ID, reconcile.Cancel, ChannelControlAPI, nil)
	if err != nil {
		t.Fatalf("cancel merge-phase waiting task: %v", err)
	}
	if cancelled.State != store.Cancelled {
		t.Fatalf("cancelled state = %s", cancelled.State)
	}

	// The publish claim is denied: queued->publishing re-checks the
	// authorizing task inside its own transaction and a cancelled row never
	// authorizes.
	err = db.SetMergeQueueState(ctx, []store.MergeQueueEntry{entry},
		store.MergeQueued, store.MergePublishing, "base", entry.Head, "")
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("publish claim after cancel = %v, want conflict", err)
	}
	// Eligibility drops with the authorization.
	ready, err = db.MergeQueueEligibleEntries(ctx, entry.Lane, 5)
	if err != nil || len(ready) != 0 {
		t.Fatalf("cancelled task entry still eligible: %+v err=%v", ready, err)
	}
	// The lane's own continuation prunes the stranded entry to repair with
	// the exact revocation reason, so the evidence stays readable.
	if err := db.PruneMergeQueue(ctx, entry.Lane); err != nil {
		t.Fatalf("prune: %v", err)
	}
	pruned, err := db.MergeQueueEntries(ctx, entry.Lane, store.MergeRepair, 0)
	if err != nil || len(pruned) != 1 || pruned[0].Seq != entry.Seq ||
		pruned[0].Reason != "task no longer authorizes this change" || !pruned[0].AuthorizationRevoked() {
		t.Fatalf("pruned entry: %+v err=%v", pruned, err)
	}
	// Admission can never resurrect the task either: nothing is claimable.
	if got, ok, err := db.Claim(ctx, 2, []string{testRepo}); err != nil || ok {
		t.Fatalf("cancelled task admitted: %+v %t (%v)", got, ok, err)
	}
}

// freshClaimedFixture seeds one fresh store with one queued task and
// claims it, so tests that need the claimed snapshot stay independent of any
// other fixture's queue state.
func freshClaimedFixture(t *testing.T) (context.Context, *store.Store, store.Task) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "claimed.sqlite"), 20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, testRepo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, testRepo, now, []store.Task{{
		IssueKey: testRepo + "#301", Repo: testRepo, IssueNumber: 301,
		Title: "claimed task", State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := db.Claim(ctx, 1, []string{testRepo})
	if err != nil || !ok {
		t.Fatalf("claim: %t (%v)", ok, err)
	}
	return ctx, db, claimed
}

// ---- Guarded cancel (issue #455): the optional wait_first_failed_at member ----

// guardedCancelBody renders the guarded cancel payload for one instant the
// way a consumer echoing the task detail's external_wait_episode marker
// would: the exact RFC3339Nano wire form.
func guardedCancelBody(t *testing.T, instant time.Time) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]string{"wait_first_failed_at": instant.Format(time.RFC3339Nano)})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func guardedCancel(t *testing.T, ctx context.Context, db *store.Store, id string, instant time.Time) (store.Task, error) {
	t.Helper()
	return applyAction(t, ctx, db, id, reconcile.Cancel, ChannelControlAPI, guardedCancelBody(t, instant))
}

// The guarded cancel's authorized path: a genuinely parked wait whose
// persisted episode first-failure instant matches the echoed marker cancels
// exactly like the legacy cancel — terminal row, cleared wait bookkeeping,
// no attention — for both wait classes.
func TestGuardedCancelExactEpisodeAuthorizesParkedWait(t *testing.T) {
	for _, class := range []string{store.WaitClassWaitable, store.WaitClassNeedsHuman} {
		t.Run(class, func(t *testing.T) {
			ctx, db, parked, failedAt := parkedWaitFixture(t, class)
			cancelled, err := guardedCancel(t, ctx, db, parked.ID, failedAt)
			if err != nil {
				t.Fatalf("guarded cancel parked task: %v", err)
			}
			if cancelled.State != store.Cancelled || cancelled.ExternalWait != nil ||
				cancelled.ReconcileAction != "" || cancelled.ReconcileReason != "" {
				t.Fatalf("guarded cancel result: %+v", cancelled)
			}
			readBack, err := db.Task(ctx, parked.ID)
			if err != nil || readBack.State != store.Cancelled || readBack.ExternalWait != nil ||
				readBack.WaitEpisode != nil || !readBack.WaitDue.IsZero() {
				t.Fatalf("read-back after guarded cancel: %+v err=%v", readBack, err)
			}
			if _, err := db.OpenAttention(ctx, parked.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("guarded cancel grew an attention: %v", err)
			}
		})
	}
}

// The authorized guarded cancel of the same episode that carries an
// uncertain journal: the exact first-failure instant the notice carried
// authorizes the cancel, the journal rides to the terminal row as evidence
// exactly like the legacy cancel, and the wait bookkeeping clears. The
// whole effect is store work inside the Apply transaction — no remote write
// exists on the path.
func TestGuardedCancelAuthorizedEpisodeWithPendingEffect(t *testing.T) {
	ctx, db, parked, failedAt := parkedWaitFixture(t, store.WaitClassNeedsHuman)
	seedJournal(t, ctx, db, parked.ID, store.Queued)

	cancelled, err := guardedCancel(t, ctx, db, parked.ID, failedAt)
	if err != nil {
		t.Fatalf("guarded cancel with journal: %v", err)
	}
	if cancelled.State != store.Cancelled || cancelled.PendingEffect != cancelJournalEffect ||
		cancelled.ReconcileReason != "" || cancelled.ReconcileAction != "" {
		t.Fatalf("guarded journal cancel result: %+v", cancelled)
	}
	readBack, err := db.Task(ctx, parked.ID)
	if err != nil || readBack.State != store.Cancelled || readBack.PendingEffect != cancelJournalEffect ||
		readBack.ExternalWait != nil || readBack.WaitEpisode != nil || !readBack.WaitDue.IsZero() {
		t.Fatalf("read-back after guarded journal cancel: %+v err=%v", readBack, err)
	}
}

// A guarded cancel against an active attempt conflicts: admission cleared
// the parked overlay, the episode survived the claim with the same
// first-failure instant, and the marker alone never authorizes — only the
// parked shape plus the exact instant does. The active row keeps running
// untouched.
func TestGuardedCancelStaleActiveAttemptConflicts(t *testing.T) {
	ctx, db, parked, failedAt := parkedWaitFixture(t, store.WaitClassWaitable)
	if _, err := db.RetryExternalWait(ctx, parked.ID, time.Now().UTC().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := db.Claim(ctx, 1, []string{testRepo})
	if err != nil || !ok || claimed.ID != parked.ID {
		t.Fatalf("admission: %t (%v)", ok, err)
	}
	if claimed.State != store.Running || claimed.ExternalWait != nil || !claimed.WaitDue.IsZero() ||
		claimed.WaitEpisode == nil || !claimed.WaitEpisode.FirstFailedAt.Equal(failedAt) {
		t.Fatalf("admitted snapshot lost the episode: %+v", claimed)
	}

	if _, err := guardedCancel(t, ctx, db, parked.ID, failedAt); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("guarded cancel of the active attempt = %v", err)
	}
	got, err := db.Task(ctx, parked.ID)
	if err != nil || got.State != store.Running || got.ExternalWait != nil || !got.WaitDue.IsZero() ||
		got.WaitEpisode == nil || !got.WaitEpisode.FirstFailedAt.Equal(failedAt) {
		t.Fatalf("rejected guarded cancel mutated the active row: %+v err=%v", got, err)
	}
}

// A marker from an ended earlier episode conflicts even while a later
// episode parks the same task: proven progress ended the first episode, the
// re-park started a later one with its own first-failure instant, and the
// stale instant never authorizes. The exact later instant authorizes.
func TestGuardedCancelLaterEpisodeConflictsAndExactInstantAuthorizes(t *testing.T) {
	ctx, db, parked, firstFailedAt := parkedWaitFixture(t, store.WaitClassWaitable)
	if _, err := db.RetryExternalWait(ctx, parked.ID, time.Now().UTC().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := db.Claim(ctx, 1, []string{testRepo})
	if err != nil || !ok {
		t.Fatalf("admission: %t (%v)", ok, err)
	}
	cleared, err := db.ClearWaitEpisode(ctx, claimed)
	if err != nil {
		t.Fatalf("clear episode on proven progress: %v", err)
	}
	laterFailedAt := firstFailedAt.Add(2 * time.Hour)
	reparked, err := db.ParkExternalWait(ctx, cleared, store.ExternalWaitPark{
		Class: store.WaitClassWaitable, CauseKey: "fetch timed out",
		Reason: "fetch from remote timed out after 90s", FailedAt: laterFailedAt,
		NextAttempt: laterFailedAt.Add(5 * time.Minute), ResumePhase: store.Running,
		ResumeAction: reconcile.Resume,
	})
	if err != nil {
		t.Fatalf("re-park: %v", err)
	}
	if reparked.WaitEpisode == nil || !reparked.WaitEpisode.FirstFailedAt.Equal(laterFailedAt) {
		t.Fatalf("later episode instant: %+v", reparked.WaitEpisode)
	}

	if _, err := guardedCancel(t, ctx, db, parked.ID, firstFailedAt); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("guarded cancel with the earlier episode's instant = %v", err)
	}
	got, err := db.Task(ctx, parked.ID)
	if err != nil || got.State != store.Queued || got.ExternalWait == nil ||
		got.WaitEpisode == nil || !got.WaitEpisode.FirstFailedAt.Equal(laterFailedAt) {
		t.Fatalf("rejected guarded cancel mutated the parked row: %+v err=%v", got, err)
	}

	cancelled, err := guardedCancel(t, ctx, db, parked.ID, laterFailedAt)
	if err != nil {
		t.Fatalf("guarded cancel with the later episode's exact instant: %v", err)
	}
	if cancelled.State != store.Cancelled {
		t.Fatalf("later-episode cancel state = %s", cancelled.State)
	}
}

// A guarded cancel against an ended task conflicts: the legacy cancel
// already terminated the row and cleared the episode, and no marker
// resurrects it.
func TestGuardedCancelEndedTaskConflicts(t *testing.T) {
	ctx, db, parked, failedAt := parkedWaitFixture(t, store.WaitClassWaitable)
	if _, err := applyAction(t, ctx, db, parked.ID, reconcile.Cancel, ChannelControlAPI, nil); err != nil {
		t.Fatalf("legacy cancel: %v", err)
	}
	if _, err := guardedCancel(t, ctx, db, parked.ID, failedAt); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("guarded cancel of an ended task = %v", err)
	}
	got, err := db.Task(ctx, parked.ID)
	if err != nil || got.State != store.Cancelled || got.ExternalWait != nil || got.WaitEpisode != nil {
		t.Fatalf("rejected guarded cancel mutated the ended row: %+v err=%v", got, err)
	}
}

// The guarded cancel keeps the same strict shape gate the retry guard uses:
// every non-parked shape — ordinary queued, active, journal-only rows
// without the overlay, and the half-cleared overlay shape admission never
// produces — conflicts without a single write.
func TestGuardedCancelGuardsNonWaitingShapes(t *testing.T) {
	ctx, db, _ := fixture(t, store.Queued)
	instant := time.Now().UTC().Add(-time.Hour)

	t.Run("ordinary queued", func(t *testing.T) {
		other := seedIssueTask(t, ctx, db, testRepo, 211, store.Queued)
		if _, err := guardedCancel(t, ctx, db, other.ID, instant); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("guarded cancel ordinary queued = %v", err)
		}
		got, err := db.Task(ctx, other.ID)
		if err != nil || got.State != store.Queued || got.ExternalWait != nil || got.PendingEffect != "" {
			t.Fatalf("rejected cancel mutated the row: %+v err=%v", got, err)
		}
	})
	t.Run("active running", func(t *testing.T) {
		other := seedIssueTask(t, ctx, db, testRepo, 212, store.Running)
		if _, err := guardedCancel(t, ctx, db, other.ID, instant); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("guarded cancel running = %v", err)
		}
		got, err := db.Task(ctx, other.ID)
		if err != nil || got.State != store.Running {
			t.Fatalf("rejected cancel mutated the row: %+v err=%v", got, err)
		}
	})
	t.Run("queued journal-only without overlay", func(t *testing.T) {
		other := seedIssueTask(t, ctx, db, testRepo, 213, store.Queued)
		seedJournal(t, ctx, db, other.ID, store.Queued)
		if _, err := guardedCancel(t, ctx, db, other.ID, instant); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("guarded cancel queued journal-only = %v", err)
		}
		got, err := db.Task(ctx, other.ID)
		if err != nil || got.State != store.Queued || got.PendingEffect != cancelJournalEffect {
			t.Fatalf("rejected cancel mutated the row: %+v err=%v", got, err)
		}
	})
	t.Run("running journal-only", func(t *testing.T) {
		other := seedIssueTask(t, ctx, db, testRepo, 214, store.Running)
		seedJournal(t, ctx, db, other.ID, store.Running)
		if _, err := guardedCancel(t, ctx, db, other.ID, instant); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("guarded cancel running journal-only = %v", err)
		}
		got, err := db.Task(ctx, other.ID)
		if err != nil || got.State != store.Running || got.PendingEffect != cancelJournalEffect {
			t.Fatalf("rejected cancel mutated the row: %+v err=%v", got, err)
		}
	})
	t.Run("overlay without the due instant", func(t *testing.T) {
		// A dedicated store keeps the claim FIFO deterministic: this shape
		// needs the claimed snapshot to park with in the first place.
		ctx, db, claimed := freshClaimedFixture(t)
		parkedOther, err := db.ParkExternalWait(ctx, claimed, store.ExternalWaitPark{
			Class: store.WaitClassWaitable, CauseKey: "push timed out",
			Reason: "push to remote timed out after 90s", FailedAt: instant,
			NextAttempt: instant.Add(time.Hour), ResumePhase: store.Running,
			ResumeAction: reconcile.Resume,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Change(ctx, func(tx *store.Tx) error {
			_, err := tx.Exec(`UPDATE tasks SET wait_next_attempt_at=0 WHERE id=?`, parkedOther.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := guardedCancel(t, ctx, db, parkedOther.ID, instant); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("guarded cancel undued overlay = %v", err)
		}
		got, err := db.Task(ctx, parkedOther.ID)
		if err != nil || got.State != store.Queued || got.ExternalWait == nil ||
			got.WaitEpisode == nil || !got.WaitDue.IsZero() ||
			!got.WaitEpisode.FirstFailedAt.Equal(instant) {
			t.Fatalf("rejected cancel mutated the row: %+v err=%v", got, err)
		}
	})
}

// A malformed wait_first_failed_at is invalid input, not a conflict: the
// request never reaches the shape guards, and the parked row stays
// untouched. The reply is one fixed bounded message — time.Parse's own
// error quotes the raw input, so it is never echoed back.
func TestGuardedCancelMalformedInstantIsInvalid(t *testing.T) {
	ctx, db, parked, failedAt := parkedWaitFixture(t, store.WaitClassWaitable)
	for _, body := range []string{
		`{"wait_first_failed_at":"not-an-instant"}`,
		`{"wait_first_failed_at":"2026-02-30T00:00:00Z"}`,
		// A parsed multiline string with marker text: the rejected reply
		// must stay fixed and must not quote any of it.
		`{"wait_first_failed_at":"before\\u000Aafter secret"}`,
	} {
		_, err := applyAction(t, ctx, db, parked.ID, reconcile.Cancel, ChannelControlAPI, []byte(body))
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("guarded cancel %s = %v, want ErrInvalid", body, err)
		}
		if !strings.HasSuffix(err.Error(), "wait_first_failed_at is not a valid RFC3339Nano instant") {
			t.Fatalf("validation reply is not the fixed bounded message: %v", err)
		}
		for _, leaked := range []string{"before", "secret", "\n"} {
			if strings.Contains(err.Error(), leaked) {
				t.Fatalf("validation reply echoed the raw input (%q): %v", leaked, err)
			}
		}
	}
	got, err := db.Task(ctx, parked.ID)
	if err != nil || got.State != store.Queued || got.ExternalWait == nil ||
		got.WaitEpisode == nil || !got.WaitEpisode.FirstFailedAt.Equal(failedAt) {
		t.Fatalf("invalid instant mutated the parked row: %+v err=%v", got, err)
	}
}

// Presence validation: the contract validates the field whenever it is
// present — explicit null, an empty string and non-string values are
// invalid input, never a silent fall-through to the unrestricted legacy
// cancel. Every rejection happens before any mutation, which the follow-up
// legacy cancel on the same parked row proves: the row that every rejected
// payload left untouched cancels without the member exactly as before.
func TestGuardedCancelPresenceValidationRejectsBeforeMutation(t *testing.T) {
	ctx, db, parked, failedAt := parkedWaitFixture(t, store.WaitClassWaitable)
	for _, body := range []string{
		`{"wait_first_failed_at":null}`,
		`{"wait_first_failed_at":""}`,
		`{"wait_first_failed_at":123}`,
		`{"wait_first_failed_at":true}`,
		`{"wait_first_failed_at":{"instant":"2026-01-02T15:04:05Z"}}`,
	} {
		_, err := applyAction(t, ctx, db, parked.ID, reconcile.Cancel, ChannelControlAPI, []byte(body))
		if !errors.Is(err, ErrInvalid) || errors.Is(err, store.ErrConflict) {
			t.Fatalf("present-but-invalid %s = %v, want ErrInvalid", body, err)
		}
		got, err := db.Task(ctx, parked.ID)
		if err != nil || got.State != store.Queued || got.ExternalWait == nil ||
			got.WaitEpisode == nil || !got.WaitEpisode.FirstFailedAt.Equal(failedAt) {
			t.Fatalf("rejected payload %s mutated the parked row: %+v err=%v", body, got, err)
		}
	}
	// Omission is still the legacy path on the same, provably unchanged row.
	cancelled, err := applyAction(t, ctx, db, parked.ID, reconcile.Cancel, ChannelControlAPI, nil)
	if err != nil || cancelled.State != store.Cancelled || cancelled.ExternalWait != nil {
		t.Fatalf("legacy cancel after rejections: %+v err=%v", cancelled, err)
	}
}

// The optional member changes nothing it does not carry: a guarded request
// against a needs-input pause conflicts on the shape gate while the legacy
// cancel without the member keeps cancelling that same pause; and the
// guarded request still routes through the existing attention binding, so a
// pinned attention id with no open attention conflicts without mutation,
// exactly like the legacy cancel.
func TestGuardedMemberPreservesLegacyCancelAndAttentionGuards(t *testing.T) {
	ctx, db, task := fixture(t, store.NeedsInput)
	if err := db.Change(ctx, func(tx *store.Tx) error {
		return tx.NewAttention(task, store.NeedsInput, "Need a decision")
	}); err != nil {
		t.Fatal(err)
	}
	instant := time.Now().UTC().Add(-time.Hour)
	if _, err := guardedCancel(t, ctx, db, task.ID, instant); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("guarded cancel of a needs-input pause = %v", err)
	}
	open, err := db.OpenAttention(ctx, task.ID)
	if err != nil || open.Kind != KindNeedsInput {
		t.Fatalf("rejected guarded cancel disturbed the attention: %+v err=%v", open, err)
	}
	if _, err := applyAction(t, ctx, db, task.ID, reconcile.Cancel, ChannelControlAPI, nil); err != nil {
		t.Fatalf("legacy cancel of the same pause: %v", err)
	}
	if got, err := db.Task(ctx, task.ID); err != nil || got.State != store.Cancelled {
		t.Fatalf("legacy cancel result: %+v err=%v", got, err)
	}

	t.Run("guarded cancel still binds attention exactly", func(t *testing.T) {
		ctx, db, parked, failedAt := parkedWaitFixture(t, store.WaitClassWaitable)
		body, err := json.Marshal(map[string]any{
			"wait_first_failed_at": failedAt.Format(time.RFC3339Nano),
			"attention_id":         4242,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := applyAction(t, ctx, db, parked.ID, reconcile.Cancel, ChannelControlAPI, body); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("guarded cancel with a stale attention id = %v", err)
		}
		got, err := db.Task(ctx, parked.ID)
		if err != nil || got.State != store.Queued || got.ExternalWait == nil ||
			got.WaitEpisode == nil || !got.WaitEpisode.FirstFailedAt.Equal(failedAt) {
			t.Fatalf("rejected cancel mutated the parked row: %+v err=%v", got, err)
		}
	})
}

// Cancel, retry-now and admission serialize through the store's revision
// CAS: no interleaving tears the row. Either the cancel wins and the task
// terminates with its evidence, or a retry/admission wins and the task keeps
// waiting (then the loser observes a conflict or a changed shape). A due
// wait can be admitted in the same window, and a cancelled row is never
// admitted afterwards.
func TestCancelAndRetrySerializeAgainstAdmission(t *testing.T) {
	for round := 0; round < 6; round++ {
		ctx, db, parked, _ := parkedWaitFixture(t, store.WaitClassWaitable)
		// Make the wait due so the racing claim is a real candidate.
		due := time.Now().UTC().Add(-time.Second)
		if _, err := db.RetryExternalWait(ctx, parked.ID, due); err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		errs := make([]error, 3)
		wg.Add(3)
		go func() {
			defer wg.Done()
			_, errs[0] = applyAction(t, ctx, db, parked.ID, reconcile.Cancel, ChannelControlAPI, nil)
		}()
		go func() {
			defer wg.Done()
			errs[1] = db.Change(ctx, func(tx *store.Tx) error {
				_, err := Apply(ctx, tx, parked.ID, ActionRetryNow, ChannelControlAPI, nil)
				return err
			})
		}()
		go func() {
			defer wg.Done()
			_, _, errs[2] = db.Claim(ctx, 2, []string{testRepo})
		}()
		wg.Wait()

		for i, err := range errs {
			if err != nil && !errors.Is(err, store.ErrConflict) {
				t.Fatalf("round %d: operation %d failed unexpectedly: %v", round, i, err)
			}
		}
		got, err := db.Task(ctx, parked.ID)
		if err != nil {
			t.Fatal(err)
		}
		switch got.State {
		case store.Cancelled:
			if got.ExternalWait != nil || got.ReconcileAction != "" {
				t.Fatalf("round %d: cancelled row torn: %+v", round, got)
			}
			if _, ok, err := db.Claim(ctx, 2, []string{testRepo}); err != nil || ok {
				t.Fatalf("round %d: cancelled row admitted late: %t (%v)", round, ok, err)
			}
		case store.Running:
			// Admission won: the overlay is consumed and the journal, if
			// any, keeps its conflict guard for the active attempt.
			if got.ExternalWait != nil || !got.WaitDue.IsZero() {
				t.Fatalf("round %d: admitted row still waiting: %+v", round, got)
			}
		case store.Queued:
			// Nobody admitted it in this window: it must still be a
			// genuine, now-due wait that a later claim can take.
			if got.ExternalWait == nil || got.WaitDue.IsZero() {
				t.Fatalf("round %d: parked row lost its wait shape: %+v", round, got)
			}
		default:
			t.Fatalf("round %d: unexpected state %s after the race", round, got.State)
		}
	}
}
