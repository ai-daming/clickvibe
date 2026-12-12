package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// Issue #454 runtime effect acceptance: the delivery writes (push,
// create_pr, update_pr_body, update_github_metadata and the merge journal's
// consent boundary) recover through the durable external wait under fully
// automatic ownership — a classed unknown-outcome failure parks through the
// real failure gate, the due Claim re-admits the task through the real
// admission path carrying the ordinary resume action, and recoverEffect
// settles the journal from the remote read-back. For the metadata journal
// the ordinary automatic replay of a write proven absent is authorized by
// the verified durable wait episode (externalWaitEpisodeRecovery); the
// explicit actions (/resume --confirm, /resolve-unmerged) keep their
// existing behavior everywhere else, including after a deterministic pause. The existing recoverEffect
// tests (TestResumeDeliveryEffects, TestPRBodyWriteReconciliation,
// TestLeadGitHubMetadata*) reach the same reconciliation only after a human
// /resume; the failure→wait→due-claim cycle they omit is exactly what this
// file drives. The frozen guards (TestGitHubMutationsDoNotRetry,
// TestMergeQueueRetriesConfirmationAfterLostPushAcknowledgement) are
// untouched: every effective remote operation stays a single write per
// attempt — a replay happens only on the next admission, after a read-back
// proves the effect absent and the existing gates pass, and the parked wait
// never carries or consumes explicit consent.

// waitableWriteErr mirrors the redacted, single-line transport evidence of
// one lost write acknowledgement or request, carrying the typed waitable
// class exactly like gitexec.ClassifyFailure does for real Git and gh stderr.
func waitableWriteErr(op string) error {
	return gitexec.WithFailureClass(fmt.Errorf("%s: connection reset by peer", op), gitexec.FailureWaitable)
}

// waitRecoveryWorktrees counts the candidate pushes and models the two
// unknown push outcomes: a lost acknowledgement after the real push landed
// on the local origin, and a lost request that never reached the remote.
type waitRecoveryWorktrees struct {
	WorktreeManager
	pushes   int
	loseAck  bool
	dropCall bool
}

func (w *waitRecoveryWorktrees) PushSHA(ctx context.Context, repo config.Repo, ws Workspace, head string) error {
	w.pushes++
	switch {
	case w.dropCall:
		return waitableWriteErr("push")
	case w.loseAck:
		if err := w.WorktreeManager.PushSHA(ctx, repo, ws, head); err != nil {
			return err
		}
		return waitableWriteErr("push")
	}
	return w.WorktreeManager.PushSHA(ctx, repo, ws, head)
}

// waitRecoveryHost adds the fault hooks for the GitHub writes and the Issue
// body projection the metadata delivery reads. Each write flavour records
// the remote mutation before (lostAck) or without (dropped) answering, so
// the read-back on the automatic recheck decides the outcome. The metadata
// client surface is completed the same way the handoff fixture does it.
type waitRecoveryHost struct {
	*strictPRHost
	issueBody string

	createTries   int
	createLostAck bool
	createDropped bool

	bodyTries   int
	bodyLostAck bool
	bodyDropped bool

	issueEditTries   int
	issueEditLostAck bool
	issueEditDropped bool
	// issueEditFail4xx models a deterministic GitHub rejection: the write
	// is refused without mutating the remote and never resolves by waiting.
	issueEditFail4xx bool

	// issueReadFailures fails the next issue reads waitably, modelling the
	// outage window in which neither the write acknowledgement nor the
	// immediate read-back could be observed.
	issueReadFailures int
}

func (h *waitRecoveryHost) CreatePR(ctx context.Context, repo config.Repo, head, title, body string) (merge.PullRequest, error) {
	h.createTries++
	if h.createDropped {
		return merge.PullRequest{}, waitableWriteErr("create candidate PR")
	}
	pr, err := h.strictPRHost.CreatePR(ctx, repo, head, title, body)
	if err != nil {
		return pr, err
	}
	if h.createLostAck {
		return merge.PullRequest{}, waitableWriteErr("create candidate PR")
	}
	return pr, nil
}

func (h *waitRecoveryHost) UpdatePRBody(_ context.Context, repo config.Repo, number int, body string) error {
	h.bodyTries++
	if h.bodyDropped {
		return waitableWriteErr("write PR body")
	}
	if err := h.strictPRHost.UpdatePRBody(context.Background(), repo, number, body); err != nil {
		return err
	}
	if h.bodyLostAck {
		return waitableWriteErr("write PR body")
	}
	return nil
}

func (h *waitRecoveryHost) GetPRMetadata(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	return h.GetPR(ctx, repo, number)
}

func (h *waitRecoveryHost) UpdatePRTitle(_ context.Context, _ config.Repo, number int, title string) error {
	if number != h.pr.Number {
		return fmt.Errorf("PR title edit targets another PR")
	}
	h.pr.Title = title
	return nil
}

func (h *waitRecoveryHost) UpdateIssueBody(_ context.Context, repo config.Repo, number int, body string) error {
	h.issueEditTries++
	if h.issueEditFail4xx {
		return gitexec.WithFailureClass(fmt.Errorf("update issue: HTTP 422: validation failed"), gitexec.FailureDeterministic)
	}
	if h.issueEditDropped || h.issueEditLostAck {
		// The immediate read-back hits the same outage window.
		h.issueReadFailures = 1
		if !h.issueEditDropped {
			h.issueBody = body
		}
		return waitableWriteErr("update issue")
	}
	h.issueBody = body
	return nil
}

func (h *waitRecoveryHost) GetIssue(ctx context.Context, repo config.Repo, key string) (discovery.Issue, error) {
	issue, err := h.strictPRHost.GetIssue(ctx, repo, key)
	if h.issueReadFailures > 0 {
		h.issueReadFailures--
		return issue, waitableWriteErr("read issue")
	}
	issue.Body = h.issueBody
	return issue, err
}

// waitRecoveryFixture reuses the strict delivery fixture — the local Git
// origin, the counting PR host and the fake Lead/reviewer sessions — with
// the two fault points the external-wait matrix needs and a pinned short
// backoff so the persisted due gate decides reclaim timing without
// wall-clock waits.
type waitRecoveryFixture struct {
	*strictFixture
	faultWorktrees *waitRecoveryWorktrees
	faultHost      *waitRecoveryHost
}

func newWaitRecoveryFixture(t *testing.T) *waitRecoveryFixture {
	f := newStrictFixture(t, "manual")
	f.engine.ExternalBackoff = func(attempt int) time.Duration {
		if attempt <= 1 {
			return 5 * time.Millisecond
		}
		return 15 * time.Millisecond
	}
	w := &waitRecoveryWorktrees{WorktreeManager: f.engine.Worktrees}
	f.engine.Worktrees = w
	h := &waitRecoveryHost{strictPRHost: f.host}
	f.engine.GitHub = h
	return &waitRecoveryFixture{strictFixture: f, faultWorktrees: w, faultHost: h}
}

// seedReply persists one resolved human reply the way the metadata handoff
// records it: the resolved attention is the write authorization the delivery
// revalidates before every replay.
func (f *waitRecoveryFixture) seedReply(t *testing.T, reply string) {
	t.Helper()
	seedReply(t, f.db, f.taskNow(), reply)
}

func (f *waitRecoveryFixture) taskNow() store.Task {
	f.t.Helper()
	task, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		f.t.Fatal(err)
	}
	return task
}

// parkOnFault drives Engine.fail for the seeded active task the way the
// owning gate does, standing in for the lost write acknowledgement whose
// remote effect the caller armed. The park is the production park: no human
// action of any kind takes part.
func (f *waitRecoveryFixture) parkOnFault(task store.Task, op string) store.Task {
	f.t.Helper()
	if err := f.engine.fail(f.ctx, task, waitableWriteErr(op)); err != nil {
		f.t.Fatalf("faulted run returned an error instead of parking: %v", err)
	}
	return f.taskNow()
}

// reclaim first proves the parked wait holds no claim while still waiting
// (when the caller has not already outlived the short pinned backoff), then
// sleeps past the persisted due instant and claims through the real
// admission path. A probe claim that admits the task proves the due gate
// opened; it is the reclaim.
func (f *waitRecoveryFixture) reclaim() store.Task {
	f.t.Helper()
	parked := f.taskNow()
	probe, ok, err := f.db.Claim(f.ctx, 1, []string{parked.Repo})
	if err != nil {
		f.t.Fatalf("claim while waiting failed: %v", err)
	}
	if ok && time.Now().Before(parked.WaitDue) {
		f.t.Fatalf("the not-yet-due wait was claimable at %s (due %s)", time.Now(), parked.WaitDue)
	}
	if ok {
		return probe
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(parked.WaitDue) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	task, ok, err := f.db.Claim(f.ctx, 1, []string{parked.Repo})
	if err != nil || !ok {
		f.t.Fatalf("the due wait was not claimable: %t %v", ok, err)
	}
	return task
}

// runRecovery runs one admitted attempt and returns the stored row.
func (f *waitRecoveryFixture) runRecovery(task store.Task) store.Task {
	f.t.Helper()
	if err := f.engine.Run(f.ctx, task); err != nil {
		f.t.Fatalf("recovery run: %v", err)
	}
	return f.taskNow()
}

func (f *waitRecoveryFixture) leadEditRows() []store.LeadGitHubEditRow {
	f.t.Helper()
	var rows []store.LeadGitHubEditRow
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		var err error
		rows, err = tx.LeadGitHubEdits(f.taskID)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return rows
}

// faultedDelivery claims the fixture's queued discovery row through the
// real admission path, records the task identity, and runs the real Lead
// delivery until the armed fault parks the task on the durable external
// wait. It returns the parked row.
func (f *waitRecoveryFixture) faultedDelivery() store.Task {
	f.t.Helper()
	task := f.claimQueued()
	f.taskID = task.ID
	if err := f.engine.Run(f.ctx, task); err != nil {
		f.t.Fatalf("faulted delivery did not park: %v", err)
	}
	return f.taskNow()
}

// confirmResume sends the literal /resume --confirm through the real HITL
// apply, citing the live reconcile attention and revision exactly like the
// control surface does, so the queued explicit confirmation is the genuine
// human authorization encoding.
func (f *waitRecoveryFixture) confirmResume(t *testing.T) {
	t.Helper()
	attention, err := f.db.OpenAttention(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	task := f.taskNow()
	payload := fmt.Sprintf(`{"text":%q,"attention_id":%d,"revision":%d}`,
		reconcile.ConfirmCommandText, attention.ID, task.Revision)
	var final store.Task
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		var err error
		final, err = hitl.Apply(f.ctx, tx, f.taskID, "resume", "control_api", []byte(payload))
		return err
	}); err != nil {
		t.Fatalf("hitl /resume --confirm: %v", err)
	}
	if final.ReconcileAction == "" || final.State != store.Queued {
		t.Fatalf("/resume --confirm did not queue the explicit recovery: state=%s action=%q",
			final.State, final.ReconcileAction)
	}
}

// requireWaitPark pins the durable parked shape of an unknown-outcome write:
// the shared park assertions, no human attention of any kind, the preserved
// pending-effect journal, and a bounded single-line reason. The resume
// action is the ordinary resume — explicit consent never rides the wait.
func requireWaitPark(f *waitRecoveryFixture, parked store.Task, phase, effect string, attempts int) {
	f.t.Helper()
	reason := ""
	if parked.ExternalWait != nil {
		reason = parked.ExternalWait.Reason
	}
	assertExternalWaitPark(f.t, parked, store.WaitClassWaitable, reason, phase, attempts)
	if parked.PendingEffect != effect {
		f.t.Fatalf("parked task lost the journaled operation: %q, want %q", parked.PendingEffect, effect)
	}
	if strings.ContainsAny(reason, "\n\r") || len([]rune(reason)) > 240 || strings.TrimSpace(reason) == "" {
		f.t.Fatalf("parked wait reason is not a bounded single-line cause: %q", reason)
	}
	if _, err := f.db.OpenAttention(f.ctx, parked.ID); !errors.Is(err, store.ErrNotFound) {
		f.t.Fatalf("the wait produced a human attention: %v", err)
	}
	requireNoConsentLeak(f.t, parked)
}

func requireNoConsentLeak(t *testing.T, task store.Task) {
	t.Helper()
	for _, marker := range []string{reconcile.ResumeConfirm, reconcile.ResolveUnmerged, "retry_merge"} {
		if strings.Contains(task.ReconcileAction, marker) {
			t.Fatalf("an explicit-consent marker %q survived the automatic journey: %q", marker, task.ReconcileAction)
		}
	}
}

// seedPushJournal prepares the durable shape a lost push acknowledgement
// leaves behind on the seeded discovery row: Running with the journaled
// push at the already-pushed candidate and the frozen baseline recorded.
func (f *waitRecoveryFixture) seedPushJournal(apply func(*store.Task)) string {
	f.t.Helper()
	head := f.commitCandidate("delivered candidate")
	f.seedMergingAdmission(func(task *store.Task) {
		task.State = store.Running
		task.Branch, task.PendingEffect = strictIssueBranch, "push:"+head
		task.ReviewedBaseSHA = f.originBase()
		if apply != nil {
			apply(task)
		}
	})
	f.taskID = f.taskNow().ID
	return head
}

// TestExternalWaitRecoversDeliveryEffects drives the three remote verdicts
// of the issue #454 write-outcome acceptance across the delivery writes
// under automatic ownership: (a) a proven landed write continues with zero
// replays, (b) a proven absent write replays exactly once behind the
// existing gates, and (c) conflicting, moved or refused evidence keeps the
// existing reconcile pause with the record intact — for the metadata
// journal the episode-backed conflict preserves the pending row, while the
// manual and legacy handback stays for every other admission.
// Every case parks through the real failure gate, re-admits through the
// real Claim, and never carries explicit consent.
func TestExternalWaitRecoversDeliveryEffects(t *testing.T) {
	t.Run("push/landed-continues-without-replay", func(t *testing.T) {
		f := newWaitRecoveryFixture(t)
		f.faultWorktrees.loseAck = true
		parked := f.faultedDelivery()
		head := reconcile.Parse(parked.PendingEffect).Identity
		requireWaitPark(f, parked, store.Running, "push:"+head, 1)

		final := f.runRecovery(f.reclaim())
		// The read-back proved the branch landed: the push never replays and
		// the delivery continues to its PR and review.
		if f.faultWorktrees.pushes != 1 {
			t.Fatalf("a proven landed push was pushed %d times, want exactly the original attempt", f.faultWorktrees.pushes)
		}
		if f.host.published != 1 || final.State != store.ReadyToMerge || final.PendingEffect != "" || final.ReconcileAction != "" {
			t.Fatalf("landed push did not continue the delivery: published=%d state=%s effect=%q action=%q",
				f.host.published, final.State, final.PendingEffect, final.ReconcileAction)
		}
		if f.host.branchHead(strictIssueBranch) != head {
			t.Fatalf("remote branch moved during recovery: %s", f.host.branchHead(strictIssueBranch))
		}
		requireNoConsentLeak(t, final)
	})

	t.Run("push/absent-replays-once-under-gates", func(t *testing.T) {
		f := newWaitRecoveryFixture(t)
		f.faultWorktrees.dropCall = true
		parked := f.faultedDelivery()
		head := reconcile.Parse(parked.PendingEffect).Identity
		requireWaitPark(f, parked, store.Running, "push:"+head, 1)

		// The outage ends before the due recheck.
		f.faultWorktrees.dropCall = false
		final := f.runRecovery(f.reclaim())
		// The read-back proved the branch absent: the gated replay is the
		// only effective write, so the branch holds exactly the candidate.
		if f.faultWorktrees.pushes != 2 {
			t.Fatalf("absent push did not replay exactly once: pushes=%d", f.faultWorktrees.pushes)
		}
		if f.host.branchHead(strictIssueBranch) != head {
			t.Fatalf("replayed push did not land the candidate: %s", f.host.branchHead(strictIssueBranch))
		}
		if f.host.published != 1 || final.State != store.ReadyToMerge || final.PendingEffect != "" {
			t.Fatalf("replayed push did not continue the delivery: published=%d state=%s effect=%q",
				f.host.published, final.State, final.PendingEffect)
		}
		requireNoConsentLeak(t, final)
	})

	t.Run("push/externally-occupied-pauses-with-journal", func(t *testing.T) {
		f := newWaitRecoveryFixture(t)
		f.faultWorktrees.loseAck = true
		parked := f.faultedDelivery()
		head := reconcile.Parse(parked.PendingEffect).Identity
		requireWaitPark(f, parked, store.Running, "push:"+head, 1)

		// A maintainer moves the branch between the park and the due recheck.
		tree := f.git(f.origin, "rev-parse", "refs/heads/main^{tree}")
		external := f.git(f.origin, "-c", "user.name=Maintainer", "-c", "user.email=maintainer@example.test",
			"commit-tree", tree, "-m", "external overwrite")
		f.git(f.origin, "update-ref", "refs/heads/"+strictIssueBranch, external, head)

		final := f.runRecovery(f.reclaim())
		// The read-back found a foreign commit on the recorded branch: the
		// existing reconcile pause keeps the journal and the remote branch
		// is never overwritten.
		if final.State != store.Reconcile || !strings.Contains(final.ReconcileReason, "different commit now occupies") ||
			final.PendingEffect != "push:"+head {
			t.Fatalf("occupied branch did not pause with its journal: state=%s reason=%q effect=%q",
				final.State, final.ReconcileReason, final.PendingEffect)
		}
		if f.faultWorktrees.pushes != 1 || f.host.branchHead(strictIssueBranch) != external {
			t.Fatalf("the conflict replayed a push or overwrote the foreign commit: pushes=%d branch=%s",
				f.faultWorktrees.pushes, f.host.branchHead(strictIssueBranch))
		}
		attention, err := f.db.OpenAttention(f.ctx, final.ID)
		if err != nil || attention.Kind != hitl.KindReconcileRequired {
			t.Fatalf("the conflict pause lost its reconcile attention: %+v (%v)", attention, err)
		}
	})

	t.Run("create_pr/landed-continues-without-replay", func(t *testing.T) {
		f := newWaitRecoveryFixture(t)
		f.faultHost.createLostAck = true
		parked := f.faultedDelivery()
		head := reconcile.Parse(parked.PendingEffect).Identity
		requireWaitPark(f, parked, store.Running, "create_pr:"+head, 1)

		final := f.runRecovery(f.reclaim())
		// FindPR proved the creation landed on the exact candidate: no
		// second create, and the body needs no repair.
		if f.faultHost.createTries != 1 {
			t.Fatalf("a proven landed creation ran %d times, want exactly the original attempt", f.faultHost.createTries)
		}
		if final.State != store.ReadyToMerge || final.PRNumber != 17 || final.PendingEffect != "" ||
			f.host.published != 1 || f.host.bodyEdits != 0 {
			t.Fatalf("landed creation did not settle: state=%s pr=%d published=%d edits=%d",
				final.State, final.PRNumber, f.host.published, f.host.bodyEdits)
		}
		requireNoConsentLeak(t, final)
	})

	t.Run("create_pr/absent-replays-once-under-gates", func(t *testing.T) {
		f := newWaitRecoveryFixture(t)
		f.faultHost.createDropped = true
		parked := f.faultedDelivery()
		head := reconcile.Parse(parked.PendingEffect).Identity
		requireWaitPark(f, parked, store.Running, "create_pr:"+head, 1)

		// The outage ends before the due recheck.
		f.faultHost.createDropped = false
		final := f.runRecovery(f.reclaim())
		// FindPR proved nothing was created: the gated replay is the only
		// effective creation.
		if f.faultHost.createTries != 2 || f.host.published != 1 {
			t.Fatalf("absent creation did not replay exactly once: tries=%d published=%d",
				f.faultHost.createTries, f.host.published)
		}
		if final.State != store.ReadyToMerge || final.PRNumber != 17 || final.PendingEffect != "" {
			t.Fatalf("replayed creation did not continue the delivery: state=%s effect=%q",
				final.State, final.PendingEffect)
		}
		requireNoConsentLeak(t, final)
	})

	// seedBodyJournal parks a task whose proven push continues into a
	// drifted PR body, arming the body-write fault the continuation hits.
	seedBodyJournal := func(t *testing.T, f *waitRecoveryFixture) string {
		t.Helper()
		head := f.seedPushJournal(func(task *store.Task) {
			task.PRNumber, task.PRURL = 17, "https://example.test/pull/17"
			task.PRBody = "## Changes\n\nReconciled body"
		})
		f.seedPR17()
		parked := f.parkOnFault(f.taskNow(), "push")
		requireWaitPark(f, parked, store.Running, "push:"+head, 1)
		return head
	}

	t.Run("update_pr_body/landed-continues-without-replay", func(t *testing.T) {
		f := newWaitRecoveryFixture(t)
		f.faultHost.bodyLostAck = true
		head := seedBodyJournal(t, f)

		// The due recheck continues the proven push into the drifted body,
		// and the body write loses its acknowledgement: attempt two parks.
		parked := f.runRecovery(f.reclaim())
		requireWaitPark(f, parked, store.Running, "update_pr_body:"+head, 2)

		// The intended body landed before the lost ack: the read-back proves
		// it and settles with zero further writes.
		final := f.runRecovery(f.reclaim())
		if f.faultHost.bodyTries != 1 {
			t.Fatalf("a proven landed body edit ran %d times, want exactly the original attempt", f.faultHost.bodyTries)
		}
		if final.State != store.ReadyToMerge || final.PendingEffect != "" || final.PRNumber != 17 {
			t.Fatalf("landed body edit did not settle: state=%s effect=%q", final.State, final.PendingEffect)
		}
		requireNoConsentLeak(t, final)
	})

	t.Run("update_pr_body/absent-replays-once-under-gates", func(t *testing.T) {
		f := newWaitRecoveryFixture(t)
		f.faultHost.bodyDropped = true
		head := seedBodyJournal(t, f)

		parked := f.runRecovery(f.reclaim())
		requireWaitPark(f, parked, store.Running, "update_pr_body:"+head, 2)

		// The outage ends before the next due recheck.
		f.faultHost.bodyDropped = false
		final := f.runRecovery(f.reclaim())
		// The read-back proved the body absent: one gated replay delivers
		// the intended content exactly once.
		if f.faultHost.bodyTries != 2 {
			t.Fatalf("absent body edit did not replay exactly once: tries=%d", f.faultHost.bodyTries)
		}
		finalTask := final
		if !deliveredBodyMatches(f.faultHost.pr.Body, buildPRBody(&finalTask)) || final.State != store.ReadyToMerge ||
			final.PendingEffect != "" {
			t.Fatalf("replayed body edit did not settle: state=%s effect=%q body=%q",
				final.State, final.PendingEffect, f.faultHost.pr.Body)
		}
		requireNoConsentLeak(t, final)
	})

	t.Run("update_pr_body/retargeted-pauses-with-journal", func(t *testing.T) {
		f := newWaitRecoveryFixture(t)
		f.faultHost.bodyDropped = true
		head := seedBodyJournal(t, f)

		parked := f.runRecovery(f.reclaim())
		requireWaitPark(f, parked, store.Running, "update_pr_body:"+head, 2)

		// A maintainer retargets the PR away from the configured base before
		// the body recheck.
		f.faultHost.pr.BaseBranch = "other"
		f.git(f.origin, "update-ref", "refs/heads/other", f.originBase())

		final := f.runRecovery(f.reclaim())
		if final.State != store.Reconcile || !strings.Contains(final.ReconcileReason, "does not match") ||
			final.PendingEffect != "update_pr_body:"+head || f.faultHost.bodyTries != 1 {
			t.Fatalf("retargeted PR did not pause with its journal: state=%s reason=%q effect=%q tries=%d",
				final.State, final.ReconcileReason, final.PendingEffect, f.faultHost.bodyTries)
		}
	})

	// seedMetadataJournal parks a task whose proven push continues into the
	// journaled issue-body delivery, with the reply authorization persisted
	// the way the metadata handoff leaves it.
	seedMetadataJournal := func(t *testing.T, f *waitRecoveryFixture) string {
		t.Helper()
		head := f.seedPushJournal(nil)
		f.faultHost.issueBody = "old body"
		f.seedReply(t, "please align the issue body")
		persistEdits(t, f.db, f.taskNow(), &leadGitHubEdits{
			AttentionID: 1,
			IssueBody:   &githubTextEdit{Expected: "old body", Desired: "new body text"},
		})
		parked := f.parkOnFault(f.taskNow(), "push")
		requireWaitPark(f, parked, store.Running, "push:"+head, 1)
		return head
	}

	t.Run("update_github_metadata/landed-continues-without-replay", func(t *testing.T) {
		f := newWaitRecoveryFixture(t)
		f.faultHost.issueEditLostAck = true
		head := seedMetadataJournal(t, f)

		// The due recheck binds the metadata journal at the proven candidate
		// and the issue write loses its acknowledgement inside an outage that
		// also swallows the immediate read-back: attempt two parks.
		parked := f.runRecovery(f.reclaim())
		requireWaitPark(f, parked, store.Running, "update_github_metadata:"+head, 2)

		// The write landed inside the outage: the recheck reads the desired
		// content, records the field done and continues the delivery with
		// zero further writes.
		final := f.runRecovery(f.reclaim())
		if f.faultHost.issueEditTries != 1 {
			t.Fatalf("a proven landed issue edit ran %d times, want exactly the original attempt", f.faultHost.issueEditTries)
		}
		if f.faultHost.issueBody != "new body text" || final.State != store.ReadyToMerge || final.PendingEffect != "" {
			t.Fatalf("landed issue edit did not settle: body=%q state=%s effect=%q",
				f.faultHost.issueBody, final.State, final.PendingEffect)
		}
		requireNoConsentLeak(t, final)
	})

	t.Run("update_github_metadata/remote-moved-pauses-with-journal", func(t *testing.T) {
		// Acceptance (c), moved evidence: the automatic recovery of the
		// exact wait pauses in the existing reconcile with the journal and
		// its pending evidence preserved and zero writes. The manual/legacy
		// handback stays: only the explicit confirm re-admits the recovery,
		// and the still-moved remote then follows the established routing
		// back to the Lead — again with zero writes.
		f := newWaitRecoveryFixture(t)
		f.faultHost.issueEditLostAck = true
		head := seedMetadataJournal(t, f)

		parked := f.runRecovery(f.reclaim())
		requireWaitPark(f, parked, store.Running, "update_github_metadata:"+head, 2)

		// A maintainer rewrites the issue body before the recheck.
		f.faultHost.issueBody = "changed by someone else"

		final := f.runRecovery(f.reclaim())
		if final.State != store.Reconcile || !strings.Contains(final.ReconcileReason, "changed on GitHub") ||
			final.PendingEffect != "update_github_metadata:"+head || f.faultHost.issueEditTries != 1 ||
			final.WaitEpisode != nil {
			t.Fatalf("the automatic conflict did not pause with its journal: state=%s reason=%q effect=%q tries=%d episode=%+v",
				final.State, final.ReconcileReason, final.PendingEffect, f.faultHost.issueEditTries, final.WaitEpisode)
		}
		if f.faultHost.issueBody != "changed by someone else" {
			t.Fatalf("the conflict delivery overwrote the foreign content: %q", f.faultHost.issueBody)
		}
		rows := f.leadEditRows()
		if len(rows) == 0 || rows[len(rows)-1].State != "pending" {
			t.Fatalf("the conflict did not preserve the pending evidence: %+v", rows)
		}
		requireNoConsentLeak(t, final)

		// The manual/legacy path is unchanged: with the episode ended by
		// the pause, only /resume --confirm re-admits, the still-moved
		// remote conflicts, and the established routing retires the plan
		// back to the Lead — never a write against the foreign content.
		f.confirmResume(t)
		routedTask := f.runRecovery(f.claimQueued())
		if f.faultHost.issueEditTries != 1 || f.faultHost.issueBody != "changed by someone else" {
			t.Fatalf("the manual handback wrote: tries=%d body=%q", f.faultHost.issueEditTries, f.faultHost.issueBody)
		}
		rows = f.leadEditRows()
		if len(rows) == 0 || rows[len(rows)-1].State == "pending" {
			t.Fatalf("the manual handback did not retire the plan: %+v", rows)
		}
		requireNoConsentLeak(t, routedTask)
	})

	t.Run("update_github_metadata/absent-replays-once-under-gates", func(t *testing.T) {
		// The fix for the gap this matrix originally reported (issue #454
		// AC 2b): a metadata write proven ABSENT replays exactly once under
		// the ordinary resume, because the admitted recovery of the same
		// recorded operation carries the verified durable wait episode.
		f := newWaitRecoveryFixture(t)
		f.faultHost.issueEditDropped = true
		head := seedMetadataJournal(t, f)

		parked := f.runRecovery(f.reclaim())
		requireWaitPark(f, parked, store.Running, "update_github_metadata:"+head, 2)

		// The outage ends before the next due recheck.
		f.faultHost.issueEditDropped = false
		final := f.runRecovery(f.reclaim())
		// The read-back proved the accepted baseline intact with the recorded
		// target digest: exactly one gated replay delivers the intended
		// content, and the delivery completes.
		if f.faultHost.issueEditTries != 2 {
			t.Fatalf("absent metadata write did not replay exactly once: tries=%d", f.faultHost.issueEditTries)
		}
		if f.faultHost.issueBody != "new body text" || final.State != store.ReadyToMerge || final.PendingEffect != "" {
			t.Fatalf("replayed issue edit did not settle: body=%q state=%s effect=%q",
				f.faultHost.issueBody, final.State, final.PendingEffect)
		}
		rows := f.leadEditRows()
		if len(rows) == 0 || rows[len(rows)-1].State != "done" {
			t.Fatalf("the replayed field was not recorded done: %+v", rows)
		}
		requireNoConsentLeak(t, final)
	})

	t.Run("update_github_metadata/read-back-outage-reparks-without-write", func(t *testing.T) {
		// Missing-evidence guard: while the journal is bound and the wait
		// episode active, a recheck that cannot read the field back waits
		// again — it neither writes nor pauses, and the episode escalates.
		f := newWaitRecoveryFixture(t)
		f.faultHost.issueEditDropped = true // the write never landed; its read-back hit the same outage
		head := seedMetadataJournal(t, f)

		parked := f.runRecovery(f.reclaim())
		requireWaitPark(f, parked, store.Running, "update_github_metadata:"+head, 2)
		if f.faultHost.issueEditTries != 1 || f.faultHost.issueBody != "old body" {
			t.Fatalf("the faulted attempt wrote: tries=%d body=%q", f.faultHost.issueEditTries, f.faultHost.issueBody)
		}

		// The next recheck hits a full read outage: the admission re-parks
		// on attempt three with the journal untouched and zero writes.
		f.faultHost.issueReadFailures = 1
		parked = f.runRecovery(f.reclaim())
		requireWaitPark(f, parked, store.Running, "update_github_metadata:"+head, 3)
		if f.faultHost.issueEditTries != 1 || f.faultHost.issueBody != "old body" {
			t.Fatalf("the outage recheck wrote: tries=%d body=%q", f.faultHost.issueEditTries, f.faultHost.issueBody)
		}

		// The outage ends: the same episode's next admission proves the
		// write absent and replays exactly once.
		f.faultHost.issueReadFailures = 0
		f.faultHost.issueEditDropped = false
		final := f.runRecovery(f.reclaim())
		if f.faultHost.issueEditTries != 2 || f.faultHost.issueBody != "new body text" || final.State != store.ReadyToMerge {
			t.Fatalf("the episode did not complete after the outage: tries=%d body=%q state=%s",
				f.faultHost.issueEditTries, f.faultHost.issueBody, final.State)
		}
		requireNoConsentLeak(t, final)
	})

	t.Run("update_github_metadata/legacy-deterministic-pause-still-requires-confirm", func(t *testing.T) {
		// Legacy/manual guard for the same gate: a deterministic rejection
		// ends the wait episode in the existing reconcile pause, and the
		// ordinary /resume of that pause still refuses to replay the bound
		// uncertain write — only /resume --confirm does. Human /resume and
		// /resume --confirm behavior outside a verified wait episode is
		// unchanged.
		f := newWaitRecoveryFixture(t)
		f.faultHost.issueEditFail4xx = true
		head := seedMetadataJournal(t, f)

		// The due recheck binds the journal, the write is rejected
		// deterministically and the task pauses with the journal intact.
		final := f.runRecovery(f.reclaim())
		if final.State != store.Reconcile || !strings.Contains(final.ReconcileReason, "422") ||
			final.PendingEffect != "update_github_metadata:"+head || f.faultHost.issueEditTries != 1 ||
			final.WaitEpisode != nil {
			t.Fatalf("the deterministic rejection did not pause and end the episode: state=%s reason=%q tries=%d episode=%+v",
				final.State, final.ReconcileReason, f.faultHost.issueEditTries, final.WaitEpisode)
		}

		// A plain /resume re-admits the recovery, but the read-back's absent
		// proof is never classified as permission: the replay is refused and
		// the task pauses again with the journal kept.
		f.hitl("resume", "/resume")
		resumed := f.claimQueued()
		f.taskID = resumed.ID
		refused := f.runRecovery(resumed)
		if refused.State != store.Reconcile || !strings.Contains(refused.ReconcileReason, "explicit recovery confirmation") ||
			refused.PendingEffect != "update_github_metadata:"+head || f.faultHost.issueEditTries != 1 {
			t.Fatalf("the ordinary resume replayed the uncertain write: state=%s reason=%q tries=%d",
				refused.State, refused.ReconcileReason, f.faultHost.issueEditTries)
		}
		requireNoConsentLeak(t, refused)

		// Only the exact explicit confirmation replays it, once, to
		// completion.
		f.confirmResume(t)
		f.faultHost.issueEditFail4xx = false
		final = f.runRecovery(f.claimQueued())
		if f.faultHost.issueEditTries != 2 || f.faultHost.issueBody != "new body text" ||
			final.State != store.ReadyToMerge || final.PendingEffect != "" {
			t.Fatalf("the explicit confirm did not replay exactly once: tries=%d body=%q state=%s effect=%q",
				f.faultHost.issueEditTries, f.faultHost.issueBody, final.State, final.PendingEffect)
		}
	})

	t.Run("merge-journal-under-automatic-resume-inspects-without-replay", func(t *testing.T) {
		// AC 3 (explicit consent belongs to humans only): the parked merge
		// journal re-enters merging through the ordinary resume and only
		// re-checks the recorded PR. A still-open PR pauses for the human;
		// no /retry-merge, /resolve-unmerged or merge PUT rides the wait.
		f := newWaitRecoveryFixture(t)
		head := f.commitCandidate("candidate")
		f.seedPR17()
		frozen := f.originBase()
		f.seedMergingAdmission(func(task *store.Task) {
			task.State = store.Merging
			task.Branch, task.PRNumber = strictIssueBranch, 17
			task.ReviewedSHA, task.ApprovedSHA, task.ReviewedBaseSHA = head, head, frozen
			task.PendingEffect = "merge:" + head
		})
		parked := f.parkOnFault(f.taskNow(), "merge")
		requireWaitPark(f, parked, store.Merging, "merge:"+head, 1)

		final := f.runRecovery(f.reclaim())
		if final.State != store.Reconcile || f.host.mergeCalls != 0 || final.PendingEffect != "merge:"+head {
			t.Fatalf("the automatic merge recheck replayed or wrote: state=%s calls=%d effect=%q",
				final.State, f.host.mergeCalls, final.PendingEffect)
		}
		if strings.Contains(final.ReconcileReason, "/") {
			t.Fatalf("the diagnostic leaks a command: %q", final.ReconcileReason)
		}
		requireNoConsentLeak(t, final)
	})
}
