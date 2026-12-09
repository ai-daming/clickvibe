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

func TestLeadWaitSavesInvalidateChangedOperation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Task)
	}{
		{"pending effect", func(task *Task) { task.PendingEffect = "push:fixture" }},
		{"recovery action", func(task *Task) { task.ReconcileAction = "resume" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := openSchedulerFixture(t)
			task := seedClaimTask(t, db, "org/wait", 1, time.Now())
			claim, ok, err := db.Claim(ctx, 1, []string{task.Repo})
			if err != nil || !ok {
				t.Fatalf("claim: %t (%v)", ok, err)
			}
			if err := db.Change(ctx, func(tx *Tx) error {
				waiting := claim
				waiting.State, waiting.ResumeState = NeedsInput, Running
				tc.change(&waiting)
				if err := tx.SaveLeadWait(&waiting); err != nil {
					return err
				}
				if waiting.ExecutionGeneration != claim.ExecutionGeneration+1 {
					t.Fatalf("operation change during wait reused generation %d", waiting.ExecutionGeneration)
				}
				worker := Actor{ID: task.ID + ":worker:fixture", TaskID: task.ID, Role: "worker"}
				if err := tx.CreateActor(&worker); err != nil {
					return err
				}
				if err := tx.StartActorTurn(&ActorTurn{TaskID: task.ID, ActorID: worker.ID, TriggerKind: "initial"}, nil); err != nil {
					return err
				}
				resumed := waiting
				resumed.State, resumed.ResumeState = Running, ""
				resumed.PendingEffect, resumed.ReconcileAction = "", ""
				if err := tx.SaveRetainedWorkerReply(&resumed, HumanReply{}); err != nil {
					return err
				}
				if resumed.ExecutionGeneration != waiting.ExecutionGeneration+1 {
					t.Fatalf("operation change during reply reused generation %d", resumed.ExecutionGeneration)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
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

func TestRepoAdmissionSlotStates(t *testing.T) {
	for _, tc := range []struct {
		name    string
		state   string
		worker  bool
		holding bool
	}{
		{"running", Running, false, true},
		{"reviewing", Reviewing, false, true},
		{"merging", Merging, false, true},
		{"needs_input with running worker", NeedsInput, true, true},
		{"needs_input without worker", NeedsInput, false, false},
		{"waiting_deps", WaitingDeps, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openSchedulerFixture(t)
			ctx := t.Context()
			now := time.Now()
			const repo = "org/slots"
			holder := seedClaimTask(t, db, repo, 1, now)
			queued := seedClaimTask(t, db, repo, 2, now.Add(time.Second))
			if _, err := db.UpdateTask(ctx, holder.ID, Queued, func(task *Task) error {
				task.State = tc.state
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if tc.worker {
				if err := db.Change(ctx, func(tx *Tx) error {
					worker := Actor{ID: "worker", TaskID: holder.ID, Role: "worker", Backend: "pi"}
					if err := tx.CreateActor(&worker); err != nil {
						return err
					}
					return tx.StartActorTurn(&ActorTurn{TaskID: holder.ID, ActorID: worker.ID, TriggerKind: "initial"}, nil)
				}); err != nil {
					t.Fatal(err)
				}
			}
			task, claimed, err := db.ClaimReposExcluding(ctx, 2, []RepoAdmission{{Repo: repo, MaxActiveTasks: 1}}, ClaimExclusion{})
			if err != nil || claimed == tc.holding || (claimed && task.ID != queued.ID) {
				t.Fatalf("claim (slot held=%t): %+v, claimed=%t (%v)", tc.holding, task, claimed, err)
			}
			if tc.holding {
				if current, err := db.Task(ctx, queued.ID); err != nil || current.State != Queued {
					t.Fatalf("the capped repo's task must remain queued: %+v (%v)", current, err)
				}
			}
		})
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

func TestRepoAdmissionSkipsCappedMergeAndKeepsEligiblePriority(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := t.Context()
	now := time.Now()
	active := seedClaimTask(t, db, "org/capped", 1, now)
	cappedMerge := seedClaimTask(t, db, active.Repo, 2, now)
	coding := seedClaimTask(t, db, "org/eligible", 1, now)
	eligibleMerge := seedClaimTask(t, db, coding.Repo, 2, now.Add(time.Second))
	if _, err := db.UpdateTask(ctx, active.ID, Queued, func(task *Task) error {
		task.State = Merging
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, parked := range []Task{cappedMerge, eligibleMerge} {
		if _, err := db.UpdateTask(ctx, parked.ID, Queued, func(task *Task) error {
			task.ResumeState = Merging
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	repos := []RepoAdmission{{Repo: active.Repo, MaxActiveTasks: 1}, {Repo: coding.Repo}}
	for _, want := range []struct {
		task  Task
		state string
	}{{eligibleMerge, Merging}, {coding, Running}} {
		got, claimed, err := db.ClaimReposExcluding(ctx, 4, repos, ClaimExclusion{})
		if err != nil || !claimed || got.ID != want.task.ID || got.State != want.state {
			t.Fatalf("claim want %s in %s: got %+v, claimed=%t (%v)", want.task.IssueKey, want.state, got, claimed, err)
		}
	}
	got, err := db.Task(ctx, cappedMerge.ID)
	if err != nil || got.State != Queued || got.ResumeState != Merging {
		t.Fatalf("capped merge must remain queued for its merge handoff: %+v (%v)", got, err)
	}
}

func TestRepoAdmissionUnlimitedRespectsNodeCapacity(t *testing.T) {
	for _, repo := range []RepoAdmission{{Repo: "org/omitted"}, {Repo: "org/zero", MaxActiveTasks: 0}} {
		t.Run(repo.Repo, func(t *testing.T) {
			db := openSchedulerFixture(t)
			ctx := t.Context()
			now := time.Now()
			for i := 1; i <= 3; i++ {
				seedClaimTask(t, db, repo.Repo, i, now)
			}
			if err := db.Change(ctx, func(tx *Tx) error { return tx.SetNodeCapacity(2) }); err != nil {
				t.Fatal(err)
			}
			for i := 1; i <= 2; i++ {
				got, claimed, err := db.ClaimReposExcluding(ctx, 5, []RepoAdmission{repo}, ClaimExclusion{})
				if err != nil || !claimed || got.IssueNumber != i {
					t.Fatalf("claim want FIFO issue #%d: got %+v, claimed=%t (%v)", i, got, claimed, err)
				}
			}
			if got, claimed, err := db.ClaimReposExcluding(ctx, 5, []RepoAdmission{repo}, ClaimExclusion{}); err != nil || claimed {
				t.Fatalf("node override must block the third claim: %+v, claimed=%t (%v)", got, claimed, err)
			}
		})
	}
}

func TestRepoAdmissionWaitsForHandoffAndExcludesDeferredSlots(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := t.Context()
	now := time.Now()
	adopted := seedClaimTask(t, db, "org/adopting", 1, now)
	held := seedClaimTask(t, db, adopted.Repo, 2, now)
	deferred := seedClaimTask(t, db, adopted.Repo, 3, now)
	queued := seedClaimTask(t, db, adopted.Repo, 4, now)
	other := seedClaimTask(t, db, "org/other", 1, now)
	for _, active := range []Task{adopted, held, deferred} {
		if _, err := db.UpdateTask(ctx, active.ID, Queued, func(task *Task) error {
			task.State = Running
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	db.HoldTask(held.ID, "cleanup pending")
	repos := []RepoAdmission{{Repo: adopted.Repo, MaxActiveTasks: 1}, {Repo: other.Repo, MaxActiveTasks: 1}}
	exclude := ClaimExclusion{Deferred: map[string]bool{held.ID: false, deferred.ID: true}}
	db.SetUnattachedRunners(1)
	if got, claimed, err := db.ClaimReposExcluding(ctx, 2, repos, exclude); err != nil || claimed {
		t.Fatalf("unattached runners must pause even the free repo: %+v, claimed=%t (%v)", got, claimed, err)
	}
	db.SetUnattachedRunners(0)
	if got, claimed, err := db.ClaimReposExcluding(ctx, 2, repos, exclude); err != nil || !claimed || got.ID != other.ID {
		t.Fatalf("clearing the pause must admit the free repo: %+v, claimed=%t (%v)", got, claimed, err)
	}
	if got, claimed, err := db.ClaimReposExcluding(ctx, 3, repos, exclude); err != nil || claimed {
		t.Fatalf("the adopted slot must still cap its repo after handoff: %+v, claimed=%t (%v)", got, claimed, err)
	}
	if got, err := db.Task(ctx, queued.ID); err != nil || got.State != Queued {
		t.Fatalf("the durable adopted slot must keep its repo queued: %+v (%v)", got, err)
	}
	if _, err := db.UpdateTask(ctx, adopted.ID, Running, func(task *Task) error {
		task.State = Merged
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, claimed, err := db.ClaimReposExcluding(ctx, 2, repos, exclude); err != nil || !claimed || got.ID != queued.ID {
		t.Fatalf("held and deferred slots must stay out of both counts: %+v, claimed=%t (%v)", got, claimed, err)
	}
}

func TestRepoAdmissionSerializesConcurrentClaims(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := t.Context()
	now := time.Now()
	first := seedClaimTask(t, db, "org/concurrent", 1, now)
	second := seedClaimTask(t, db, first.Repo, 2, now)
	repos := []RepoAdmission{{Repo: first.Repo, MaxActiveTasks: 1}}
	start := make(chan struct{})
	done := make(chan bool, 4)
	for range cap(done) {
		go func() {
			<-start
			_, claimed, err := db.ClaimReposExcluding(ctx, 4, repos, ClaimExclusion{})
			if err != nil {
				t.Errorf("concurrent claim: %v", err)
			}
			done <- claimed
		}()
	}
	close(start)
	claims := 0
	for range cap(done) {
		if <-done {
			claims++
		}
	}
	if got, err := db.Task(ctx, second.ID); claims != 1 || err != nil || got.State != Queued {
		t.Fatalf("concurrent calls made %d claims, second task = %+v (%v)", claims, got, err)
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

func TestFailedFinalizationHoldRequiresExactGenerationAndNoLiveRun(t *testing.T) {
	ctx := t.Context()
	db := openSchedulerFixture(t)
	const repo = "org/hold"
	now := time.Now()
	first := seedClaimTask(t, db, repo, 1, now)
	second := seedClaimTask(t, db, repo, 2, now.Add(time.Second))
	claimed, ok, err := db.Claim(ctx, 1, []string{repo})
	if err != nil || !ok || claimed.ID != first.ID {
		t.Fatalf("first claim: %+v, %t (%v)", claimed, ok, err)
	}
	run, err := db.StartRun(ctx, Run{TaskID: first.ID, Role: "reviewer"})
	if err != nil {
		t.Fatal(err)
	}
	db.HoldFailedFinalization(claimed.ID, claimed.ExecutionGeneration)
	assertSlotHeld := func() {
		t.Helper()
		if count, err := db.ActiveCount(ctx); err != nil || count != 1 {
			t.Fatalf("expected active slot, got %d (%v)", count, err)
		}
		if _, ok, err := db.Claim(ctx, 1, []string{repo}); err != nil || ok {
			t.Fatalf("second claim while first holds its slot: %t (%v)", ok, err)
		}
	}
	assertSlotHeld()
	run.Status = "interrupted"
	if err := db.FinishRun(ctx, run); err != nil {
		t.Fatal(err)
	}

	// Metadata can still be saved after a failed pause. It belongs to the
	// same dead execution and must leave capacity available.
	current, err := db.UpdateTask(ctx, first.ID, Running, func(task *Task) error {
		task.Steering = append(task.Steering, "new revision")
		return nil
	})
	if err != nil || current.ExecutionGeneration != claimed.ExecutionGeneration {
		t.Fatalf("same-execution write: %+v (%v)", current, err)
	}
	if count, err := db.ActiveCount(ctx); err != nil || count != 0 {
		t.Fatalf("expected dead execution to release slot, got %d (%v)", count, err)
	}
	// A park and successor claim restore ordinary accounting even when
	// they return to the original phase and a stale finalizer repeats its hold.
	if _, err := db.UpdateTask(ctx, first.ID, Running, func(task *Task) error {
		task.State, task.ResumeState = Queued, Running
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	successor, ok, err := db.Claim(ctx, 1, []string{repo})
	if err != nil || !ok || successor.ID != first.ID || successor.ExecutionGeneration <= claimed.ExecutionGeneration {
		t.Fatalf("successor claim: %+v, %t (%v)", successor, ok, err)
	}
	db.HoldFailedFinalization(claimed.ID, claimed.ExecutionGeneration)
	assertSlotHeld()
	db.HoldFailedFinalization(successor.ID, successor.ExecutionGeneration)
	db.HoldFailedFinalization(claimed.ID, claimed.ExecutionGeneration)
	if next, ok, err := db.Claim(ctx, 1, []string{repo}); err != nil || !ok || next.ID != second.ID {
		t.Fatalf("second claim: %+v, %t (%v)", next, ok, err)
	}
}
