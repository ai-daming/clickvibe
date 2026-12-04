package store

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func openSchedulerFixture(t *testing.T) *Store {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "scheduler.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func seedClaimTask(t *testing.T, db *Store, repo string, number int, position time.Time) Task {
	t.Helper()
	ctx := t.Context()
	if _, err := db.GetOrStartCursor(ctx, repo, position); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, position, []Task{{
		IssueKey: repo + "#" + strconv.Itoa(number), Repo: repo, IssueNumber: number,
		State: Queued, CreatedAt: position,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	seeded, _, err := db.Tasks(ctx, Filter{Repo: repo})
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range seeded {
		if task.IssueNumber == number {
			return task
		}
	}
	t.Fatalf("task #%d was not seeded", number)
	return Task{}
}

// queueCorrelatedReply replays the committed needs_input Reviewer CI handoff
// state on a queued task: a revision bump, the correlated attention, its
// resolution and the queued reply successor with resume_state running.
func queueCorrelatedReply(t *testing.T, db *Store, task Task) {
	t.Helper()
	ctx := t.Context()
	if _, err := db.UpdateTask(ctx, task.ID, Queued, func(*Task) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if err := tx.NewReviewerCIAttention(current, "Code review GitHub CI failed.", "handoff-1"); err != nil {
			return err
		}
		attention, err := tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		return tx.ResolveAttention(attention, "control_api", "continue with the fix")
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateTask(ctx, task.ID, Queued, func(t *Task) error {
		t.ReplyText = "continue with the fix"
		t.ResumeState = Running
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestClaimExcludingCorrelatesTrackedReplyByAttentionRevision is the focused
// regression for the tracked queued correlated CI reply: with a tracked
// initial revision older than the attention revision the exact reply
// successor stays out of admission while unrelated FIFO work flows; with a
// tracked revision newer than the attention the reply predates the live
// execution and the ordinary parked-Lead reclaim stays admittable.
func TestClaimExcludingCorrelatesTrackedReplyByAttentionRevision(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := t.Context()
	now := time.Now().UTC()
	repo := "org/reply"
	replied := seedClaimTask(t, db, repo, 1, now)
	ordinary := seedClaimTask(t, db, repo, 2, now.Add(time.Second))
	queueCorrelatedReply(t, db, replied)
	// The tracked revision predates the attention revision: the exact queued
	// CI reply must stay queued at capacity one.
	task, claimed, err := db.ClaimExcluding(ctx, 1, []string{repo},
		ClaimExclusion{Tracked: map[string]int64{replied.ID: replied.Revision}})
	if err != nil || !claimed || task.ID != ordinary.ID {
		t.Fatalf("the tracked queued CI reply must stay out of admission: %+v claimed=%t %v", task, claimed, err)
	}
	current, err := db.Task(ctx, replied.ID)
	if err != nil || current.State != Queued || current.ResumeState != Running ||
		current.ReplyText != "continue with the fix" {
		t.Fatalf("the excluded reply row changed: %+v (%v)", current, err)
	}
	if attentions, aerr := db.OpenAttentions(ctx); aerr != nil || len(attentions) != 0 {
		t.Fatalf("the exclusion must not touch attention rows: %+v (%v)", attentions, aerr)
	}
	// A tracked revision newer than the attention means the reply predates
	// the live execution: the ordinary parked-Lead reclaim is admittable.
	if _, err := db.UpdateTask(ctx, ordinary.ID, Running, func(t *Task) error { t.State = Merged; return nil }); err != nil {
		t.Fatal(err)
	}
	task, claimed, err = db.ClaimExcluding(ctx, 1, []string{repo},
		ClaimExclusion{Tracked: map[string]int64{replied.ID: current.Revision}})
	if err != nil || !claimed || task.ID != replied.ID {
		t.Fatalf("the older reply must be reclaimed: %+v claimed=%t %v", task, claimed, err)
	}
}

// TestClaimExcludingSkipsDeferredMergePriority is the focused regression for
// the deferred exclusion: a deferred queued merge hand-off keeps neither
// merge priority nor a slot, while an admitted one loses nothing.
func TestClaimExcludingSkipsDeferredMergePriority(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := t.Context()
	now := time.Now().UTC()
	repo := "org/merge"
	deferredRunning := seedClaimTask(t, db, repo, 1, now)
	mergeHandoff := seedClaimTask(t, db, repo, 2, now.Add(time.Second))
	ordinary := seedClaimTask(t, db, repo, 3, now.Add(2*time.Second))
	if _, err := db.UpdateTask(ctx, deferredRunning.ID, Queued, func(t *Task) error { t.State = Running; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateTask(ctx, mergeHandoff.ID, Queued, func(t *Task) error { t.ResumeState = Merging; return nil }); err != nil {
		t.Fatal(err)
	}
	// The deferred merge hand-off keeps no merge priority: the ordinary
	// queued task is admitted while the deferred rows are skipped.
	exclude := ClaimExclusion{Deferred: map[string]bool{deferredRunning.ID: true, mergeHandoff.ID: true}}
	db.SetUnattachedRunners(1)
	if task, claimed, err := db.ClaimExcluding(ctx, 1, []string{repo}, exclude); err != nil || claimed {
		t.Fatalf("startup protection allowed a claim: %+v claimed=%t %v", task, claimed, err)
	}
	db.SetUnattachedRunners(0)
	task, claimed, err := db.ClaimExcluding(ctx, 1, []string{repo}, exclude)
	if err != nil || !claimed || task.ID != ordinary.ID {
		t.Fatalf("the deferred merge hand-off must keep no merge priority: %+v claimed=%t %v", task, claimed, err)
	}
	// A merge hand-off without the deferred marker keeps its priority and its
	// admission converts the row exactly like the plain claim.
	if _, err := db.UpdateTask(ctx, ordinary.ID, Running, func(t *Task) error { t.State = Merged; return nil }); err != nil {
		t.Fatal(err)
	}
	task, claimed, err = db.ClaimExcluding(ctx, 1, []string{repo},
		ClaimExclusion{Deferred: map[string]bool{deferredRunning.ID: true}})
	if err != nil || !claimed || task.ID != mergeHandoff.ID || task.State != Merging || task.ResumeState != "" {
		t.Fatalf("the admitted merge hand-off lost its priority: %+v claimed=%t %v", task, claimed, err)
	}
}
