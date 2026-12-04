package hitl

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const testRepo = "example/project"

func fixture(t *testing.T, state string) (context.Context, *store.Store, store.Task) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, testRepo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, testRepo, now, []store.Task{{
		IssueKey: testRepo + "#6", Repo: testRepo, IssueNumber: 6, Title: "test task",
		State: state, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("fixture: %v, %v", tasks, err)
	}
	return ctx, db, tasks[0]
}

type fakeGitHub struct {
	posts     int
	comments  []github.Comment
	postError error
}

func (f *fakeGitHub) Actor(context.Context, config.Repo) (string, error) {
	return "daemon-bot", nil
}

func (f *fakeGitHub) Comments(_ context.Context, _ config.Repo, issue int) ([]github.Comment, error) {
	if issue != 6 {
		return nil, errors.New("comments requested against the wrong issue")
	}
	return append([]github.Comment(nil), f.comments...), nil
}

func (f *fakeGitHub) PostComment(_ context.Context, _ config.Repo, issue int, body string) (github.Comment, error) {
	if issue != 6 {
		return github.Comment{}, errors.New("comment posted against the wrong issue")
	}
	f.posts++
	comment := github.Comment{
		ID: 10, Author: "daemon-bot", Body: body, CreatedAt: time.Unix(1, 0).UTC(),
	}
	f.comments = append(f.comments, comment)
	return comment, f.postError
}

func repoResolver(commentFeedback bool) func(context.Context, string) (config.Repo, error) {
	return func(_ context.Context, ref string) (config.Repo, error) {
		return config.Repo{
			Repo: ref, Enabled: true, GitHubCommentFeedback: commentFeedback,
			AuthorizedResponders: []string{"maintainer", "daemon-bot"},
		}, nil
	}
}

func TestGitHubFeedbackRecoversUnknownCommentAndConsumesWhitelistedReply(t *testing.T) {
	ctx, db, task := fixture(t, store.Running)
	control := ControlAPI{Store: db}
	if err := control.Notify(ctx, store.Attention{Kind: KindNeedsInput, Prompt: "What behavior is desired?"}, task); err != nil {
		t.Fatal(err)
	}
	fake := &fakeGitHub{postError: context.DeadlineExceeded}
	poller := &Poller{
		Store: db, GitHub: fake, Resolve: repoResolver(true),
	}
	if err := poller.Tick(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first tick error = %v", err)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil || attention.ExternalRefs[commentRef] != "attempted" {
		t.Fatalf("pending comment not recorded: %+v, err = %v", attention, err)
	}

	sameSecond := fake.comments[0].CreatedAt
	fake.comments = append(fake.comments,
		github.Comment{ID: 15, Author: "Maintainer", Body: "accepted answer", CreatedAt: sameSecond},
		github.Comment{ID: 12, Author: "intruder", Body: "wrong reply", CreatedAt: sameSecond},
		github.Comment{ID: 9, Author: "Maintainer", Body: "old reply", CreatedAt: sameSecond},
		github.Comment{ID: 13, Author: "DAEMON-BOT", Body: "self-loop attempt", CreatedAt: sameSecond},
		github.Comment{ID: 14, Author: "Maintainer", Body: "stale reply\n<!-- clickvibe:attention id=999 rev=1 kind=needs_input -->", CreatedAt: sameSecond},
	)
	poller.Resolve = repoResolver(false)
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.posts != 1 || len(fake.comments) != 6 {
		t.Fatalf("unexpected number of comment writes: %d", fake.posts)
	}
	got, err := db.Task(ctx, task.ID)
	if err != nil || got.State != store.Queued || got.ReplyText != "accepted answer" {
		t.Fatalf("unexpected response: %+v, %v", got, err)
	}
	var channel, ref string
	if err := db.Change(ctx, func(tx *store.Tx) error {
		return tx.QueryRow(`SELECT resolved_by_channel,json_extract(external_refs_json,'$.github_comment')
			FROM attentions WHERE id=? AND status='resolved'`, attention.ID).Scan(&channel, &ref)
	}); err != nil || channel != ChannelGitHubComment || ref != "10" {
		t.Fatalf("missing settlement facts: channel=%q ref=%q error=%v", channel, ref, err)
	}
}

func TestGitHubAndControlAPIRaceThroughSingleAttention(t *testing.T) {
	ctx, db, task := fixture(t, store.Running)
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindNeedsInput, Prompt: "Which option?"}, task); err != nil {
		t.Fatal(err)
	}
	fake := &fakeGitHub{}
	poller := &Poller{
		Store: db, GitHub: fake, Resolve: repoResolver(false),
	}
	if err := poller.Tick(ctx); err != nil || fake.posts != 0 {
		t.Fatalf("GitHub feedback disabled: posts %d, err %v", fake.posts, err)
	}
	poller.Resolve = repoResolver(true)
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("GitHub feedback enabled: posts %d, err %v", fake.posts, err)
	}
	fake.comments = append(fake.comments, github.Comment{
		ID: 11, Author: "maintainer", Body: "github answer", CreatedAt: fake.comments[0].CreatedAt,
	})
	barrier := make(chan struct{})
	var wg sync.WaitGroup
	var apiErr, ghErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-barrier
		apiErr = db.Change(ctx, func(tx *store.Tx) error {
			_, err := Apply(ctx, tx, task.ID, "reply", ChannelControlAPI, []byte(`{"text":"api answer"}`))
			return err
		})
	}()
	go func() {
		defer wg.Done()
		<-barrier
		ghErr = poller.Tick(ctx)
	}()
	close(barrier)
	wg.Wait()
	if (apiErr != nil && !errors.Is(apiErr, store.ErrConflict)) || ghErr != nil {
		t.Fatalf("unexpected race errors: api=%v github=%v", apiErr, ghErr)
	}
	got, err := db.Task(ctx, task.ID)
	if err != nil || got.State != store.Queued || got.Revision != 3 {
		t.Fatalf("expected one advancement: %+v, %v", got, err)
	}
	if (apiErr == nil && got.ReplyText != "api answer") || (apiErr != nil && got.ReplyText != "github answer") {
		t.Fatalf("task reply does not match first transaction: answer=%q api=%v", got.ReplyText, apiErr)
	}
}

func TestGitHubFeedbackRetiresApprovalAndRequeuesTheOriginalLead(t *testing.T) {
	ctx, db, task := fixture(t, store.Reviewing)
	task, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
		task.PRNumber, task.Branch = 17, "clickvibe/issue-6"
		task.LeadSessionID, task.ReviewedSHA, task.ApprovedSHA = "lead-previous", "old-head", "old-head"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReadyToMerge, Prompt: "Approve?"}, task); err != nil {
		t.Fatal(err)
	}
	fake := &fakeGitHub{}
	poller := &Poller{Store: db, GitHub: fake, Resolve: repoResolver(true)}
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("ask for approval: %v posts=%d", err, fake.posts)
	}
	fake.comments = append(fake.comments,
		github.Comment{ID: 11, Author: "maintainer", Body: "Update the wording.", CreatedAt: fake.comments[0].CreatedAt},
		github.Comment{ID: 12, Author: "maintainer", Body: "/approve", CreatedAt: fake.comments[0].CreatedAt})
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := db.Task(ctx, task.ID)
	if err != nil || got.State != store.Queued || got.ResumeState != store.Running ||
		got.LeadSessionID != task.LeadSessionID || got.PRNumber != task.PRNumber ||
		got.Branch != task.Branch || got.ReviewedSHA != "" || got.ApprovedSHA != "" ||
		len(got.Steering) != 1 || got.Steering[0] != "Update the wording." {
		t.Fatalf("unexpected rework: %+v err=%v", got, err)
	}
	if _, err := db.OpenAttention(ctx, got.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("old approval attention is still active: %v", err)
	}
}

func TestRecoveryRetainsIndeterminateWriteForReconciliation(t *testing.T) {
	const prompt = "合并阶段暂停，需要核对：GitHub merge failed: connection reset"
	for _, action := range []string{"resume", "resolve_unmerged"} {
		ctx, db, task := fixture(t, store.Merging)
		task, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
			task.PendingEffect = "merge:expected-head"
			task.ReviewedSHA, task.ApprovedSHA = "expected-head", "expected-head"
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReconcileRequired, Prompt: prompt}, task); err != nil {
			t.Fatal(err)
		}
		// The production entry path seeds the paused reason on the task row.
		if seeded, err := db.Task(ctx, task.ID); err != nil || seeded.ReconcileReason != prompt {
			t.Fatalf("reconcile reason was not seeded: %+v err=%v", seeded, err)
		}
		attention, err := db.OpenAttention(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		var updated store.Task
		if err := db.Change(ctx, func(tx *store.Tx) error {
			var err error
			updated, err = Apply(ctx, tx, task.ID, action, ChannelControlAPI, nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if updated.State != store.Queued || updated.ResumeState != store.Merging ||
			updated.PendingEffect != "merge:expected-head" || updated.ReconcileAction != action ||
			updated.ApprovedSHA != "expected-head" {
			t.Fatalf("lost recovery evidence: %+v", updated)
		}
		if updated.ReconcileReason != "" {
			t.Fatalf("%s left a stale reconcile reason: %q", action, updated.ReconcileReason)
		}
		// SQLite read-back: the tasks row must not surface the stale reason
		// while the pending merge and the chosen reconcile action survive.
		got, err := db.Task(ctx, task.ID)
		if err != nil || got.State != store.Queued || got.ReconcileReason != "" ||
			got.ReconcileAction != action || got.ResumeState != store.Merging ||
			got.PendingEffect != "merge:expected-head" {
			t.Fatalf("unexpected read-back after %s: %+v err=%v", action, got, err)
		}
		// The historical attention keeps the original prompt for audit.
		if _, err := db.OpenAttention(ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("reconcile attention is still open: %v", err)
		}
		var status, attentionPrompt, response, channel string
		if err := db.Change(ctx, func(tx *store.Tx) error {
			return tx.QueryRow(`SELECT status,prompt_text,response_text,resolved_by_channel
				FROM attentions WHERE id=?`, attention.ID).Scan(&status, &attentionPrompt, &response, &channel)
		}); err != nil {
			t.Fatal(err)
		}
		if status != "resolved" || attentionPrompt != prompt || response != action || channel != ChannelControlAPI {
			t.Fatalf("attention audit trail after %s: status=%q prompt=%q response=%q channel=%q",
				action, status, attentionPrompt, response, channel)
		}
	}
}

func TestManualCancelClearsReconcileBookkeepingAndKeepsGuards(t *testing.T) {
	const prompt = "The daemon stopped during push:abc123. Check the remote result before resolving this task."
	seed := func(t *testing.T) (context.Context, *store.Store, store.Task, store.Attention) {
		t.Helper()
		ctx, db, task := fixture(t, store.Running)
		// Residue from an interrupted recovery: a prior resolve_unmerged left
		// the durable push effect and its selected action on the task.
		task, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
			task.PendingEffect = "push:abc123"
			task.ReconcileAction = "resolve_unmerged"
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReconcileRequired, Prompt: prompt}, task); err != nil {
			t.Fatal(err)
		}
		if seeded, err := db.Task(ctx, task.ID); err != nil || seeded.State != store.Reconcile ||
			seeded.ReconcileReason != prompt || seeded.ReconcileAction != "resolve_unmerged" ||
			seeded.PendingEffect != "push:abc123" {
			t.Fatalf("reconcile evidence was not seeded: %+v err=%v", seeded, err)
		}
		attention, err := db.OpenAttention(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		return ctx, db, task, attention
	}
	applyCancel := func(ctx context.Context, db *store.Store, id string) error {
		return db.Change(ctx, func(tx *store.Tx) error {
			_, err := Apply(ctx, tx, id, "cancel", ChannelControlAPI, nil)
			return err
		})
	}

	ctx, db, task, attention := seed(t)
	// A rejected transition (unreconciled prior run) must leave the task row
	// and the open attention untouched, keeping the current pause reason.
	run, err := db.StartLoggedRun(ctx, store.Run{TaskID: task.ID, Stage: "running", Role: "worker"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := applyCancel(ctx, db, task.ID); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("cancel with an unreconciled run should conflict: %v", err)
	}
	got, err := db.Task(ctx, task.ID)
	if err != nil || got.State != store.Reconcile || got.ReconcileReason != prompt ||
		got.ReconcileAction != "resolve_unmerged" || got.PendingEffect != "push:abc123" {
		t.Fatalf("rejected cancel must preserve the reason: %+v err=%v", got, err)
	}
	if open, err := db.OpenAttention(ctx, task.ID); err != nil || open.ID != attention.ID || open.Prompt != prompt {
		t.Fatalf("rejected cancel must keep the attention open: %+v err=%v", open, err)
	}

	// Once the run is reconciled, cancellation clears both fields in the same
	// transaction while the durable effect evidence stays untouched.
	run.Status = "interrupted"
	run.Summary = "Previous execution process is no longer running"
	if err := db.FinishRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := applyCancel(ctx, db, task.ID); err != nil {
		t.Fatal(err)
	}
	got, err = db.Task(ctx, task.ID)
	if err != nil || got.State != store.Cancelled || got.ReconcileReason != "" ||
		got.ReconcileAction != "" || got.PendingEffect != "push:abc123" {
		t.Fatalf("cancel did not clear reconciliation bookkeeping: %+v err=%v", got, err)
	}
	if _, err := db.OpenAttention(ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("reconcile attention is still open: %v", err)
	}
	var status, attentionPrompt string
	if err := db.Change(ctx, func(tx *store.Tx) error {
		return tx.QueryRow(`SELECT status,prompt_text FROM attentions WHERE id=?`, attention.ID).
			Scan(&status, &attentionPrompt)
	}); err != nil {
		t.Fatal(err)
	}
	if status != "resolved" || attentionPrompt != prompt {
		t.Fatalf("attention audit trail after cancel: status=%q prompt=%q", status, attentionPrompt)
	}
}

// A human reply that sends a needs_input task back to Running (directly or
// through the queued/resume mechanism) starts the consecutive design-trip
// streak over, while the review report and round budget stay untouched.
func TestNeedsInputReplyRunningClearsConsecutiveDesignTrips(t *testing.T) {
	apply := func(t *testing.T, db *store.Store, ctx context.Context, id, action, raw string) store.Task {
		t.Helper()
		var got store.Task
		if err := db.Change(ctx, func(tx *store.Tx) error {
			var err error
			got, err = Apply(ctx, tx, id, action, ChannelControlAPI, []byte(raw))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	seedTrip := func(t *testing.T, db *store.Store, ctx context.Context, task store.Task) store.Task {
		t.Helper()
		updated, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
			task.ConsecutiveDesignTrips = 2
			task.ReviewRounds = 2
			task.ReviewReport = "second design trip"
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return updated
	}

	// Reply with an empty resume state resumes via queued -> running: the
	// design-trip streak clears, the review evidence and budget survive.
	ctx, db, task := fixture(t, store.NeedsInput)
	task = seedTrip(t, db, ctx, task)
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindNeedsInput, Prompt: "Design reset required."}, task); err != nil {
		t.Fatal(err)
	}
	got := apply(t, db, ctx, task.ID, "reply", `{"text":"redesign the module boundary"}`)
	if got.ConsecutiveDesignTrips != 0 || got.State != store.Queued || got.ResumeState != store.Running {
		t.Fatalf("needs_input reply running did not clear the design-trip streak: %+v", got)
	}
	if got.ReviewRounds != 2 || got.ReviewReport != "second design trip" {
		t.Fatalf("needs_input reply lost review report or rounds: %+v", got)
	}

	// Defensive coverage: the runner zeroes the streak when it records a
	// review WAIT pause, so a live NeedsInput/Reviewing record would carry a
	// zero streak. This deliberately seeds a nonzero streak to verify that a
	// reply resuming into Reviewing itself never clears it.
	ctx, db, task = fixture(t, store.NeedsInput)
	task = seedTrip(t, db, ctx, task)
	if _, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
		task.ResumeState = store.Reviewing
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindNeedsInput, Prompt: "External blocker on review."}, task); err != nil {
		t.Fatal(err)
	}
	got = apply(t, db, ctx, task.ID, "reply", `{"text":"credentials rotated"}`)
	if got.ConsecutiveDesignTrips != 2 || got.State != store.Queued || got.ResumeState != store.Reviewing {
		t.Fatalf("review resume must not clear the design-trip streak: %+v", got)
	}

	// approve_merge is not human recovery: the streak is untouched.
	ctx, db, task = fixture(t, store.ReadyToMerge)
	task = seedTrip(t, db, ctx, task)
	if _, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
		task.PRNumber, task.ReviewedSHA = 6, "approved-head"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReadyToMerge, Prompt: "Approve merge?"}, task); err != nil {
		t.Fatal(err)
	}
	got = apply(t, db, ctx, task.ID, "approve_merge", "")
	if got.ConsecutiveDesignTrips != 2 || got.ResumeState != store.Merging {
		t.Fatalf("approve_merge must not clear the design-trip streak: %+v", got)
	}

	// steer does not touch the streak either.
	ctx, db, task = fixture(t, store.Running)
	task = seedTrip(t, db, ctx, task)
	got = apply(t, db, ctx, task.ID, "steer", `{"text":"prefer the smaller diff"}`)
	if got.ConsecutiveDesignTrips != 2 || got.State != store.Running {
		t.Fatalf("steer must not clear the design-trip streak: %+v", got)
	}
}

func TestHumanRecoveryResetsBaseDriftRounds(t *testing.T) {
	var got store.Task
	apply := func(t *testing.T, db *store.Store, ctx context.Context, id, action, raw string) store.Task {
		t.Helper()
		var got store.Task
		if err := db.Change(ctx, func(tx *store.Tx) error {
			var err error
			got, err = Apply(ctx, tx, id, action, ChannelControlAPI, []byte(raw))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	bumpDrift := func(t *testing.T, db *store.Store, ctx context.Context, task store.Task, rounds int) store.Task {
		t.Helper()
		updated, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
			task.BaseDriftRounds = rounds
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return updated
	}

	// reply on needs_input (drift-limit pause, WAIT, review limits) is human
	// recovery: the consecutive-drift streak starts over (daemon.md §6.3).
	ctx, db, task := fixture(t, store.NeedsInput)
	task = bumpDrift(t, db, ctx, task, 3)
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindNeedsInput, Prompt: "Drift limit reached."}, task); err != nil {
		t.Fatal(err)
	}
	got = apply(t, db, ctx, task.ID, "reply", `{"text":"resync on dev and continue"}`)
	if got.BaseDriftRounds != 0 || got.State != store.Queued || got.ResumeState != store.Running ||
		got.ReplyText != "resync on dev and continue" {
		t.Fatalf("needs_input reply did not clear the drift streak: %+v", got)
	}

	// approve_merge keeps the counter: it is not recovery from drift, clearing
	// happens only on the actual merge.
	ctx, db, task = fixture(t, store.ReadyToMerge)
	task = bumpDrift(t, db, ctx, task, 2)
	if _, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
		task.PRNumber, task.ReviewedSHA = 6, "approved-head"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReadyToMerge, Prompt: "Approve merge?"}, task); err != nil {
		t.Fatal(err)
	}
	got = apply(t, db, ctx, task.ID, "approve_merge", "")
	if got.BaseDriftRounds != 2 || got.State != store.Queued || got.ResumeState != store.Merging ||
		got.ApprovedSHA != "approved-head" {
		t.Fatalf("approve_merge must not reset the drift streak: %+v", got)
	}

	// A human rework reply from the merge queue restarts the delivery loop:
	// that is human intervention, so the streak clears.
	ctx, db, task = fixture(t, store.ReadyToMerge)
	task = bumpDrift(t, db, ctx, task, 2)
	if _, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
		task.PRNumber, task.ReviewedSHA = 6, "approved-head"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReadyToMerge, Prompt: "Approve merge?"}, task); err != nil {
		t.Fatal(err)
	}
	got = apply(t, db, ctx, task.ID, "reply", `{"text":"split the change in two"}`)
	if got.BaseDriftRounds != 0 || got.State != store.Queued || got.ResumeState != store.Running ||
		len(got.Steering) != 1 || got.ReviewedSHA != "" {
		t.Fatalf("ready_to_merge rework did not clear the drift streak: %+v", got)
	}

	// Reconcile resume/resolve_unmerged is human recovery as well: the task
	// replays its stage with the drift streak cleared.
	for _, action := range []string{"resume", "resolve_unmerged"} {
		ctx, db, task = fixture(t, store.Reconcile)
		task = bumpDrift(t, db, ctx, task, 4)
		if _, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
			task.PendingEffect = "merge:abc123"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReconcileRequired, Prompt: "Check the remote result."}, task); err != nil {
			t.Fatal(err)
		}
		got = apply(t, db, ctx, task.ID, action, "")
		if got.BaseDriftRounds != 0 || got.State != store.Queued ||
			got.ReconcileAction != action || got.ResumeState != store.Merging {
			t.Fatalf("%s did not clear the drift streak: %+v", action, got)
		}
	}
}

func TestGitHubReconcileGuidance(t *testing.T) {
	for _, tc := range []struct {
		pendingEffect, reply, action string
	}{
		{"", "/resume", "resume"},
		{"", "/retry-merge", ""},
		{"push:abc", "/cancel", "cancel"},
		{"push:abc", "/retry-merge", ""},
		{"push:abc", "/resolve-unmerged", "resolve_unmerged"},
		{"create_pr:abc", "/resume", "resume"},
		{"create_pr:abc", "/retry-merge", ""},
		{"update_pr_body:abc", "/resume", "resume"},
		{"update_pr_body:abc", "/retry-merge", ""},
		{"merge:abc", "/retry-merge", "resolve_unmerged"},
		{"merge:abc", "/resolve-unmerged", "resolve_unmerged"},
	} {
		t.Run(tc.pendingEffect+tc.reply, func(t *testing.T) {
			ctx, db, task := fixture(t, store.Running)
			task, err := db.UpdateTask(ctx, task.ID, task.State, func(current *store.Task) error {
				current.PendingEffect = tc.pendingEffect
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			const diagnosis = "Recovery required. A log mentioned resolve_unmerged before the connection reset."
			legacy := " If the remote write did not happen, use resume."
			if strings.HasPrefix(tc.pendingEffect, "merge:") {
				legacy = " If the merge did not land, use resolve_unmerged."
			}
			attention := store.Attention{Kind: KindReconcileRequired, Prompt: diagnosis + legacy}
			if err := (ControlAPI{Store: db}).Notify(ctx, attention, task); err != nil {
				t.Fatal(err)
			}
			fake := &fakeGitHub{}
			poller := &Poller{Store: db, GitHub: fake, Resolve: repoResolver(true)}
			if err := poller.Tick(ctx); err != nil || len(fake.comments) != 1 {
				t.Fatalf("failed to post reconcile comment: %v", err)
			}
			comment := fake.comments[0]
			merge := strings.HasPrefix(tc.pendingEffect, "merge:")
			if !strings.Contains(comment.Body, "/resume") || !strings.Contains(comment.Body, "/cancel") ||
				strings.Contains(comment.Body, "/retry-merge") != merge || strings.Contains(comment.Body, "/resolve-unmerged") ||
				!strings.HasPrefix(comment.Body, diagnosis+"\n\n") || strings.Contains(comment.Body, legacy) {
				t.Fatalf("invalid guidance for %q: %s", tc.pendingEffect, comment.Body)
			}
			fake.comments = append(fake.comments, github.Comment{
				ID: comment.ID + 1, Author: "maintainer", Body: tc.reply, CreatedAt: comment.CreatedAt,
			})
			if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
				t.Fatalf("failed to consume %q: posts=%d error=%v", tc.reply, fake.posts, err)
			}
			got, err := db.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.action == "" {
				if got.State != store.Reconcile || got.ReconcileAction != "" || got.PendingEffect != tc.pendingEffect ||
					got.ReconcileReason != attention.Prompt {
					t.Fatalf("unsupported reply changed the task or its stored diagnosis: %+v", got)
				}
				if _, err := db.OpenAttention(ctx, got.ID); err != nil {
					t.Fatalf("unsupported reply resolved attention: %v", err)
				}
			} else if tc.action == "cancel" {
				if got.State != store.Cancelled || got.PendingEffect != tc.pendingEffect || got.ReconcileAction != "" {
					t.Fatalf("cancel did not stop the task with its recorded effect: %+v", got)
				}
			} else if got.State != store.Queued || got.ReconcileAction != tc.action || got.PendingEffect != tc.pendingEffect {
				t.Fatalf("reply %q did not persist %q: %+v", tc.reply, tc.action, got)
			}
		})
	}
}

func TestRetryMergeCommentDoesNotBecomeFeedback(t *testing.T) {
	for _, kind := range []string{KindNeedsInput, KindReadyToMerge} {
		if action := commandFor(kind, "", "/retry-merge"); action != "" {
			t.Errorf("%s converted /retry-merge to %q", kind, action)
		}
	}
}
