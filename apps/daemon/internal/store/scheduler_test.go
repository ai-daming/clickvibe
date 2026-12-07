package store

import (
	"path/filepath"
	"strconv"
	"strings"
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

// TestClaimHonorsStoreTaskHold is the focused regression for the Store-owned
// synchronized task hold: a committed detached Reviewer CI handoff with an
// owed verified cleanup holds exactly its own task out of every admission —
// plain Claim and ClaimExcluding alike, including slot counts and the queued
// merge priority — irrespective of process liveness, while unrelated tasks
// stay claimable. Releasing the hold after the verified cleanup restores the
// ordinary admission, and the retained reason stays a redacted single line.
func TestClaimHonorsStoreTaskHold(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := t.Context()
	now := time.Now().UTC()
	repo := "org/hold"
	heldRunning := seedClaimTask(t, db, repo, 1, now)
	heldReply := seedClaimTask(t, db, repo, 2, now.Add(time.Second))
	heldMerge := seedClaimTask(t, db, repo, 3, now.Add(2*time.Second))
	ordinary := seedClaimTask(t, db, repo, 4, now.Add(3*time.Second))
	if _, err := db.UpdateTask(ctx, heldRunning.ID, Queued, func(t *Task) error { t.State = Running; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateTask(ctx, heldReply.ID, Queued, func(t *Task) error { t.ResumeState = Running; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateTask(ctx, heldMerge.ID, Queued, func(t *Task) error { t.ResumeState = Merging; return nil }); err != nil {
		t.Fatal(err)
	}
	const cause = "committed detached Reviewer CI handoff cleanup deferred: shim close refused: [REDACTED]"
	db.HoldTask(heldRunning.ID, cause)
	db.HoldTask(heldReply.ID, cause)
	db.HoldTask(heldMerge.ID, cause)
	// The hold is synchronized store state: the retained reason stays the
	// caller-redacted bounded single-line diagnostic with credentials
	// suppressed, and re-holding refreshes it.
	db.HoldTask(heldReply.ID, cause+" refreshed")
	for id, want := range map[string]string{
		heldRunning.ID: cause, heldReply.ID: cause + " refreshed", heldMerge.ID: cause,
	} {
		retained, held := db.TaskHold(id)
		if !held || retained != want || strings.ContainsAny(retained, "\n\r") || len(retained) > 300 {
			t.Fatalf("the retained hold reason must stay the redacted bounded single line: %q held=%t", retained, held)
		}
	}
	// Capacity one: the held running successor must keep no slot, the held
	// queued reply no candidate and the held merge hand-off no priority, so
	// the unrelated FIFO task is admitted — through plain Claim.
	task, claimed, err := db.Claim(ctx, 1, []string{repo})
	if err != nil || !claimed || task.ID != ordinary.ID {
		t.Fatalf("the held rows must keep unrelated work claimable via Claim: %+v claimed=%t %v", task, claimed, err)
	}
	if _, err := db.UpdateTask(ctx, ordinary.ID, Running, func(t *Task) error { t.State = Merged; return nil }); err != nil {
		t.Fatal(err)
	}
	// ClaimExcluding merges the hold into its deferred set inside the same
	// transaction lock. The caller's own entries are preserved verbatim: a
	// held task stays fenced even against an explicit false entry, and once
	// released the same false entry keeps it admittable instead of becoming
	// an exclusion.
	task, claimed, err = db.ClaimExcluding(ctx, 1, []string{repo},
		ClaimExclusion{Deferred: map[string]bool{heldReply.ID: false}})
	if err != nil || claimed {
		t.Fatalf("the hold must fence the reply against the caller's explicit false: %+v claimed=%t %v", task, claimed, err)
	}
	db.ReleaseTaskHold(heldReply.ID)
	if _, held := db.TaskHold(heldReply.ID); held {
		t.Fatal("the released hold must be gone")
	}
	task, claimed, err = db.ClaimExcluding(ctx, 1, []string{repo},
		ClaimExclusion{Deferred: map[string]bool{heldReply.ID: false}})
	if err != nil || !claimed || task.ID != heldReply.ID || task.State != Running || task.ResumeState != "" {
		t.Fatalf("the caller's explicit false must survive the hold merge verbatim: %+v claimed=%t %v", task, claimed, err)
	}
	if _, err := db.UpdateTask(ctx, heldReply.ID, Running, func(t *Task) error { t.State = Merged; return nil }); err != nil {
		t.Fatal(err)
	}
	// Only the verified cleanup of the merge hand-off itself restores its
	// priority; the still-held running successor keeps blocking nothing.
	db.ReleaseTaskHold(heldMerge.ID)
	task, claimed, err = db.ClaimExcluding(ctx, 1, []string{repo}, ClaimExclusion{})
	if err != nil || !claimed || task.ID != heldMerge.ID || task.State != Merging || task.ResumeState != "" {
		t.Fatalf("the released merge hand-off must regain its priority: %+v claimed=%t %v", task, claimed, err)
	}
	db.ReleaseTaskHold(heldRunning.ID)
	db.ReleaseTaskHold(heldMerge.ID)
	if _, held := db.TaskHold(heldRunning.ID); held {
		t.Fatal("the released hold must be gone")
	}
}

func TestTerminalResourcesSkipsTasksWithReviewerCleanupOwed(t *testing.T) {
	db := openTestStore(t, 100)
	ctx := t.Context()
	task := seedClaimTask(t, db, "fixture/repo", 1, time.Now().UTC())
	if _, err := db.UpdateTask(ctx, task.ID, Queued, func(current *Task) error {
		current.State = Cancelled
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	db.HoldTask(task.ID, "Reviewer cleanup pending")
	if tasks, err := db.TerminalResources(ctx); err != nil || len(tasks) != 0 {
		t.Fatalf("terminal maintenance can see a held task: %v (%v)", tasks, err)
	}

	db.ReleaseTaskHold(task.ID)
	if tasks, err := db.TerminalResources(ctx); err != nil || len(tasks) != 1 || tasks[0].ID != task.ID {
		t.Fatalf("terminal maintenance cannot see the released task: %v (%v)", tasks, err)
	}
}

func TestGitMergeQueueWaitingDoesNotConsumeDevelopmentSlot(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := t.Context()
	now := time.Now().UTC()
	repo := "org/git-queue"
	landing := seedClaimTask(t, db, repo, 1, now)
	coding := seedClaimTask(t, db, repo, 2, now.Add(time.Second))
	head := strings.Repeat("a", 40)
	landing, err := db.UpdateTask(ctx, landing.ID, landing.State, func(task *Task) error {
		task.State, task.ReviewedSHA = Merging, head
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := db.Claim(ctx, 1, []string{repo}); err != nil || claimed {
		t.Fatalf("a merging task with no queue entry still holds its slot: claimed=%t err=%v", claimed, err)
	}
	entry, err := db.EnqueueMerge(ctx, MergeQueueEntry{
		Lane: "lane", TaskID: landing.ID, Ref: "refs/heads/change", Head: head, Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetMergeQueueState(ctx, []MergeQueueEntry{entry}, MergeQueued, MergePublishing,
		strings.Repeat("b", 40), strings.Repeat("c", 40), ""); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := db.Claim(ctx, 1, []string{repo})
	if err != nil || !ok || claimed.ID != coding.ID {
		t.Fatalf("native merge queue still blocks development: task=%+v ok=%t err=%v", claimed, ok, err)
	}
}
