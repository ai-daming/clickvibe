package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func enqueueMerge(t *testing.T, db *Store, lane, taskID, ref, head string) MergeQueueEntry {
	t.Helper()
	entry, err := db.EnqueueMerge(context.Background(), MergeQueueEntry{
		Lane: lane, TaskID: taskID, Ref: ref, Head: head,
		State: MergePublishing, Base: "ignored-base", Candidate: "ignored-cand", Reason: "ignored",
	})
	if err != nil {
		t.Fatalf("enqueue %s/%s on %s: %v", lane, taskID, head, err)
	}
	return entry
}

// seedTaskForMerge inserts one task row authorizing a merge of head; a
// queued state with resume_state merging models a stage-drained merge task.
func seedTaskForMerge(t *testing.T, db *Store, id, state, resume, head string) {
	t.Helper()
	err := db.Change(context.Background(), func(tx *Tx) error {
		_, err := tx.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,resume_state,reviewed_sha,created_at,updated_at)
			VALUES (?,?,'mq/repo',1,'merge queue fixture',?,?,?,1,2)`, id, id+"#1", state, resume, head)
		return err
	})
	if err != nil {
		t.Fatalf("seed task %s: %v", id, err)
	}
}

// parkMergeTask parks the seeded task on a durable external wait for its
// exact head, producing the persisted shape the scheduler must claim —
// clearing the overlay — before any queue write may proceed on its behalf.
func parkMergeTask(t *testing.T, db *Store, id string) {
	t.Helper()
	expected, err := db.Task(context.Background(), id)
	if err != nil {
		t.Fatalf("load %s: %v", id, err)
	}
	parked, err := db.ParkExternalWait(context.Background(), expected, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "merge fetch connection refused",
		Reason: "merge queue fetch failed: connection refused", FailedAt: time.Now().UTC(),
		NextAttempt: time.Now().UTC().Add(time.Minute), ResumePhase: Merging,
	})
	if err != nil {
		t.Fatalf("park %s: %v", id, err)
	}
	if parked.State != Queued || parked.ResumeState != Merging || parked.ExternalWait == nil {
		t.Fatalf("parked merge shape: %+v", parked)
	}
}

func TestMergeQueueEnqueueIdempotentConflictAndListing(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t, 25)

	first := enqueueMerge(t, db, "lane-a", "task-1", "refs/heads/feature", "head-1")
	if first.State != MergeQueued || first.Base != "" || first.Candidate != "" || first.Reason != "" || first.Managed {
		t.Fatalf("fresh enqueue must be a plain unmanaged queued row: %+v", first)
	}
	again := enqueueMerge(t, db, "lane-a", "task-1", "refs/heads/feature", "head-1")
	if again != first {
		t.Fatalf("same identity must return the stored entry: %+v vs %+v", again, first)
	}
	second := enqueueMerge(t, db, "lane-a", "task-2", "refs/heads/feature", "head-2")
	if second.Seq <= first.Seq {
		t.Fatalf("FIFO order broken: seq %d then %d", first.Seq, second.Seq)
	}

	// an active entry accepts neither a rework head nor a ref change
	for _, bad := range []MergeQueueEntry{
		{Lane: "lane-a", TaskID: "task-1", Ref: "refs/heads/feature", Head: "head-9"},
		{Lane: "lane-a", TaskID: "task-1", Ref: "refs/heads/other", Head: "head-1"},
	} {
		if _, err := db.EnqueueMerge(ctx, bad); !errors.Is(err, ErrConflict) {
			t.Fatalf("active re-enqueue %+v = %v, want ErrConflict", bad, err)
		}
	}
	// identity is mandatory
	for _, bad := range []MergeQueueEntry{
		{TaskID: "t", Ref: "r", Head: "h"},
		{Lane: "l", Ref: "r", Head: "h"},
		{Lane: "l", TaskID: "t", Head: "h"},
		{Lane: "l", TaskID: "t", Ref: "r"},
	} {
		if _, err := db.EnqueueMerge(ctx, bad); !errors.Is(err, ErrConflict) {
			t.Fatalf("identity-less enqueue %+v = %v, want ErrConflict", bad, err)
		}
	}

	got, err := db.MergeQueueEntry(ctx, "lane-a", "task-1")
	if err != nil || got != first {
		t.Fatalf("getter: %+v, %v", got, err)
	}
	if _, err := db.MergeQueueEntry(ctx, "lane-a", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing lookup = %v, want ErrNotFound", err)
	}
	if _, err := db.MergeQueueEntry(ctx, "", "task-1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("lane-less lookup = %v, want ErrConflict", err)
	}

	all, err := db.MergeQueueEntries(ctx, "lane-a", "", 0)
	if err != nil || len(all) != 2 || all[0].TaskID != "task-1" || all[1].TaskID != "task-2" {
		t.Fatalf("lane listing: %+v, %v", all, err)
	}
	head, err := db.MergeQueueEntries(ctx, "lane-a", MergeQueued, 1)
	if err != nil || len(head) != 1 || head[0].TaskID != "task-1" {
		t.Fatalf("limit 1 queued listing: %+v, %v", head, err)
	}
	if _, err := db.MergeQueueEntries(ctx, "lane-a", "", -1); !errors.Is(err, ErrConflict) {
		t.Fatalf("negative limit = %v, want ErrConflict", err)
	}
	if _, err := db.MergeQueueEntries(ctx, "", "", 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("lane-less listing = %v, want ErrConflict", err)
	}
}

func TestMergeQueueOnlyOneLaneClaimStarts(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t, 25)
	first := enqueueMerge(t, db, "lane-a", "task-1", "refs/heads/feature", "head-1")
	second := enqueueMerge(t, db, "lane-a", "task-2", "refs/heads/feature", "head-2")

	// claiming without base/candidate proof is rejected up front
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{first}, MergeQueued, MergePublishing, "", "", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("proof-less claim = %v, want ErrConflict", err)
	}
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{first}, MergeQueued, MergePublishing, "base-1", "cand-1", ""); err != nil {
		t.Fatalf("first claim: %v", err)
	}
	entry, err := db.MergeQueueEntry(ctx, "lane-a", "task-1")
	if err != nil || entry.State != MergePublishing || entry.Base != "base-1" || entry.Candidate != "cand-1" || entry.Reason != "" {
		t.Fatalf("claimed entry: %+v, %v", entry, err)
	}
	// settlement without the stored proof is rejected even for a live batch
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{first}, MergePublishing, MergeMerged, "", "", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("proof-less settlement = %v, want ErrConflict", err)
	}
	// the lane is now claimed: a concurrent batch cannot start
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{second}, MergeQueued, MergePublishing, "base-2", "cand-2", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("overlapping claim = %v, want ErrConflict", err)
	}
	if entry, err := db.MergeQueueEntry(ctx, "lane-a", "task-2"); err != nil || entry.State != MergeQueued {
		t.Fatalf("rejected claim must leave the row queued: %+v, %v", entry, err)
	}
	// repair keeps the reason, drops the proof, and frees the lane
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{first}, MergePublishing, MergeRepair, "base-1", "cand-1", "git push rejected"); err != nil {
		t.Fatalf("repair: %v", err)
	}
	entry, err = db.MergeQueueEntry(ctx, "lane-a", "task-1")
	if err != nil || entry.State != MergeRepair || entry.Base != "" || entry.Candidate != "" || entry.Reason != "git push rejected" {
		t.Fatalf("repaired entry: %+v, %v", entry, err)
	}
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{second}, MergeQueued, MergePublishing, "base-2", "cand-2", ""); err != nil {
		t.Fatalf("claim after repair: %v", err)
	}
	// publishing back to queued clears proof and reason
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{second}, MergePublishing, MergeQueued, "base-2", "cand-2", "ignored"); err != nil {
		t.Fatalf("unclaim: %v", err)
	}
	if entry, err = db.MergeQueueEntry(ctx, "lane-a", "task-2"); err != nil ||
		entry.State != MergeQueued || entry.Base != "" || entry.Candidate != "" || entry.Reason != "" {
		t.Fatalf("unclaimed entry: %+v, %v", entry, err)
	}
	// a retry claims with fresh proof; the old attempt's proof must not
	// settle it even though the seq — and any attempt number — is unchanged
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{second}, MergeQueued, MergePublishing, "base-3", "cand-3", ""); err != nil {
		t.Fatalf("retry claim: %v", err)
	}
	if entry, err = db.MergeQueueEntry(ctx, "lane-a", "task-2"); err != nil || entry.Seq != second.Seq {
		t.Fatalf("retry must keep the seq: %+v, %v", entry, err)
	}
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{second}, MergePublishing, MergeMerged, "base-2", "cand-2", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale-proof settlement = %v, want ErrConflict", err)
	}
	if entry, err = db.MergeQueueEntry(ctx, "lane-a", "task-2"); err != nil || entry.State != MergePublishing {
		t.Fatalf("stale settlement must leave the row publishing: %+v, %v", entry, err)
	}
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{second}, MergePublishing, MergeMerged, "base-3", "cand-3", ""); err != nil {
		t.Fatalf("settlement with current proof: %v", err)
	}
}

func TestMergeQueueSettleRollbackLeavesBatchIntact(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t, 25)
	first := enqueueMerge(t, db, "lane-a", "task-1", "refs/heads/feature", "head-1")
	second := enqueueMerge(t, db, "lane-a", "task-2", "refs/heads/feature", "head-2")
	other := enqueueMerge(t, db, "lane-b", "task-3", "refs/heads/feature", "head-3")
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{first, second}, MergeQueued, MergePublishing,
		"base-shared", "cand-shared", ""); err != nil {
		t.Fatalf("batch claim: %v", err)
	}
	expectPublishing := func() {
		t.Helper()
		for _, want := range []MergeQueueEntry{first, second} {
			inflight := MergeQueueEntry{
				Seq: want.Seq, Lane: "lane-a", TaskID: want.TaskID, Ref: want.Ref, Head: want.Head,
				Base: "base-shared", Candidate: "cand-shared", State: MergePublishing,
			}
			got, err := db.MergeQueueEntry(ctx, "lane-a", want.TaskID)
			if err != nil || got != inflight {
				t.Fatalf("batch changed %s after a rejected settle: %+v, %v", want.TaskID, got, err)
			}
		}
	}

	// queued entries cannot settle straight to merged
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{other}, MergeQueued, MergeMerged, "", "", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("queued->merged = %v, want ErrConflict", err)
	}
	// a partial batch must not settle while publishing entries remain
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{first}, MergePublishing, MergeMerged, "base-shared", "cand-shared", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("partial settle = %v, want ErrConflict", err)
	}
	expectPublishing()
	// identity mismatch, duplicate and cross-lane batches all roll back
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{MergeQueueEntry{
		Seq: first.Seq, Lane: "lane-a", TaskID: "task-1", Ref: first.Ref, Head: "stale-head",
	}, second}, MergePublishing, MergeMerged, "base-shared", "cand-shared", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale-head settle = %v, want ErrConflict", err)
	}
	expectPublishing()
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{first, first}, MergePublishing, MergeMerged, "base-shared", "cand-shared", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate settle = %v, want ErrConflict", err)
	}
	expectPublishing()
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{first, other}, MergePublishing, MergeMerged, "base-shared", "cand-shared", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("cross-lane settle = %v, want ErrConflict", err)
	}
	expectPublishing()
	// caller proof must match the stored common proof
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{first, second}, MergePublishing, MergeMerged,
		"base-shared", "wrong-cand", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched candidate settle = %v, want ErrConflict", err)
	}
	expectPublishing()
	// full batch with matching caller proof settles and keeps the evidence
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{first, second}, MergePublishing, MergeMerged,
		"base-shared", "cand-shared", ""); err != nil {
		t.Fatalf("settle: %v", err)
	}
	merged, err := db.MergeQueueEntries(ctx, "lane-a", MergeMerged, 0)
	if err != nil || len(merged) != 2 || merged[0].Base != "base-shared" || merged[0].Candidate != "cand-shared" {
		t.Fatalf("settled entries must keep their proof: %+v, %v", merged, err)
	}
}

func TestMergeQueueReworkReplacesTerminalAtTail(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t, 25)
	first := enqueueMerge(t, db, "lane-a", "task-1", "refs/heads/feature", "head-1")
	second := enqueueMerge(t, db, "lane-a", "task-2", "refs/heads/feature", "head-2")
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{first}, MergeQueued, MergePublishing, "b", "c", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{first}, MergePublishing, MergeMerged, "b", "c", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{second}, MergeQueued, MergeRepair, "", "", "stale base"); err != nil {
		t.Fatal(err)
	}
	tail := func() int64 {
		t.Helper()
		all, err := db.MergeQueueEntries(ctx, "lane-a", "", 0)
		if err != nil {
			t.Fatal(err)
		}
		return all[len(all)-1].Seq
	}
	tailAfterMerged := tail()

	// a terminal entry is replaced at the FIFO tail by its rework head
	rework := enqueueMerge(t, db, "lane-a", "task-1", "refs/heads/feature", "head-1b")
	if rework.State != MergeQueued || rework.Seq <= tailAfterMerged {
		t.Fatalf("rework must land at the tail: %+v (tail was %d)", rework, tailAfterMerged)
	}
	merged, err := db.MergeQueueEntries(ctx, "lane-a", MergeMerged, 0)
	if len(merged) != 0 {
		t.Fatalf("replaced terminal entry must be gone: %+v, %v", merged, err)
	}
	secondRework := enqueueMerge(t, db, "lane-a", "task-2", "refs/heads/feature", "head-2b")
	if secondRework.Seq <= rework.Seq {
		t.Fatalf("FIFO order broken after replacement: %d then %d", rework.Seq, secondRework.Seq)
	}
	all, err := db.MergeQueueEntries(ctx, "lane-a", "", 0)
	if err != nil || len(all) != 2 || all[0].TaskID != "task-1" || all[1].TaskID != "task-2" {
		t.Fatalf("lane after rework: %+v, %v", all, err)
	}

	// a failed replacement rolls back to the kept old row: settle the rework
	// entry to merged, then let a trigger fail the next insert after the
	// delete — the SQL cause must survive the wrap and the old entry stay.
	reworked, err := db.MergeQueueEntry(ctx, "lane-a", "task-1")
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{reworked}, MergeQueued, MergePublishing, "rb", "rc", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{reworked}, MergePublishing, MergeMerged, "rb", "rc", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`CREATE TRIGGER merge_queue_block BEFORE INSERT ON merge_queue
		WHEN NEW.head='boom' BEGIN SELECT RAISE(ABORT, 'boom'); END`); err != nil {
		t.Fatal(err)
	}
	_, err = db.EnqueueMerge(ctx, MergeQueueEntry{
		Lane: "lane-a", TaskID: "task-1", Ref: "refs/heads/feature", Head: "boom",
	})
	if err == nil || errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("blocked rework = %v, want the wrapped SQL cause", err)
	}
	kept, err := db.MergeQueueEntry(ctx, "lane-a", "task-1")
	if err != nil || kept.Head != "head-1b" || kept.State != MergeMerged {
		t.Fatalf("old entry must survive a rolled-back replacement: %+v, %v", kept, err)
	}
}

func TestMergeQueuePublishingSurvivesSaveAndRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mergequeue.sqlite")
	db, err := Open(path, 25)
	if err != nil {
		t.Fatal(err)
	}
	entry := enqueueMerge(t, db, "lane-a", "task-1", "refs/heads/feature", "head-1")
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{entry}, MergeQueued, MergePublishing,
		"base-1", "cand-1", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path, 25)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	publishing, err := reopened.MergeQueueEntries(ctx, "lane-a", MergePublishing, 0)
	if err != nil || len(publishing) != 1 || publishing[0].Base != "base-1" || publishing[0].Candidate != "cand-1" {
		t.Fatalf("publishing proof after restart: %+v, %v", publishing, err)
	}
	// the proof survives, so settlement works without re-deriving it
	if err := reopened.SetMergeQueueState(ctx, publishing, MergePublishing, MergeMerged, "base-1", "cand-1", ""); err != nil {
		t.Fatalf("settle after restart: %v", err)
	}
	if settled, err := reopened.MergeQueueEntry(ctx, "lane-a", "task-1"); err != nil ||
		settled.State != MergeMerged || settled.Base != "base-1" || settled.Candidate != "cand-1" {
		t.Fatalf("settled entry after restart: %+v, %v", settled, err)
	}
}

func TestMergeQueueManagedClaimRequiresAuthorization(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t, 25)
	seedTaskForMerge(t, db, "task-1", Merging, "", "head-1")
	managed, err := db.EnqueueMerge(ctx, MergeQueueEntry{
		Lane: "lane-a", TaskID: "task-1", Ref: "refs/heads/feature", Head: "head-1", Managed: true,
	})
	if err != nil {
		t.Fatalf("managed enqueue: %v", err)
	}
	if !managed.Managed {
		t.Fatalf("managed flag lost on enqueue: %+v", managed)
	}
	unmanaged := enqueueMerge(t, db, "lane-a", "task-2", "refs/heads/feature", "head-2")

	// a managed entry claims while its task authorizes the head
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{managed}, MergeQueued, MergePublishing, "mb", "mc", ""); err != nil {
		t.Fatalf("authorized claim: %v", err)
	}
	// the task moves on: reviewed_sha no longer matches the entry head
	if err := db.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`UPDATE tasks SET reviewed_sha='moved-on' WHERE id='task-1'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// settle the first attempt, then retry the claim under the moved head
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{managed}, MergePublishing, MergeQueued, "mb", "mc", ""); err != nil {
		t.Fatalf("unclaim: %v", err)
	}
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{managed}, MergeQueued, MergePublishing, "mb2", "mc2", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("unauthorized managed claim = %v, want ErrConflict", err)
	}
	if entry, err := db.MergeQueueEntry(ctx, "lane-a", "task-1"); err != nil || entry.State != MergeQueued {
		t.Fatalf("rejected claim must leave the row queued: %+v, %v", entry, err)
	}
	// unmanaged entries need no task row at all
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{unmanaged}, MergeQueued, MergePublishing, "ub", "uc", ""); err != nil {
		t.Fatalf("unmanaged claim without task row: %v", err)
	}
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{unmanaged}, MergePublishing, MergeMerged, "ub", "uc", ""); err != nil {
		t.Fatalf("unmanaged settlement: %v", err)
	}

	// Managed is immutable across identity operations: a same-head flip and
	// a terminal head replacement with a flipped flag are both refused
	if _, err := db.EnqueueMerge(ctx, MergeQueueEntry{
		Lane: "lane-a", TaskID: "task-1", Ref: "refs/heads/feature", Head: "head-1", Managed: false,
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("managed flip = %v, want ErrConflict", err)
	}
	// re-authorize and settle the managed entry to merged, then rework it
	// with a caller flag of false: the flag is immutable, so the replacement
	// must be refused even across a head change
	if err := db.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`UPDATE tasks SET reviewed_sha='head-1' WHERE id='task-1'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{managed}, MergeQueued, MergePublishing, "mb", "mc", ""); err != nil {
		t.Fatalf("re-authorized claim: %v", err)
	}
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{managed}, MergePublishing, MergeMerged, "mb", "mc", ""); err != nil {
		t.Fatalf("managed settlement: %v", err)
	}
	if _, err := db.EnqueueMerge(ctx, MergeQueueEntry{
		Lane: "lane-a", TaskID: "task-1", Ref: "refs/heads/feature", Head: "head-1b", Managed: false,
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("terminal rework with flipped managed flag = %v, want ErrConflict", err)
	}
	rework, err := db.EnqueueMerge(ctx, MergeQueueEntry{
		Lane: "lane-a", TaskID: "task-1", Ref: "refs/heads/feature", Head: "head-1b", Managed: true,
	})
	if err != nil {
		t.Fatalf("managed rework: %v", err)
	}
	if !rework.Managed || rework.Head != "head-1b" || rework.State != MergeQueued {
		t.Fatalf("terminal rework: %+v", rework)
	}
}

func TestMergeQueueStageDrainAuthorization(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t, 25)
	// a stage drain parks an approved merge task back to queued with
	// resume_state merging: it still authorizes its entry
	seedTaskForMerge(t, db, "task-drain", Queued, Merging, "m-drain")
	drain, err := db.EnqueueMerge(ctx, MergeQueueEntry{
		Lane: "lane-a", TaskID: "task-drain", Ref: "refs/heads/feature", Head: "m-drain", Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{drain}, MergeQueued, MergePublishing, "db", "dc", ""); err != nil {
		t.Fatalf("drained task must still authorize the claim: %v", err)
	}
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{drain}, MergePublishing, MergeQueued, "db", "dc", ""); err != nil {
		t.Fatal(err)
	}
	// a task parked at ready_to_merge holds its queued row while the human
	// approval decision is pending, but it never authorizes a publish claim
	seedTaskForMerge(t, db, "task-parked", ReadyToMerge, "", "m-parked")
	parked, err := db.EnqueueMerge(ctx, MergeQueueEntry{
		Lane: "lane-a", TaskID: "task-parked", Ref: "refs/heads/feature", Head: "m-parked", Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{parked}, MergeQueued, MergePublishing, "pb", "pc", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("parked approval attention must not authorize the claim = %v, want ErrConflict", err)
	}
	// plain queued, a foreign resume_state, a moved reviewed_sha, and a
	// parked non-exact head all refuse the claim
	for _, bad := range []struct{ id, resume, seedHead, entryHead string }{
		{"task-plain", "", "m-plain", "m-plain"},
		{"task-resume", Running, "m-resume", "m-resume"},
		{"task-moved", Merging, "m-moved", "m-sha"}, // reviewed_sha differs from the entry head
	} {
		seedTaskForMerge(t, db, bad.id, Queued, bad.resume, bad.seedHead)
		entry, err := db.EnqueueMerge(ctx, MergeQueueEntry{
			Lane: "lane-a", TaskID: bad.id, Ref: "refs/heads/feature", Head: bad.entryHead, Managed: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{entry}, MergeQueued, MergePublishing, "b", "c", ""); !errors.Is(err, ErrConflict) {
			t.Fatalf("unauthorized claim for %s = %v, want ErrConflict", bad.id, err)
		}
	}
	// prune repairs only the unauthorized queued entries; the drained but
	// authorized entry and the parked exact-head attention entry stay queued
	// without a reason
	if err := db.PruneMergeQueue(ctx, "lane-a"); err != nil {
		t.Fatalf("prune: %v", err)
	}
	for _, id := range []string{"task-plain", "task-resume", "task-moved"} {
		got, err := db.MergeQueueEntry(ctx, "lane-a", id)
		if err != nil || got.State != MergeRepair {
			t.Fatalf("prune must repair %s: %+v, %v", id, got, err)
		}
	}
	got, err := db.MergeQueueEntry(ctx, "lane-a", "task-drain")
	if err != nil || got.State != MergeQueued || got.Reason != "" {
		t.Fatalf("authorized drained entry must survive prune: %+v, %v", got, err)
	}
	held, err := db.MergeQueueEntry(ctx, "lane-a", "task-parked")
	if err != nil || held.State != MergeQueued || held.Seq != parked.Seq || held.Reason != "" {
		t.Fatalf("parked attention entry must hold its row through prune: %+v, %v", held, err)
	}
}

func TestPruneMergeQueueOnlyRepairsUnauthorizedManagedQueued(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t, 25)
	seedTaskForMerge(t, db, "task-ok", Merging, "", "m-ok")
	seedTaskForMerge(t, db, "task-moved", Merging, "", "m-new")
	seedTaskForMerge(t, db, "task-wrong", Reviewing, "", "m-wrong")
	// parked attention on the exact head holds its row; parked attention on
	// a different reviewed head is a stale row and prunes
	seedTaskForMerge(t, db, "task-held", ReadyToMerge, "", "m-held")
	seedTaskForMerge(t, db, "task-stale", ReadyToMerge, "", "m-later")

	enqueueManaged := func(lane, id, head string) MergeQueueEntry {
		t.Helper()
		entry, err := db.EnqueueMerge(ctx, MergeQueueEntry{
			Lane: lane, TaskID: id, Ref: "refs/heads/feature", Head: head, Managed: true,
		})
		if err != nil {
			t.Fatalf("enqueue managed %s/%s: %v", lane, id, err)
		}
		return entry
	}

	publishing := enqueueManaged("lane-a", "task-ok", "m-ok")
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{publishing}, MergeQueued, MergePublishing, "pb", "pc", ""); err != nil {
		t.Fatalf("claim authorized entry: %v", err)
	}
	held := enqueueManaged("lane-a", "task-held", "m-held")
	enqueueManaged("lane-a", "task-moved", "m-moved")
	enqueueManaged("lane-a", "task-wrong", "m-wrong")
	enqueueManaged("lane-a", "task-stale", "m-stale")
	enqueueMerge(t, db, "lane-a", "task-free", "refs/heads/feature", "m-free")
	enqueueManaged("lane-b", "task-other", "m-other")

	if err := db.PruneMergeQueue(ctx, "lane-a"); err != nil {
		t.Fatalf("prune: %v", err)
	}
	for _, id := range []string{"task-moved", "task-wrong", "task-stale"} {
		got, err := db.MergeQueueEntry(ctx, "lane-a", id)
		if err != nil || got.State != MergeRepair || got.Reason != mergeQueuePruneReason ||
			got.Base != "" || got.Candidate != "" {
			t.Fatalf("pruned %s: %+v, %v", id, got, err)
		}
	}
	if got, err := db.MergeQueueEntry(ctx, "lane-a", "task-held"); err != nil ||
		got.State != MergeQueued || got.Seq != held.Seq || got.Reason != "" || got.Base != "" || got.Candidate != "" {
		t.Fatalf("parked exact-head attention entry must hold its row: %+v vs %+v, %v", got, held, err)
	}
	if got, err := db.MergeQueueEntry(ctx, "lane-a", "task-ok"); err != nil || got.State != MergePublishing || !got.Managed {
		t.Fatalf("publishing entry must survive prune: %+v, %v", got, err)
	}
	if got, err := db.MergeQueueEntry(ctx, "lane-a", "task-free"); err != nil || got.State != MergeQueued || got.Managed {
		t.Fatalf("unmanaged entry must survive prune: %+v, %v", got, err)
	}
	if got, err := db.MergeQueueEntry(ctx, "lane-b", "task-other"); err != nil || got.State != MergeQueued || !got.Managed {
		t.Fatalf("other-lane entry must survive prune: %+v, %v", got, err)
	}
	if err := db.PruneMergeQueue(ctx, "lane-b"); err != nil {
		t.Fatalf("prune lane-b: %v", err)
	}
	if got, err := db.MergeQueueEntry(ctx, "lane-b", "task-other"); err != nil || got.State != MergeRepair {
		t.Fatalf("pruned lane-b entry: %+v, %v", got, err)
	}
	if err := db.PruneMergeQueue(ctx, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("lane-less prune = %v, want ErrConflict", err)
	}
}

func TestMigrateV11AddsMergeQueuePreservingTasks(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "v11-mergequeue.db")
	legacy, err := open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	err = legacy.Change(ctx, func(tx *Tx) error {
		// Build the exact v11 shape by replaying the original chain rather
		// than relabeling a database built by the current schema.
		exec := func(schema string) error {
			_, err := tx.Exec(schema)
			return err
		}
		for _, migration := range []func() error{
			func() error { return exec(baseSchema) },
			func() error { return exec(migrationV2) },
			func() error { return migrateV3(tx) },
			func() error { return exec(migrationV4) },
			func() error { return exec(migrationV5) },
			func() error { return exec(migrationV6) },
			func() error { return exec(migrationV7) },
			func() error { return exec(migrationV8) },
			func() error { return migrateV9(tx) },
			func() error { return migrateV10(tx) },
			func() error { return exec(migrationV11) },
		} {
			if err := migration(); err != nil {
				return err
			}
		}
		var version int
		if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 11 {
			return err
		}
		return exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at,ci_repair_rounds)
			VALUES ('old-task','fixture/repo#1','fixture/repo',1,'existing task','queued',6,7,3)`)
	})
	closeErr := legacy.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("create v11 fixture: %v", errors.Join(err, closeErr))
	}

	db, err := Open(path, 20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("upgraded schema version = %d, %v; want %d", version, err, schemaVersion)
	}
	task, err := db.Task(ctx, "old-task")
	if err != nil || task.CIRepairRounds != 3 || task.State != Queued {
		t.Fatalf("legacy task after migration: %+v, %v", task, err)
	}
	var tables int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master
		WHERE type='table' AND name='merge_queue'`).Scan(&tables); err != nil || tables != 1 {
		t.Fatalf("merge_queue table count = %d, %v", tables, err)
	}
	// the migrated boundary is immediately usable
	entry := enqueueMerge(t, db, "lane-a", "task-1", "refs/heads/feature", "head-1")
	if entry.State != MergeQueued || entry.Managed {
		t.Fatalf("enqueue on migrated database: %+v", entry)
	}
	if entries, err := db.MergeQueueEntries(ctx, "lane-a", MergeQueued, 0); err != nil || len(entries) != 1 {
		t.Fatalf("listing on migrated database: %+v, %v", entries, err)
	}
}

func TestMergeQueueCheckDiagnosticMigrationRestartAndNewHead(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.sqlite")
	open := func() *Store {
		t.Helper()
		db, err := Open(path, 20)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	db := open()
	legacy := enqueueMerge(t, db, "lane", "legacy", "refs/heads/legacy", "old")
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{legacy}, MergeQueued, MergeRepair, "", "", "legacy cause"); err != nil {
		t.Fatal(err)
	}
	// Recreate the v23 schema with a populated repair row.
	if _, err := db.db.Exec(`ALTER TABLE merge_queue DROP COLUMN diagnostic_id; PRAGMA user_version = 23;`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	row, err := db.MergeQueueEntry(ctx, legacy.Lane, legacy.TaskID)
	if err != nil || row.Reason != "legacy cause" || row.DiagnosticID != "" || row.Seq != legacy.Seq {
		t.Fatalf("legacy repair changed during migration: %+v, %v", row, err)
	}

	seedTaskForMerge(t, db, "managed", Merging, "", "first")
	want := MergeQueueEntry{Lane: "lane", TaskID: "managed", Ref: "refs/heads/work", Head: "first", Managed: true}
	entry, err := db.EnqueueMerge(ctx, want)
	if err != nil {
		t.Fatal(err)
	}
	fabricated := entry
	fabricated.Ref = "refs/heads/stale"
	if err := db.RecordMergeQueueCheckFailure(ctx, fabricated, "cause", func() string {
		t.Fatal("stale row performed file I/O")
		return ""
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale row result: %v", err)
	}
	if err := db.RecordMergeQueueCheckFailure(ctx, entry, "cause", func() string { return "index" }); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	row, err = db.MergeQueueEntry(ctx, entry.Lane, entry.TaskID)
	if err != nil || row.Seq != entry.Seq || row.State != MergeRepair || row.DiagnosticID != "index" || row.Reason != "cause" {
		t.Fatalf("missing repair diagnostic after restart: %+v, %v", row, err)
	}
	if _, err := db.UpdateTask(ctx, entry.TaskID, Merging, func(task *Task) error {
		task.ReviewedSHA = "second"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want.Head = "second"
	next, err := db.EnqueueMerge(ctx, want)
	if err != nil || next.Seq == entry.Seq || next.DiagnosticID != "" {
		t.Fatalf("replacement row: %+v, %v", next, err)
	}
	if err := db.RecordMergeQueueCheckFailure(ctx, next, "cause", func() string { return "" }); err != nil {
		t.Fatal(err)
	}
	row, err = db.MergeQueueEntry(ctx, next.Lane, next.TaskID)
	if err != nil || row.State != MergeRepair || row.DiagnosticID != "" || row.Reason != "cause" {
		t.Fatalf("new head with unavailable file: %+v, %v", row, err)
	}

	unmanaged := enqueueMerge(t, db, "lane", "standalone", "refs/heads/work", "first")
	if err := db.RecordMergeQueueCheckFailure(ctx, unmanaged, "cause", func() string {
		t.Fatal("standalone row performed file I/O")
		return ""
	}); err != nil {
		t.Fatal(err)
	}
}

func TestMergeQueueEligibleEntriesSkipParkedWithoutBlockingWindow(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t, 25)
	// lane order: parked exact-head attention, an authorized merging task,
	// an unmanaged row, another authorized merging task, a stale parked
	// head, and a plain queued task with a foreign resume state
	seedTaskForMerge(t, db, "task-held", ReadyToMerge, "", "m-held")
	seedTaskForMerge(t, db, "task-go1", Merging, "", "m-go1")
	seedTaskForMerge(t, db, "task-go2", Merging, "", "m-go2")
	seedTaskForMerge(t, db, "task-stale", ReadyToMerge, "", "m-later")
	seedTaskForMerge(t, db, "task-idle", Queued, Running, "m-idle")
	enqueue := func(id, head string, managed bool) {
		t.Helper()
		entry := MergeQueueEntry{
			Lane: "lane-a", TaskID: id, Ref: "refs/heads/feature", Head: head, Managed: managed,
		}
		if _, err := db.EnqueueMerge(ctx, entry); err != nil {
			t.Fatalf("enqueue %s: %v", id, err)
		}
	}
	enqueue("task-held", "m-held", true)
	enqueue("task-go1", "m-go1", true)
	enqueue("task-free", "m-free", false)
	enqueue("task-go2", "m-go2", true)
	enqueue("task-stale", "m-stale", true)
	enqueue("task-idle", "m-idle", true)

	eligible, err := db.MergeQueueEligibleEntries(ctx, "lane-a", 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"task-go1", "task-free", "task-go2"}
	if len(eligible) != len(want) {
		t.Fatalf("eligible entries = %d, want %d: %+v", len(eligible), len(want), eligible)
	}
	for i, id := range want {
		if eligible[i].TaskID != id || eligible[i].State != MergeQueued {
			t.Fatalf("eligible[%d] = %+v, want %s", i, eligible[i], id)
		}
	}
	// the parked head cannot consume window capacity: a limit of one still
	// returns the first eligible candidate behind it
	one, err := db.MergeQueueEligibleEntries(ctx, "lane-a", 1)
	if err != nil || len(one) != 1 || one[0].TaskID != "task-go1" {
		t.Fatalf("window of one must reach past the parked head: %+v, %v", one, err)
	}
	if _, err := db.MergeQueueEligibleEntries(ctx, "lane-a", -1); !errors.Is(err, ErrConflict) {
		t.Fatalf("negative eligible limit = %v, want ErrConflict", err)
	}
	if _, err := db.MergeQueueEligibleEntries(ctx, "", 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("lane-less eligible listing = %v, want ErrConflict", err)
	}
	// the held row itself is untouched by eligibility and still queued
	all, err := db.MergeQueueEntries(ctx, "lane-a", MergeQueued, 0)
	if err != nil || len(all) != 6 || all[0].TaskID != "task-held" || !all[0].Managed {
		t.Fatalf("held row must stay queued in the lane: %+v, %v", all, err)
	}
	if err := db.PruneMergeQueue(ctx, "lane-a"); err != nil {
		t.Fatalf("prune: %v", err)
	}
	for _, id := range []string{"task-stale", "task-idle"} {
		got, err := db.MergeQueueEntry(ctx, "lane-a", id)
		if err != nil || got.State != MergeRepair {
			t.Fatalf("prune must repair %s: %+v, %v", id, got, err)
		}
	}
	if got, err := db.MergeQueueEntry(ctx, "lane-a", "task-held"); err != nil || got.State != MergeQueued {
		t.Fatalf("held row must survive prune: %+v, %v", got, err)
	}
}

// A task parked on a durable external wait holds its lane entry but
// authorizes nothing: eligibility skips it, the claim refuses it as a wait
// — never a revocation — mixed batches roll back whole, pruning keeps it,
// and the replay classification names the exact shape.
func TestMergeQueueExternalWaitDoesNotAuthorizeClaim(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t, 25)
	seedTaskForMerge(t, db, "task-wait", Queued, Merging, "m-wait")
	seedTaskForMerge(t, db, "task-peer", Merging, "", "m-peer")
	waiting, err := db.EnqueueMerge(ctx, MergeQueueEntry{
		Lane: "lane-a", TaskID: "task-wait", Ref: "refs/heads/feature", Head: "m-wait", Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	peer, err := db.EnqueueMerge(ctx, MergeQueueEntry{
		Lane: "lane-a", TaskID: "task-peer", Ref: "refs/heads/feature", Head: "m-peer", Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	parkMergeTask(t, db, "task-wait")

	// eligibility excludes only the parked entry: the peer stays a candidate
	// and the parked row cannot consume window capacity
	ready, err := db.MergeQueueEligibleEntries(ctx, "lane-a", 0)
	if err != nil || len(ready) != 1 || ready[0].TaskID != "task-peer" {
		t.Fatalf("eligible entries with a parked wait: %+v, %v", ready, err)
	}
	one, err := db.MergeQueueEligibleEntries(ctx, "lane-a", 1)
	if err != nil || len(one) != 1 || one[0].TaskID != "task-peer" {
		t.Fatalf("window of one must reach the peer past the parked entry: %+v, %v", one, err)
	}

	// the parked entry refuses its own claim as a wait, wrapping ErrConflict
	// so existing conflict handling still observes it
	err = db.SetMergeQueueState(ctx, []MergeQueueEntry{waiting}, MergeQueued, MergePublishing, "b", "c", "")
	if !errors.Is(err, ErrMergeQueueWaiting) || !errors.Is(err, ErrConflict) {
		t.Fatalf("parked external wait claim = %v, want ErrMergeQueueWaiting wrapping ErrConflict", err)
	}
	if strings.Contains(err.Error(), "no longer authorizes") {
		t.Fatalf("a wait must not be reported as a lost authorization: %v", err)
	}
	// a mixed batch rolls back whole: the peer stays queued with it
	err = db.SetMergeQueueState(ctx, []MergeQueueEntry{waiting, peer}, MergeQueued, MergePublishing, "b", "c", "")
	if !errors.Is(err, ErrMergeQueueWaiting) {
		t.Fatalf("mixed batch with a parked wait = %v, want ErrMergeQueueWaiting", err)
	}
	queued, err := db.MergeQueueEntries(ctx, "lane-a", MergeQueued, 0)
	if err != nil || len(queued) != 2 {
		t.Fatalf("refused claims must leave both rows queued: %+v, %v", queued, err)
	}

	// the replay classification names the waiting task and no revoked one
	waiting, err = db.MergeQueueEntry(ctx, "lane-a", "task-wait")
	if err != nil {
		t.Fatal(err)
	}
	gotWaiting, gotRevoked, err := db.AuthorizeMergeQueuePublish(ctx, []MergeQueueEntry{waiting, peer})
	if err != nil || len(gotWaiting) != 1 || gotWaiting[0] != "task-wait" || len(gotRevoked) != 0 {
		t.Fatalf("replay classification: waiting=%v revoked=%v err=%v", gotWaiting, gotRevoked, err)
	}

	// a lost authorization wins the mixed report over the wait
	if err := db.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`UPDATE tasks SET reviewed_sha='moved-on' WHERE id='task-peer'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	gotWaiting, gotRevoked, err = db.AuthorizeMergeQueuePublish(ctx, []MergeQueueEntry{waiting, peer})
	if err != nil || len(gotRevoked) != 1 || gotRevoked[0] != "task-peer" || len(gotWaiting) != 1 {
		t.Fatalf("mixed classification must keep both lists: waiting=%v revoked=%v err=%v", gotWaiting, gotRevoked, err)
	}
	err = db.SetMergeQueueState(ctx, []MergeQueueEntry{waiting, peer}, MergeQueued, MergePublishing, "b", "c", "")
	if !errors.Is(err, ErrConflict) || errors.Is(err, ErrMergeQueueWaiting) {
		t.Fatalf("mixed claim must report the lost authorization, not the wait: %v", err)
	}
	if !strings.Contains(err.Error(), "no longer authorizes") {
		t.Fatalf("lost authorization must be named: %v", err)
	}

	// unclaiming the peer's earlier staged rows is not needed: the refused
	// batch never left queued. Prune holds the parked wait and repairs the
	// genuinely revoked peer.
	if err := db.PruneMergeQueue(ctx, "lane-a"); err != nil {
		t.Fatalf("prune: %v", err)
	}
	held, err := db.MergeQueueEntry(ctx, "lane-a", "task-wait")
	if err != nil || held.State != MergeQueued || held.Seq != waiting.Seq || held.Reason != "" {
		t.Fatalf("prune must hold the parked external wait: %+v vs %+v, %v", held, waiting, err)
	}
	repair, err := db.MergeQueueEntry(ctx, "lane-a", "task-peer")
	if err != nil || repair.State != MergeRepair || !repair.AuthorizationRevoked() {
		t.Fatalf("prune must repair the revoked peer: %+v, %v", repair, err)
	}
}

// A reclaimed external wait authorizes again: admission cleared the overlay,
// so the claim proceeds and the batch classification sees an authorized
// task, without touching the retained WaitEpisode.
func TestMergeQueueReclaimedExternalWaitAuthorizesAgain(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t, 25)
	// the scheduler's merge pass scans repos through their discovery cursors
	if _, err := db.GetOrStartCursor(ctx, "mq/repo", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	seedTaskForMerge(t, db, "task-wait", Queued, Merging, "m-wait")
	entry, err := db.EnqueueMerge(ctx, MergeQueueEntry{
		Lane: "lane-a", TaskID: "task-wait", Ref: "refs/heads/feature", Head: "m-wait", Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	parkMergeTask(t, db, "task-wait")

	// the retry-now control makes the wait due and the scheduler claim
	// consumes the overlay and the due stamp, keeping the episode
	if _, err := db.RetryExternalWait(ctx, "task-wait", time.Now().UTC()); err != nil {
		t.Fatalf("retry now: %v", err)
	}
	claimed, ok, err := db.Claim(ctx, 4, []string{"mq/repo"})
	if err != nil || !ok || claimed.ID != "task-wait" {
		t.Fatalf("due wait claim: %+v %t (%v)", claimed, ok, err)
	}
	if claimed.State != Merging || claimed.ExternalWait != nil || claimed.WaitDue != (time.Time{}) {
		t.Fatalf("claimed task must be active without the overlay: %+v", claimed)
	}
	if claimed.WaitEpisode == nil {
		t.Fatalf("the wait episode must survive the claim for escalation")
	}

	// the same entry authorizes the claim again on the original sequence
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{entry}, MergeQueued, MergePublishing, "b", "c", ""); err != nil {
		t.Fatalf("reclaimed task must authorize the claim: %v", err)
	}
	got, err := db.MergeQueueEntry(ctx, "lane-a", "task-wait")
	if err != nil || got.State != MergePublishing || got.Seq != entry.Seq {
		t.Fatalf("claimed entry: %+v vs %+v, %v", got, entry, err)
	}
	waiting, revoked, err := db.AuthorizeMergeQueuePublish(ctx, []MergeQueueEntry{got})
	if err != nil || len(waiting) != 0 || len(revoked) != 0 {
		t.Fatalf("reclaimed batch classification: waiting=%v revoked=%v err=%v", waiting, revoked, err)
	}
}

// A cancelled parked task loses its hold: prune repairs the entry with the
// revocation reason, and the replay classification reports the loss.
func TestMergeQueueCancelledWaitPrunesAndRevokes(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t, 25)
	seedTaskForMerge(t, db, "task-wait", Queued, Merging, "m-wait")
	entry, err := db.EnqueueMerge(ctx, MergeQueueEntry{
		Lane: "lane-a", TaskID: "task-wait", Ref: "refs/heads/feature", Head: "m-wait", Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	parkMergeTask(t, db, "task-wait")
	if err := db.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`UPDATE tasks SET state='cancelled' WHERE id='task-wait'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.PruneMergeQueue(ctx, "lane-a"); err != nil {
		t.Fatalf("prune: %v", err)
	}
	got, err := db.MergeQueueEntry(ctx, "lane-a", "task-wait")
	if err != nil || got.State != MergeRepair || !got.AuthorizationRevoked() || got.Seq != entry.Seq {
		t.Fatalf("cancelled wait must prune to a revocation: %+v vs %+v, %v", got, entry, err)
	}
	waiting, revoked, err := db.AuthorizeMergeQueuePublish(ctx, []MergeQueueEntry{got})
	if err != nil || len(waiting) != 0 || len(revoked) != 1 || revoked[0] != "task-wait" {
		t.Fatalf("cancelled task classification: waiting=%v revoked=%v err=%v", waiting, revoked, err)
	}
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{got}, MergeQueued, MergePublishing, "b", "c", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("terminal repair must not claim: %v", err)
	}
}

// A peer-wait member — parked on a lane blockage, not a new external
// failure — retains its authorization for the exact recorded publishing
// batch only: eligibility and fresh claims still refuse it, the recorded
// batch classification lists neither it nor a real external waiter as
// retained-vs-blocked confusion, and an ordinary failure re-park blocks
// again while a cancellation revokes.
func TestMergeQueuePeerWaitRetainsAuthorizationForRecordedBatchOnly(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t, 25)
	seedTaskForMerge(t, db, "task-own", Queued, Merging, "m-own")
	seedTaskForMerge(t, db, "task-peer", Queued, Merging, "m-peer")
	own, err := db.EnqueueMerge(ctx, MergeQueueEntry{
		Lane: "lane-a", TaskID: "task-own", Ref: "refs/heads/feature", Head: "m-own", Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	peerEntry, err := db.EnqueueMerge(ctx, MergeQueueEntry{
		Lane: "lane-a", TaskID: "task-peer", Ref: "refs/heads/feature", Head: "m-peer", Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	parkMergeTask(t, db, "task-own")
	// the peer parks on the lane blockage with the marker set
	expected, err := db.Task(ctx, "task-peer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ParkExternalWait(ctx, expected, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "merge queue publish waits for the parked external wait to be claimed",
		Reason:   "merge queue publish waits for the parked external wait to be claimed: task own",
		FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(time.Minute),
		ResumePhase: Merging, PeerWait: true,
	}); err != nil {
		t.Fatalf("peer park: %v", err)
	}

	// eligibility still excludes both parked members: the marker never
	// joins new queued work
	ready, err := db.MergeQueueEligibleEntries(ctx, "lane-a", 5)
	if err != nil || len(ready) != 0 {
		t.Fatalf("peer-wait entry must stay ineligible: %+v, %v", ready, err)
	}
	// a fresh claim refuses the peer-wait member like any parked member
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{peerEntry}, MergeQueued, MergePublishing, "b", "c", ""); !errors.Is(err, ErrMergeQueueWaiting) {
		t.Fatalf("peer-wait claim = %v, want ErrMergeQueueWaiting", err)
	}

	// the recorded batch keeps the peer member's authorization: only the
	// real external waiter defers the replay, and nothing is revoked
	waiting, revoked, err := db.AuthorizeMergeQueuePublish(ctx, []MergeQueueEntry{own, peerEntry})
	if err != nil || len(waiting) != 1 || waiting[0] != "task-own" || len(revoked) != 0 {
		t.Fatalf("recorded batch classification: waiting=%v revoked=%v err=%v", waiting, revoked, err)
	}

	// the next ordinary park of the peer is a genuine failure: it blocks
	// the recorded batch again
	expected, err = db.Task(ctx, "task-peer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ParkExternalWait(ctx, expected, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "merge push connection reset",
		Reason:   "merge queue push failed: connection reset",
		FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(time.Minute),
		ResumePhase: Merging,
	}); err != nil {
		t.Fatalf("ordinary re-park: %v", err)
	}
	waiting, revoked, err = db.AuthorizeMergeQueuePublish(ctx, []MergeQueueEntry{own, peerEntry})
	if err != nil || len(waiting) != 2 || len(revoked) != 0 {
		t.Fatalf("after an own failure the peer must block again: waiting=%v revoked=%v err=%v", waiting, revoked, err)
	}

	// cancelling the peer still revokes its entry
	if err := db.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`UPDATE tasks SET state='cancelled' WHERE id='task-peer'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	waiting, revoked, err = db.AuthorizeMergeQueuePublish(ctx, []MergeQueueEntry{own, peerEntry})
	if err != nil || len(waiting) != 1 || len(revoked) != 1 || revoked[0] != "task-peer" {
		t.Fatalf("cancelled peer must revoke: waiting=%v revoked=%v err=%v", waiting, revoked, err)
	}
}
