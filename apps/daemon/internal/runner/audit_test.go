package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type auditCommentEndpoint func(context.Context, config.Repo, int, string) (github.Comment, error)

func (f auditCommentEndpoint) PostComment(ctx context.Context, repo config.Repo, issue int, body string) (github.Comment, error) {
	return f(ctx, repo, issue, body)
}

type auditReviewEndpoint struct {
	auditCommentEndpoint
	review func(context.Context, config.Repo, int, github.PRReviewRequest) (github.PRReviewResult, error)
}

func (f auditReviewEndpoint) PublishPRReview(ctx context.Context, repo config.Repo, pr int, req github.PRReviewRequest) (github.PRReviewResult, error) {
	return f.review(ctx, repo, pr, req)
}

type auditMergeHost struct {
	*strictPRHost
	reviewPostStarted <-chan struct{}
}

func (h auditMergeHost) MergePR(ctx context.Context, repo config.Repo, number int, head string) error {
	select {
	case <-h.reviewPostStarted:
		return h.strictPRHost.MergePR(ctx, repo, number, head)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func startRunnerAudit(t *testing.T, p *audit.Publisher) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx)
	}()
	stop := func() {
		t.Helper()
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("publisher did not stop")
		}
	}
	t.Cleanup(stop)
	return stop
}

func TestExecutionAuditAllowsMergeWhileReviewPostIsBlocked(t *testing.T) {
	f := newStrictFixture(t, "auto-if-green")
	task := f.claimQueued()
	f.taskID = task.ID
	reviewPostStarted := make(chan struct{})
	reviewPostReturned := make(chan struct{})
	reviewPosts := make(chan github.PRReviewRequest, 1)
	endpoint := auditReviewEndpoint{auditCommentEndpoint: func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
		t.Errorf("unexpected Issue post before restart: %q", body)
		return github.Comment{}, nil
	}, review: func(ctx context.Context, repo config.Repo, pr int, req github.PRReviewRequest) (github.PRReviewResult, error) {
		select {
		case <-reviewPostStarted:
			t.Error("publisher made a second POST before restart")
			return github.PRReviewResult{}, nil
		default:
		}
		defer close(reviewPostReturned)
		if repo.Repo != f.repo.Repo || pr <= 0 || req.Event != "APPROVE" {
			t.Errorf("review POST target = %s#%d, event %q", repo.Repo, pr, req.Event)
		}
		saved, err := f.db.Task(ctx, task.ID)
		if err != nil || saved.ReviewRounds != 1 || saved.PRNumber != pr || saved.ReviewedSHA != req.Head {
			t.Errorf("review POST started before commit: state=%s rounds=%d err=%v", saved.State, saved.ReviewRounds, err)
		}
		reviewPosts <- req
		close(reviewPostStarted)
		<-ctx.Done()
		return github.PRReviewResult{}, ctx.Err()
	}}
	f.engine.Guard = merge.New(auditMergeHost{f.host, reviewPostStarted})
	f.engine.Publisher = audit.NewPublisher(f.db, endpoint, f.engine.ResolveRepo, nil)
	stop := startRunnerAudit(t, f.engine.Publisher)

	if err := f.engine.Run(f.ctx, task); err != nil {
		t.Fatal(err)
	}
	final, err := f.db.Task(f.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if final.State != store.Merged || f.host.merged != 1 {
		t.Fatalf("blocked review POST held up merge: state=%s, merges=%d", final.State, f.host.merged)
	}
	if !f.host.issueClosed || f.host.issueCloseCalls != 1 {
		t.Fatalf("reviewed merge did not close the source issue once: closed=%v close calls=%d",
			f.host.issueClosed, f.host.issueCloseCalls)
	}
	select {
	case <-reviewPostReturned:
		t.Fatal("review POST returned before the merge committed")
	default:
	}
	run, err := f.engine.latestRun(f.ctx, final.ID, roleReview)
	if err != nil || run == nil {
		t.Fatalf("load actual reviewer run: %v", err)
	}
	reviewKey := fmt.Sprintf("review/run=%d", run.ID)
	if req := <-reviewPosts; req.Marker != audit.MarkerLine(final.ID, store.AuditReview, reviewKey) {
		t.Fatalf("review POST did not use run %d: %+v", run.ID, req)
	}
	stop()

	// Replay the same accepted run after the uncertain POST. The persisted
	// claim suppresses it, and the pending merge remains available to a new loop.
	mergePosts := make(chan string, 2)
	f.engine.Publisher = audit.NewPublisher(f.db, auditCommentEndpoint(func(_ context.Context, repo config.Repo, issue int, body string) (github.Comment, error) {
		if repo.Repo != f.repo.Repo || issue != 1 {
			t.Errorf("resumed POST target = %s#%d", repo.Repo, issue)
		}
		mergePosts <- body
		return github.Comment{ID: 1}, nil
	}), f.engine.ResolveRepo, nil)
	verdict, err := review.Parse(final.ReviewReport)
	if err != nil {
		t.Fatal(err)
	}
	f.engine.enqueueReview(f.ctx, final, run.ID, run.Attempt, final.ReviewedSHA, *verdict)
	mergeKey := fmt.Sprintf("merge/pr=%d:head=%s", final.PRNumber, final.ReviewedSHA)
	events, err := f.db.AuditEvents(f.ctx, 10)
	if err != nil || len(events) != 1 || events[0].Key != mergeKey {
		t.Fatalf("outbox after replay = %+v, %v; want only %s", events, err, mergeKey)
	}
	stopResumed := startRunnerAudit(t, f.engine.Publisher)
	select {
	case body := <-mergePosts:
		if !strings.HasSuffix(strings.TrimSpace(body), audit.MarkerLine(final.ID, store.AuditMerge, mergeKey)) ||
			!strings.Contains(body, "If the issue is open, close it once you accept the delivery") ||
			!strings.Contains(body, "leave it open if the problem persists") ||
			!strings.Contains(body, "If the issue is already closed, reopen it if the problem persists") {
			t.Fatal("resumed POST did not identify the verified merge and give the conditional acceptance reminder")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("resumed publisher did not POST pending merge")
	}
	stopResumed()
	if len(mergePosts) != 0 {
		t.Fatalf("resumed publisher duplicated POSTs: %d extra", len(mergePosts))
	}
}

func TestExecutionAuditSkipsReviewRejectedByFinalCIGate(t *testing.T) {
	f := newStrictFixture(t, "auto-if-green")
	f.repo.Enabled = true
	f.engine.Publisher = audit.NewPublisher(f.db, nil, f.engine.ResolveRepo, nil)
	agent := f.engine.Agent
	f.engine.Agent = fakeRole(func(ctx context.Context, req AgentRequest, hooks Hooks) (Result, error) {
		result, err := agent.Run(ctx, req, hooks)
		if req.Role.Backend == "claude" {
			events, queryErr := f.db.AuditEvents(ctx, 10)
			if queryErr != nil || len(events) != 0 {
				t.Errorf("outbox before acceptance = %+v, %v", events, queryErr)
			}
			f.host.pr.ChecksGreen = false
		}
		return result, err
	})
	final := f.dispatch()
	attention, err := f.db.OpenAttention(f.ctx, final.ID)
	if err != nil || final.State != store.NeedsInput || final.ResumeState != store.Running ||
		final.ReviewRounds != 0 || attention.Kind != "needs_input" || f.host.mergeCalls != 0 {
		t.Fatalf("rejected approval changed CI recovery: task=%+v attention=%+v err=%v", final, attention, err)
	}
	events, err := f.db.AuditEvents(f.ctx, 10)
	if err != nil || len(events) != 0 {
		t.Fatalf("outbox after rejected approval = %+v, %v", events, err)
	}
}

func TestExecutionAuditPublishesRecoveredMerge(t *testing.T) {
	f := newStrictFixture(t, "auto-if-green")
	head := f.commitCandidate("candidate")
	frozen := f.originBase()
	f.seedPR17()
	// The merge already landed on GitHub: materialize the real two-parent
	// merge commit the reviewed proof consumes, then admit the journaled
	// merge recovery. The authoritative finalization must verify the exact
	// merged commit, close the source issue and publish the reviewed merge
	// milestone without ever replaying the single-shot merge PUT.
	materializeMerge(t, f, head)
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber = strictIssueBranch, 17
		task.ReviewedSHA, task.ReviewedBaseSHA = head, frozen
		task.ResumeState, task.ReconcileAction = store.Merging, "resume"
		task.PendingEffect = "merge:" + head
	})
	f.engine.Publisher = audit.NewPublisher(f.db, nil, f.engine.ResolveRepo, nil)
	final := f.dispatch()
	if final.State != store.Merged || final.PendingEffect != "" || f.host.mergeCalls != 0 {
		t.Fatalf("recovered merge state=%s effect=%q merge calls=%d", final.State, final.PendingEffect, f.host.mergeCalls)
	}
	if !f.host.issueClosed || f.host.issueCloseCalls != 1 || f.host.commitReads != 1 {
		t.Fatalf("recovery did not prove the merge and close the source issue: closed=%v close calls=%d commit reads=%d",
			f.host.issueClosed, f.host.issueCloseCalls, f.host.commitReads)
	}
	events, err := f.db.AuditEvents(f.ctx, 10)
	if err != nil || len(events) != 1 || events[0].Kind != store.AuditMerge ||
		events[0].PRNumber != 17 || events[0].HeadSHA != head {
		t.Fatalf("recovered merge outbox = %+v, %v", events, err)
	}
	// The durable milestone drains exactly once from a fresh dispatcher: no
	// second POST and nothing left pending afterwards.
	posts := make(chan string, 2)
	f.engine.Publisher = audit.NewPublisher(f.db, auditCommentEndpoint(func(_ context.Context, repo config.Repo, issue int, body string) (github.Comment, error) {
		if repo.Repo != f.repo.Repo || issue != final.IssueNumber {
			t.Errorf("recovered merge POST target = %s#%d", repo.Repo, issue)
		}
		posts <- body
		return github.Comment{ID: 1}, nil
	}), f.engine.ResolveRepo, nil)
	stop := startRunnerAudit(t, f.engine.Publisher)
	mergeKey := fmt.Sprintf("merge/pr=%d:head=%s", final.PRNumber, head)
	select {
	case body := <-posts:
		if !strings.HasSuffix(strings.TrimSpace(body), audit.MarkerLine(final.ID, store.AuditMerge, mergeKey)) {
			t.Fatalf("recovered merge POST did not carry the merge marker: %q", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("recovered merge milestone was never posted")
	}
	// The claim retired the row before the POST, so receiving the POST signal
	// already proves the drain; nothing may be left pending or re-posted.
	stop()
	if events, err = f.db.AuditEvents(f.ctx, 10); err != nil || len(events) != 0 {
		t.Fatalf("drained recovered merge outbox = %+v, %v", events, err)
	}
	if len(posts) != 0 {
		t.Fatalf("recovered merge milestone posted more than once: %d extra", len(posts))
	}
}

// TestExecutionAuditPublishesRunningKnownMergedConvergence exercises the
// Running-phase Lead preflight convergence of a proven external merge
// (patterned on TestLeadPreflightConvergesProvenMerge): the task converges
// terminally and the merged milestone is enqueued and delivered with the
// conditional acceptance guidance — without any source-issue read or write
// and without any production write by the fixture, which only attaches an
// audit publisher and drains the outbox.
func TestExecutionAuditPublishesRunningKnownMergedConvergence(t *testing.T) {
	ctx := t.Context()
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ws := mustPrepare(t, w, 21)
	reconRepo := config.Repo{Repo: "testorg/project", BaseBranch: "main"}
	const mergedHead = "8f2c41aa8f2c41aa8f2c41aa8f2c41aa8f2c41aa"
	host := &reconHost{t: t, pr: merge.PullRequest{Number: 21,
		URL: "https://example.test/pull/21", State: "merged", HeadSHA: mergedHead,
		HeadBranch: ws.Branch, BaseBranch: reconRepo.BaseBranch}, failIssue: true}
	task := newReconTask(t, db, ws.Branch, func(latest *store.Task) {
		latest.PRNumber = 21
		latest.ReconcileReason = "过期的对账原因"
		latest.ReconcileAction = "resume"
		latest.BaseDriftRounds = 2
	})
	seededLeadActor(t, db, reconRepo, ws, task.ID)
	if _, err := writeLeadCheckpoint(logs, task.ID, ws, ws.BaseSHA, 0, false); err != nil {
		t.Fatal(err)
	}
	mergePosts := make(chan string, 1)
	engine := &Engine{Store: db, GitHub: host, Worktrees: &reconWorktrees{Worktrees: w}, LogRoot: logs,
		Publisher: audit.NewPublisher(db, auditCommentEndpoint(func(_ context.Context, got config.Repo, issue int, body string) (github.Comment, error) {
			if got.Repo != reconRepo.Repo || issue != task.IssueNumber {
				t.Errorf("milestone POST target = %s#%d", got.Repo, issue)
			}
			select {
			case mergePosts <- body:
			default:
			}
			return github.Comment{ID: 1}, nil
		}), func(context.Context, string) (config.Repo, error) { return reconRepo, nil }, nil)}
	if err := engine.lead(ctx, &task, reconRepo); err != nil {
		t.Fatalf("lead preflight: %v", err)
	}
	if task.State != store.Merged || task.PRURL != host.pr.URL {
		t.Fatalf("proven merge did not converge the task: %+v", task)
	}
	if host.getPRs != 1 || host.getIssues != 0 {
		t.Fatalf("preflight boundary violated: getPRs=%d getIssues=%d", host.getPRs, host.getIssues)
	}
	stop := startRunnerAudit(t, engine.Publisher)
	mergeKey := fmt.Sprintf("merge/pr=%d:head=%s", task.PRNumber, mergedHead)
	select {
	case body := <-mergePosts:
		if !strings.HasSuffix(strings.TrimSpace(body), audit.MarkerLine(task.ID, store.AuditMerge, mergeKey)) ||
			!strings.Contains(body, "merged, awaiting acceptance") ||
			!strings.Contains(body, "https://github.com/testorg/project/pull/21") ||
			!strings.Contains(body, "Merged HEAD: "+mergedHead) ||
			!strings.Contains(body, "If the issue is open, close it once you accept the delivery") ||
			!strings.Contains(body, "leave it open if the problem persists") ||
			!strings.Contains(body, "If the issue is already closed, reopen it if the problem persists") {
			t.Fatalf("running known-merged milestone lost the conditional acceptance guidance: %q", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("publisher never posted the running known-merged milestone")
	}
	stop()
}

func TestExecutionAuditResumesAppliedDetachedReview(t *testing.T) {
	engine, task, repo, _, wsDir := newReviewerFixture(t)
	session := &fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "start-42"}
	run := seedHotDetachedReview(t, engine, &task, repo, wsDir, session)
	binding, err := loadReviewContinuation(run, &task)
	if err != nil {
		t.Fatal(err)
	}
	raw := approveVerdictText()
	binding.Result = &reviewerTurnResult{Text: raw, SessionID: "sess-1"}
	if err := saveReviewContinuation(run, binding); err != nil {
		t.Fatal(err)
	}
	verdict, err := review.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	// The verdict transaction commits the milestone even without a Publisher
	// attached. Drop the unclaimed marker to materialize an older persisted
	// outcome that lost its outbox row, then let the applied resume replay
	// repair it through the legacy entry.
	err = engine.completeReview(t.Context(), &task, repo, Workspace{Dir: wsDir},
		binding.CandidateHEAD, binding.FrozenBase, binding.PRDigest, verdict, raw, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Store.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec(`DELETE FROM audit_events WHERE task_id=?`, task.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	engine.Publisher = audit.NewPublisher(engine.Store, nil, engine.ResolveRepo, nil)
	engine.Detached.Attach = func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
		return &fakeDetachable{events: make(chan SessionEvent), sessionID: "sess-1"}, nil
	}
	meta := shim.Meta{ShimID: "s1", Role: roleReview, TaskID: task.ID, Kind: shim.KindDuplex,
		RunID: fmt.Sprint(run.ID), ChildPID: 42, ChildStartTime: "start-42", Dir: t.TempDir()}
	probe := resumeProbe{}
	if err := engine.ResumeReviewer(t.Context(), task, meta, probe.ready); err != nil {
		t.Fatal(err)
	}
	fresh, err := engine.Store.Task(t.Context(), task.ID)
	if err != nil || fresh.State != store.ReadyToMerge || fresh.ReviewRounds != 1 {
		t.Fatalf("resumed task = %s, rounds=%d, err=%v", fresh.State, fresh.ReviewRounds, err)
	}
	events, err := engine.Store.AuditEvents(t.Context(), 10)
	if err != nil || len(events) != 1 || events[0].Key != fmt.Sprintf("review/run=%d", run.ID) {
		t.Fatalf("resumed review outbox = %+v, %v", events, err)
	}
}

func TestExecutionAuditReconcileUsesLiveCauseWithFeedbackOff(t *testing.T) {
	for _, tc := range []struct {
		name     string
		feedback bool
	}{
		{name: "audit"},
		{name: "HITL", feedback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, task, repo, _, _ := newReviewerFixture(t)
			repo.Enabled, repo.GitHubCommentFeedback = true, tc.feedback
			engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return repo, nil }
			engine.Publisher = audit.NewPublisher(engine.Store, nil, engine.ResolveRepo, nil)
			cause := fmt.Errorf("private operation text: %w", context.DeadlineExceeded)
			if err := engine.fail(t.Context(), task, cause); err != nil {
				t.Fatal(err)
			}
			fresh, err := engine.Store.Task(t.Context(), task.ID)
			if err != nil || fresh.State != store.Reconcile || fresh.ResumeState != store.Reviewing {
				t.Fatalf("reconcile state = %s, resume=%s, err=%v", fresh.State, fresh.ResumeState, err)
			}
			attention, err := engine.Store.OpenAttention(t.Context(), task.ID)
			if err != nil || attention.Kind != store.AttentionReconcile {
				t.Fatalf("attention = %+v, %v", attention, err)
			}
			event, ok, err := engine.Store.ClaimAuditEvent(t.Context())
			if err != nil || ok == tc.feedback {
				t.Fatalf("reconcile claim = %+v, ok=%v, err=%v", event, ok, err)
			}
			if ok && (event.Key != audit.ReconcileMarkerKey(attention.Revision) ||
				!strings.Contains(event.Evidence, "interrupted: deadline exceeded") ||
				strings.Contains(event.Evidence, "private operation text")) {
				t.Fatalf("reconcile evidence = %+v", event)
			}
		})
	}
}

// TestExecutionAuditFreshPauseBindsCauseAtomically covers the fresh pause
// contract of Engine.fail: the bounded Safe cause crosses SQLite atomically
// with the attention as the reserved versioned ref tied to the exact
// attention revision, so both HITL routes and a restarted poller render the
// same durable evidence — the actionable typed CLI diagnosis kept, the
// credential surgically redacted. Reply history past the old envelope cap
// no longer fails the cause closed (issue #406).
func TestExecutionAuditFreshPauseBindsCauseAtomically(t *testing.T) {
	for _, tc := range []struct {
		name    string
		history int
	}{
		{name: "healthy history keeps the diagnosis"},
		{name: "history over the old cap keeps the diagnosis", history: 65},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, task, repo, _, _ := newReviewerFixture(t)
			if tc.history > 0 {
				if err := engine.Store.Change(t.Context(), func(tx *store.Tx) error {
					for range tc.history {
						if err := tx.NewAttention(task, store.NeedsInput, "fixture question"); err != nil {
							return err
						}
						attention, err := tx.OpenAttention(task.ID)
						if err != nil {
							return err
						}
						if err := tx.ResolveAttention(attention, "control_api", "private historical reply"); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			const private = "synthetic private steering withheld from the pause"
			if _, err := engine.Store.UpdateTask(t.Context(), task.ID, task.State, func(task *store.Task) error {
				task.ReplyText = private
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CV_224_PAUSE_PRIVATE", private)
			// A deterministic CLI rejection keeps this test on the reconcile
			// pause, whose evidence binding it pins; a waitable CLI failure
			// parks for the automatic admission (issue #454) and carries its
			// bounded redacted cause in the overlay instead.
			if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(`#!/bin/sh
printf 'gh: HTTP 422: Unprocessable Entity, Authorization: Bearer syntheticPauseCredential\n' >&2
exit 1
`), 0700); err != nil {
				t.Fatal(err)
			}
			c := github.New(engine.ResolveRepo)
			_, err := c.Command(t.Context(), repo, "gh", "fixture")
			if err == nil || !strings.Contains(err.Error(), "HTTP 422") {
				t.Fatalf("CLI control: %v", err)
			}
			if err := engine.fail(t.Context(), task, err); err != nil {
				t.Fatal(err)
			}
			fresh, err := engine.Store.Task(t.Context(), task.ID)
			if err != nil || fresh.State != store.Reconcile || fresh.ResumeState != store.Reviewing {
				t.Fatalf("state=%s resume=%s err=%v", fresh.State, fresh.ResumeState, err)
			}
			attention, err := engine.Store.OpenAttention(t.Context(), task.ID)
			if err != nil || attention.Kind != store.AttentionReconcile {
				t.Fatalf("attention = %+v, %v", attention, err)
			}
			phase, bound, ok := audit.PauseEvidence(attention)
			if !ok || phase != store.Reviewing {
				t.Fatalf("PauseEvidence ok=%v phase=%q: fresh cause did not cross SQLite atomically", ok, phase)
			}
			if !strings.Contains(bound.String(), "HTTP 422") {
				t.Errorf("bound evidence lost the safe actionable diagnosis: %q", bound.String())
			}
			if strings.Contains(bound.String(), private) || strings.Contains(bound.String(), "syntheticPauseCredential") {
				t.Errorf("bound evidence leaked private reply or credential: %q", bound.String())
			}
		})
	}
}

// TestEngineRunDeliveryReadBackFailurePausesWithJournal covers a real
// Engine.Run upstream delivery read-back failure: a branch read that errors
// outright leaves the journaled push outcome uncertain (unlike a proven
// absence, which an authorized resume may continue), so a plain resume must
// fail the run into the reconcile pause, enqueue the audit milestone bound
// to the exact open attention revision (feedback off), preserve the journal
// and write nothing.
func TestEngineRunDeliveryReadBackFailurePausesWithJournal(t *testing.T) {
	ctx := t.Context()
	engine, host, rw, _, head, _, db, task, repo := concludeFixture(t, 79)
	engine.ResolveRepo = func(_ context.Context, _ string) (config.Repo, error) { return repo, nil }
	// The branch read-back fails with a genuine read error: the push outcome
	// stays uncertain, so a plain resume must fail closed without writing.
	host.branchSHA = func(string) (string, bool, error) {
		return "", false, errors.New("fixture GitHub branch read outage")
	}
	engine.GitHub = host
	repo.Enabled, repo.GitHubCommentFeedback = true, false
	engine.Publisher = audit.NewPublisher(db, nil, engine.ResolveRepo, nil)
	if _, err := db.UpdateTask(ctx, task.ID, store.Running, func(row *store.Task) error {
		row.PRNumber = 0
		row.PendingEffect = "push:" + head
		row.ReconcileAction = "resume"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fresh, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Run(ctx, fresh); err != nil {
		t.Fatalf("Run turned the read-back failure into a scheduler error: %v", err)
	}
	paused, err := db.Task(ctx, task.ID)
	if err != nil || paused.State != store.Reconcile || paused.ResumeState != store.Running ||
		paused.PendingEffect != "push:"+head {
		t.Fatalf("read-back failure did not pause with the preserved journal: %+v (%v)", paused, err)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil || attention.Kind != store.AttentionReconcile {
		t.Fatalf("reconcile attention = %+v, %v", attention, err)
	}
	if attention.Revision != paused.Revision {
		t.Fatalf("attention revision %d does not match the paused task revision %d", attention.Revision, paused.Revision)
	}
	events, err := db.AuditEvents(ctx, 10)
	if err != nil || len(events) != 1 || events[0].Key != audit.ReconcileMarkerKey(attention.Revision) {
		t.Fatalf("audit outbox = %+v, %v; want the milestone for attention revision %d", events, err, attention.Revision)
	}
	if rw.pushes != 0 || rw.prepares != 0 || host.getPRs != 0 || host.getIssues != 0 {
		t.Fatalf("read-back failure wrote or read beyond the boundary: pushes=%d prepares=%d getPRs=%d getIssues=%d",
			rw.pushes, rw.prepares, host.getPRs, host.getIssues)
	}
}

// TestExecutionAuditPushPauseRetainsGitCause pins the F22 regression: a real
// git push failure through the Worktrees adapter and Engine.fail keeps the
// safe Git root cause in the durable pause evidence, so both notification
// modes — the background audit Publisher POST and the HITL Poller POST —
// render the typed Git-attributed diagnosis instead of the withheld
// placeholder. Credentials the configured proxy injected stay redacted by
// the outbound sweep, the intact source never persists, and the push stays
// single-shot. The rejection below is deliberately deterministic (HTTP 422
// evidence): a waitable push failure parks for the automatic admission since
// issue #454 — TestEngineFailParksClassedExternalFailures and the overlay
// assertions there carry the same redaction contract on the parked path.
func TestExecutionAuditPushPauseRetainsGitCause(t *testing.T) {
	for _, mode := range []string{"audit", "HITL"} {
		t.Run(mode, func(t *testing.T) {
			f := newStrictFixture(t, "auto-if-green")
			f.repo.Enabled, f.repo.GitHubCommentFeedback = true, mode == "HITL"
			f.engine.Worktrees.(*Worktrees).Proxy = config.Proxy{URL: "socks5h://fixture-user:fixture-pass@proxy.invalid:1080"}
			state := installCountedGitShim(t)
			t.Setenv("CV_SHIM_PUSH_FAILS", "999")
			writeShimMessage(t, state, 0,
				"fatal: unable to access 'https://github.com/testorg/project.git/': The requested URL returned error: 422\n"+
					"* Could not resolve proxy using socks5h://fixture-user:fixture-pass@proxy.invalid:1080")
			bodies := make(chan string, 2)
			endpoint := auditCommentEndpoint(func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
				bodies <- body
				return github.Comment{ID: 42}, nil
			})
			f.engine.Publisher = audit.NewPublisher(f.db, endpoint, f.engine.ResolveRepo, nil)
			if mode == "audit" {
				startRunnerAudit(t, f.engine.Publisher)
			}
			final := f.dispatch()
			if final.State != store.Reconcile || !strings.HasPrefix(final.PendingEffect, "push:") ||
				!strings.Contains(final.ReconcileReason, "returned error: 422") ||
				strings.Contains(final.ReconcileReason, "fixture-pass") {
				t.Fatalf("producer control failed: state=%s effect=%q cause=%q",
					final.State, final.PendingEffect, final.ReconcileReason)
			}
			if n := shimAttempts(t, state, "push"); n != 1 {
				t.Fatalf("push attempts = %d, want exactly one", n)
			}
			var body string
			if mode == "HITL" {
				att, err := f.db.OpenAttention(f.ctx, final.ID)
				if err != nil {
					t.Fatal(err)
				}
				poster := &pushPauseCommentHost{endpoint}
				p := &hitl.Poller{Store: f.db, GitHub: poster, Resolve: f.engine.ResolveRepo}
				if err := p.Notify(f.ctx, att, final); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case body = <-bodies:
			case <-time.After(3 * time.Second):
				t.Fatal("no pause POST")
			}
			for _, want := range []string{
				"The requested URL returned error: 422",
				"git push attempt=1 exit=128 stderr=complete:",
				"socks5h://[REDACTED]&#64;proxy.invalid:1080",
			} {
				if !strings.Contains(body, want) {
					t.Errorf("pause POST lost %q: %q", want, body)
				}
			}
			for _, leaked := range []string{"fixture-pass", "fixture-user", "withheld: stored failure detail"} {
				if strings.Contains(body, leaked) {
					t.Errorf("pause POST leaked or withheld %q: %q", leaked, body)
				}
			}
			if !strings.Contains(body, "Phase: Development") {
				t.Errorf("pause POST lost the git phase: %q", body)
			}
			// A push pause is not a merge pause: the HITL prompt must offer
			// resume/cancel and never the merge-only action.
			if mode == "HITL" {
				for _, want := range []string{"/resume", "/cancel"} {
					if !strings.Contains(body, want) {
						t.Errorf("HITL prompt missing %q: %q", want, body)
					}
				}
				if strings.Contains(body, "/resolve-unmerged") {
					t.Errorf("HITL prompt offered the merge-only action: %q", body)
				}
			}
		})
	}
}

type pushPauseCommentHost struct{ auditCommentEndpoint }

func (*pushPauseCommentHost) Actor(context.Context, config.Repo) (string, error) { return "bot", nil }
func (*pushPauseCommentHost) Comments(context.Context, config.Repo, int) ([]github.Comment, error) {
	return nil, nil
}

// TestExecutionAuditProxyPauseRetainsActionableRedactedCause pins the F21
// regression: an authenticated proxy's DNS failure diagnosed by the real gh
// client keeps the source-provable cause through Engine.fail into both
// notification modes. The capture stays intact and complete, the local
// Error text and both POST bodies are redacted by the shared union sweep,
// local path shapes never render, and the POST stays single-shot.
func TestExecutionAuditProxyPauseRetainsActionableRedactedCause(t *testing.T) {
	for _, feedback := range []bool{false, true} {
		t.Run(fmt.Sprint(feedback), func(t *testing.T) {
			engine, task, repo, _, _ := newReviewerFixture(t)
			repo.Enabled, repo.GitHubCommentFeedback = true, feedback
			engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return repo, nil }
			dir := t.TempDir()
			bodies := filepath.Join(dir, "posts")
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CV_REVIEW_BODIES", bodies)
			if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(`#!/bin/sh
case "$4:$5:$6" in
 user:--method:GET) echo clickvibe-bot ;;
 */comments:--method:GET) echo '[[]]' ;;
 */comments:-X:POST) printf '%s\n' "$8" >> "$CV_REVIEW_BODIES"; echo '{"id":42}' ;;
 *) printf 'gh: could not resolve proxy using %s\ncould not read /home/fixture-agent/.ghconfig\n' "$HTTPS_PROXY" >&2; exit 1 ;;
esac
`), 0700); err != nil {
				t.Fatal(err)
			}
			c := github.New(engine.ResolveRepo)
			c.Proxy = config.Proxy{URL: "http://fixture-user:fixture-pass@proxy.invalid:8080"}
			_, err := c.Command(t.Context(), repo, "gh", "fixture")
			var d github.Diagnostic
			if err == nil || !strings.Contains(err.Error(), "could not resolve proxy") ||
				strings.Contains(err.Error(), "fixture-pass") {
				t.Fatalf("CLI control: %v", err)
			}
			if !errors.As(err, &d) || d.StderrState() != github.SourceComplete {
				t.Fatalf("CLI control lost the typed complete capture: %v", err)
			}
			if source, ok := d.Stderr(); !ok || !strings.Contains(source, "fixture-pass") {
				t.Fatalf("CLI control lost the intact pre-redaction source: %q (complete=%v)", source, ok)
			}
			engine.Publisher = audit.NewPublisher(engine.Store, c, engine.ResolveRepo, nil)
			if !feedback {
				startRunnerAudit(t, engine.Publisher)
			}
			if err := engine.fail(t.Context(), task, err); err != nil {
				t.Fatal(err)
			}
			fresh, err := engine.Store.Task(t.Context(), task.ID)
			if err != nil || fresh.State != store.Reconcile {
				t.Fatalf("state=%s err=%v", fresh.State, err)
			}
			var output string
			if feedback {
				p := &hitl.Poller{Store: engine.Store, GitHub: c, Resolve: engine.ResolveRepo, Publisher: engine.Publisher}
				if err := p.Tick(t.Context()); err != nil {
					t.Fatal(err)
				}
				raw, err := os.ReadFile(bodies)
				if err != nil {
					t.Fatal(err)
				}
				output = string(raw)
			} else {
				deadline := time.Now().Add(3 * time.Second)
				for time.Now().Before(deadline) {
					raw, err := os.ReadFile(bodies)
					if err == nil && strings.Contains(string(raw), "clickvibe:audit") {
						output = string(raw)
						break
					}
					time.Sleep(20 * time.Millisecond)
				}
				if output == "" {
					t.Fatal("background audit POST not observed")
				}
			}
			if strings.Count(output, "clickvibe:") != 1 {
				t.Errorf("pause POST was not single-shot: %q", output)
			}
			for _, want := range []string{
				"could not resolve proxy",
				"gh mode=single-shot attempt=1 exit=1 stderr=complete class=permanent:",
				"http://[REDACTED]&#64;proxy.invalid:8080",
			} {
				if !strings.Contains(output, want) {
					t.Errorf("pause POST lost %q: %q", want, output)
				}
			}
			for _, leaked := range []string{"fixture-pass", "fixture-user", "/home/fixture-agent", "stderr=mutated"} {
				if strings.Contains(output, leaked) {
					t.Errorf("pause POST leaked %q: %q", leaked, output)
				}
			}
			if !strings.Contains(output, "Phase: Code review") {
				t.Errorf("pause POST lost the review phase: %q", output)
			}
			if feedback {
				for _, want := range []string{"/resume", "/cancel"} {
					if !strings.Contains(output, want) {
						t.Errorf("HITL prompt missing %q: %q", want, output)
					}
				}
				if strings.Contains(output, "/resolve-unmerged") {
					t.Errorf("HITL prompt offered the merge-only action: %q", output)
				}
			}
		})
	}
}

// waitAuditPost waits for the publisher's first milestone POST.
func waitAuditPost(t *testing.T, posts <-chan string) string {
	t.Helper()
	select {
	case body := <-posts:
		return body
	case <-time.After(3 * time.Second):
		t.Fatal("publisher never posted the review milestone")
		return ""
	}
}

// changesVerdictText renders a valid ordinary CHANGES_REQUIRED verdict.
func changesVerdictText(summary string) string {
	return fmt.Sprintf(`{"decision":"CHANGES_REQUIRED","baseline":%q,"breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED","summary":%q,"findings":["add it"]}`,
		reviewCandidateHEAD, summary)
}

// TestExecutionAuditCommitsChangesRequiredWithMilestone pins the durable
// accepted CHANGES_REQUIRED milestone (issue #224): the ordinary verdict
// transaction commits the Running next-round state and the sanitized
// Review/run milestone together; the publisher drains exactly one marker
// POST; the legacy replay entry and the durable claim never duplicate the
// accepted marker; and the outbound evidence keeps the quoted human reply
// and steering while redacting credentials (issue #406).
func TestExecutionAuditCommitsChangesRequiredWithMilestone(t *testing.T) {
	engine, task, repo, _, wsDir := newReviewerFixture(t)
	const private = "synthetic private reply from the operator"
	if _, err := engine.Store.UpdateTask(t.Context(), task.ID, store.Reviewing, func(row *store.Task) error {
		row.ReplyText = private
		row.Steering = []string{"private steering: " + private}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	session := &fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "start-42"}
	run := seedHotDetachedReview(t, engine, &task, repo, wsDir, session)
	binding, err := loadReviewContinuation(run, &task)
	if err != nil {
		t.Fatal(err)
	}
	raw := changesVerdictText("mentions " + private)
	binding.Result = &reviewerTurnResult{Text: raw, SessionID: "sess-1"}
	if err := saveReviewContinuation(run, binding); err != nil {
		t.Fatal(err)
	}
	verdict, err := review.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	// The dispatcher starts only after the committed milestone and the
	// dropped probe are verified, so no concurrent drain races the assertions.
	posts := make(chan string, 2)
	reviews := make(chan github.PRReviewRequest, 2)
	endpoint := auditReviewEndpoint{auditCommentEndpoint: func(_ context.Context, got config.Repo, issue int, body string) (github.Comment, error) {
		if got.Repo != repo.Repo || issue != task.IssueNumber {
			t.Errorf("Issue POST target = %s#%d", got.Repo, issue)
		}
		posts <- body
		return github.Comment{ID: 1}, nil
	}, review: func(_ context.Context, got config.Repo, pr int, req github.PRReviewRequest) (github.PRReviewResult, error) {
		if got.Repo != repo.Repo || pr != task.PRNumber {
			t.Errorf("Review POST target = %s#%d", got.Repo, pr)
		}
		reviews <- req
		return github.PRReviewResult{ID: 123}, nil
	}}
	engine.Publisher = audit.NewPublisher(engine.Store, endpoint, engine.ResolveRepo, nil)

	// The deferred foreign key requires the exact known marker at the verdict
	// commit, so the previous two-transaction producer fails the state write.
	key := fmt.Sprintf("review/run=%d", run.ID)
	if err := engine.Store.Change(t.Context(), func(tx *store.Tx) error {
		if _, err := tx.Exec(`CREATE TABLE review_verdict_probe (
			task_id TEXT, marker_key TEXT,
			FOREIGN KEY(task_id, marker_key) REFERENCES audit_events(task_id, marker_key)
			DEFERRABLE INITIALLY DEFERRED)`); err != nil {
			return err
		}
		_, err := tx.Exec(`CREATE TRIGGER require_review_audit_at_commit
			AFTER UPDATE OF state ON tasks WHEN NEW.state = 'running'
			BEGIN INSERT INTO review_verdict_probe VALUES (NEW.id, '` + key + `'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := engine.completeReview(t.Context(), &task, repo, Workspace{Dir: wsDir},
		binding.CandidateHEAD, binding.FrozenBase, binding.PRDigest, verdict, raw, run.ID); err != nil {
		t.Fatal(err)
	}
	if task.State != store.Running || task.ResumeState != "" || task.ReviewRounds != 1 || task.ReviewReport != raw {
		t.Fatalf("changes-required verdict did not commit: state=%s resume=%q rounds=%d report=%v",
			task.State, task.ResumeState, task.ReviewRounds, task.ReviewReport == raw)
	}
	events, err := engine.Store.AuditEvents(t.Context(), 10)
	if err != nil || len(events) != 1 || events[0].Key != key || events[0].Round != run.ID ||
		events[0].Decision != store.AuditChangesRequired || events[0].Version != store.AuditEventVersion {
		t.Fatalf("changes-required outbox = %+v, %v", events, err)
	}
	// The probe row pins the outbox row, so drop the probe before the claim
	// can retire it.
	if err := engine.Store.Change(t.Context(), func(tx *store.Tx) error {
		if _, err := tx.Exec(`DROP TRIGGER require_review_audit_at_commit`); err != nil {
			return err
		}
		_, err := tx.Exec(`DROP TABLE review_verdict_probe`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Issue #406: the verdict summary quoting the task's own reply renders
	// in the evidence and on the PR review, instead of a wholesale withhold.
	if !strings.Contains(events[0].Evidence, private) {
		t.Fatalf("review evidence lost the quoted human context: %s", events[0].Evidence)
	}
	stop := startRunnerAudit(t, engine.Publisher)
	body := waitAuditPost(t, posts)
	if !strings.HasSuffix(strings.TrimSpace(body), audit.MarkerLine(task.ID, store.AuditReview, key)) ||
		!strings.Contains(body, "REQUEST_CHANGES (round 1)") ||
		!strings.Contains(body, "#pullrequestreview-123") || strings.Contains(body, private) || strings.Contains(body, "add it") {
		t.Fatalf("changes-required POST = %s", body)
	}
	req := <-reviews
	// Issue #406: the PR review body renders the quoted human reply from the
	// verdict summary instead of withholding it wholesale.
	if req.Event != "REQUEST_CHANGES" || req.Head != binding.CandidateHEAD || len(req.Findings) != 1 ||
		!strings.Contains(req.Findings[0].Body, "add it") || !strings.Contains(req.Body, private) {
		t.Fatalf("changes-required Review = %+v", req)
	}

	// The legacy replay entry and the durable claim never duplicate the
	// accepted marker, whatever the ordering with the first attempt.
	engine.enqueueReview(t.Context(), task, run.ID, run.Attempt, binding.CandidateHEAD, *verdict)
	if events, err = engine.Store.AuditEvents(t.Context(), 10); err != nil || len(events) != 0 {
		t.Fatalf("replayed changes-required outbox = %+v, %v", events, err)
	}
	if len(posts) != 0 {
		t.Fatalf("accepted review milestone posted more than once: %d extra", len(posts))
	}
	stop()
}

// TestExecutionAuditChangesRequiredSurvivesAuditEnqueueFailure pins the
// best-effort boundary of the durable accepted verdict: a real local insert
// failure inside the verdict transaction keeps the committed verdict with
// zero partial outbox rows and exactly one bounded single-line warning, and
// the legacy replay entry repairs the lost milestone exactly once while the
// durable claim keeps any further re-entry suppressed.
func TestExecutionAuditChangesRequiredSurvivesAuditEnqueueFailure(t *testing.T) {
	engine, task, repo, _, wsDir := newReviewerFixture(t)
	session := &fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "start-42"}
	run := seedHotDetachedReview(t, engine, &task, repo, wsDir, session)
	binding, err := loadReviewContinuation(run, &task)
	if err != nil {
		t.Fatal(err)
	}
	raw := changesVerdictText("missing test")
	binding.Result = &reviewerTurnResult{Text: raw, SessionID: "sess-1"}
	if err := saveReviewContinuation(run, binding); err != nil {
		t.Fatal(err)
	}
	verdict, err := review.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	const privatePhrase = "synthetic private trigger phrase"
	const privateToken = "ghp_SyntheticTriggerToken"
	if err := engine.Store.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec(`CREATE TRIGGER reject_review_audit AFTER INSERT ON audit_events
			BEGIN SELECT RAISE(FAIL, 'fixture trigger quoted ` + privatePhrase + ` and ` + privateToken + `
second trigger line'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	engine.Publisher = audit.NewPublisher(engine.Store, nil, engine.ResolveRepo, nil)

	if err := engine.completeReview(t.Context(), &task, repo, Workspace{Dir: wsDir},
		binding.CandidateHEAD, binding.FrozenBase, binding.PRDigest, verdict, raw, run.ID); err != nil {
		t.Fatalf("isolated audit failure must not fail the verdict: %v", err)
	}
	if task.State != store.Running || task.ReviewRounds != 1 {
		t.Fatalf("verdict did not stay committed: state=%s rounds=%d", task.State, task.ReviewRounds)
	}
	if events, err := engine.Store.AuditEvents(t.Context(), 10); err != nil || len(events) != 0 {
		t.Fatalf("failed enqueue left partial outbox rows: %+v, %v", events, err)
	}
	out := logs.String()
	// The warning stays one line carrying milestone/task and only the safe
	// typed SQLite code; the raw multi-line SQL cause with its quoted private
	// phrase and token never reaches the log.
	if !strings.Contains(out, "audit enqueue failed") || !strings.Contains(out, "milestone=review") ||
		!strings.Contains(out, "task=") || !strings.Contains(out, "sqlite code") ||
		strings.Contains(out, privatePhrase) || strings.Contains(out, privateToken) ||
		strings.Contains(out, "fixture trigger") || strings.Contains(out, "second trigger line") ||
		strings.Contains(out, "RAISE") ||
		strings.Count(strings.TrimSpace(out), "\n") != 0 ||
		strings.Count(out, "audit enqueue failed") != 1 {
		t.Fatalf("enqueue warning leaked the raw SQL cause or lost the safe code: %s", out)
	}

	// Drop the trigger: the legacy replay entry repairs the lost milestone
	// exactly once, and the durable claim keeps any re-entry suppressed.
	if err := engine.Store.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec(`DROP TRIGGER reject_review_audit`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	engine.enqueueReview(t.Context(), task, run.ID, run.Attempt, binding.CandidateHEAD, *verdict)
	key := fmt.Sprintf("review/run=%d", run.ID)
	events, err := engine.Store.AuditEvents(t.Context(), 10)
	if err != nil || len(events) != 1 || events[0].Key != key || events[0].Decision != store.AuditChangesRequired {
		t.Fatalf("repaired changes-required outbox = %+v, %v", events, err)
	}
	claimed, ok, err := engine.Store.ClaimAuditEvent(t.Context())
	if err != nil || !ok || claimed.Key != key {
		t.Fatalf("claim = %+v ok=%v, %v", claimed, ok, err)
	}
	engine.enqueueReview(t.Context(), task, run.ID, run.Attempt, binding.CandidateHEAD, *verdict)
	if events, err = engine.Store.AuditEvents(t.Context(), 10); err != nil || len(events) != 0 {
		t.Fatalf("attempted marker re-queued: %+v, %v", events, err)
	}
}

// TestExecutionAuditReviewVerdictBoundariesCommitMilestones covers the
// accepted-verdict boundaries around the ordinary changes-required round:
// WAIT, the round-limit and design-trip escalations, and both approvals all
// commit their exact state, resume marker, round count and one sanitized
// review milestone in the same transaction.
func TestExecutionAuditReviewVerdictBoundariesCommitMilestones(t *testing.T) {
	for _, tc := range []struct {
		name        string
		raw         string
		mergePolicy string
		maxRounds   int
		designTrips int
		state       string
		resume      string
		rounds      int
		decision    string
		attention   string
		promptPart  string
	}{
		{"wait", fmt.Sprintf(`{"decision":"WAIT","baseline":%q,"summary":"blocked","decisionBrief":"needs input"}`,
			reviewCandidateHEAD), "manual", 3, 0, store.Running, store.Reviewing, 0, store.AuditWait,
			"", ""},
		{"changes-escalated", changesVerdictText("over the limit"),
			"manual", 1, 0, store.NeedsInput, store.Running, 1, store.AuditChangesRequired,
			"needs_input", "达到配置的审查轮次上限。请确认如何处理以下审查发现。"},
		{"design-trip", fmt.Sprintf(`{"decision":"CHANGES_REQUIRED","baseline":%q,"breakerState":"DESIGN_TRIPPED","scopeAudit":"INCOMPLETE","summary":"architecture reset","findings":["rework"]}`,
			reviewCandidateHEAD), "manual", 3, 1, store.NeedsInput, store.Running, 1, store.AuditChangesRequired,
			"needs_input", "连续 1 轮独立审查判定设计熔断"},
		{"approve-manual", approveVerdictText(),
			"manual", 3, 0, store.ReadyToMerge, "", 1, store.AuditApprove,
			"ready_to_merge", "https://github.com/testorg/project/pull/21"},
		{"approve-auto", approveVerdictText(),
			"auto-if-green", 3, 0, store.Merging, "", 1, store.AuditApprove,
			"", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, task, repo, _, wsDir := newReviewerFixture(t)
			repo.MergePolicy, repo.MaxReviewRounds, repo.MaxConsecutiveDesignTrips =
				tc.mergePolicy, tc.maxRounds, tc.designTrips
			session := &fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "start-42"}
			run := seedHotDetachedReview(t, engine, &task, repo, wsDir, session)
			binding, err := loadReviewContinuation(run, &task)
			if err != nil {
				t.Fatal(err)
			}
			raw := tc.raw
			binding.Result = &reviewerTurnResult{Text: raw, SessionID: "sess-1"}
			if err := saveReviewContinuation(run, binding); err != nil {
				t.Fatal(err)
			}
			verdict, err := review.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			engine.Publisher = audit.NewPublisher(engine.Store, nil, engine.ResolveRepo, nil)
			if err := engine.completeReview(t.Context(), &task, repo, Workspace{Dir: wsDir},
				binding.CandidateHEAD, binding.FrozenBase, binding.PRDigest, verdict, raw, run.ID); err != nil {
				t.Fatal(err)
			}
			if task.State != tc.state || task.ResumeState != tc.resume || task.ReviewRounds != tc.rounds {
				t.Fatalf("committed state=%s resume=%q rounds=%d, want %s/%q/%d",
					task.State, task.ResumeState, task.ReviewRounds, tc.state, tc.resume, tc.rounds)
			}
			key := fmt.Sprintf("review/run=%d", run.ID)
			events, err := engine.Store.AuditEvents(t.Context(), 10)
			if err != nil || len(events) != 1 || events[0].Key != key || events[0].Decision != tc.decision {
				t.Fatalf("boundary outbox = %+v, %v (want exactly %s)", events, err, key)
			}
			// The persisted verdict, its milestone and the attention survive a
			// hard reopen exactly as committed; automatic approval parks no
			// attention and continues into delivery directly.
			if err := engine.Store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := store.Open(filepath.Join(wsDir, "..", "..", "state.sqlite"), 100)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			engine.Store = reopened
			task, err = reopened.Task(t.Context(), task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if task.State != tc.state || task.ResumeState != tc.resume || task.ReviewRounds != tc.rounds ||
				task.ReviewReport != raw {
				t.Fatalf("reopened state=%s resume=%q rounds=%d report=%v",
					task.State, task.ResumeState, task.ReviewRounds, task.ReviewReport == raw)
			}
			if events, err = reopened.AuditEvents(t.Context(), 10); err != nil || len(events) != 1 ||
				events[0].Key != key || events[0].Decision != tc.decision {
				t.Fatalf("reopened outbox = %+v, %v (want exactly %s)", events, err, key)
			}
			attention, err := reopened.OpenAttention(t.Context(), task.ID)
			if tc.attention == "" {
				if !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("unexpected attention = %+v, %v", attention, err)
				}
				return
			}
			if err != nil || attention.Kind != tc.attention || !strings.Contains(attention.Prompt, tc.promptPart) {
				t.Fatalf("attention = %+v, %v (want %s with %q)", attention, err, tc.attention, tc.promptPart)
			}
		})
	}
}

// TestExecutionAuditReviewMilestoneIdentifiesExactRun pins the run-scoped
// marker: two reviewer runs on the same logical round commit two distinct
// milestones that drain in order, each POST carrying its own run identity.
func TestExecutionAuditReviewMilestoneIdentifiesExactRun(t *testing.T) {
	engine, task, repo, _, wsDir := newReviewerFixture(t)
	waitRaw := fmt.Sprintf(`{"decision":"WAIT","baseline":%q,"summary":"blocked","decisionBrief":"needs input"}`,
		reviewCandidateHEAD)
	verdict, err := review.Parse(waitRaw)
	if err != nil {
		t.Fatal(err)
	}
	// The dispatcher starts only after both verdicts committed, so the outbox
	// assertions see the FIFO pair before the drain retires the rows.
	posts := make(chan string, 2)
	reviews := make(chan github.PRReviewRequest, 2)
	var reviewID int64
	endpoint := auditReviewEndpoint{auditCommentEndpoint: func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
		posts <- body
		return github.Comment{ID: 1}, nil
	}, review: func(_ context.Context, _ config.Repo, _ int, req github.PRReviewRequest) (github.PRReviewResult, error) {
		reviews <- req
		reviewID++
		return github.PRReviewResult{ID: reviewID}, nil
	}}
	engine.Publisher = audit.NewPublisher(engine.Store, endpoint, engine.ResolveRepo, nil)

	runReview := func() store.Run {
		session := &fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "start-42"}
		run := seedHotDetachedReview(t, engine, &task, repo, wsDir, session)
		binding, err := loadReviewContinuation(run, &task)
		if err != nil {
			t.Fatal(err)
		}
		binding.Result = &reviewerTurnResult{Text: waitRaw, SessionID: "sess-1"}
		if err := saveReviewContinuation(run, binding); err != nil {
			t.Fatal(err)
		}
		if err := engine.completeReview(t.Context(), &task, repo, Workspace{Dir: wsDir},
			binding.CandidateHEAD, binding.FrozenBase, binding.PRDigest, verdict, waitRaw, run.ID); err != nil {
			t.Fatal(err)
		}
		return run
	}
	run1 := runReview()
	// Lead consumes the handoff and re-enters the same logical round once
	// the blocker is handled, without incrementing it.
	if err := engine.Store.Change(t.Context(), func(tx *store.Tx) error {
		leadID := store.LeadActorID(task.ID)
		messages, err := tx.PendingActorMessages(task.ID, leadID)
		if err != nil {
			return err
		}
		if len(messages) != 1 || messages[0].Kind != store.MailboxReviewOutcome {
			return fmt.Errorf("missing review handoff: %v", messages)
		}
		if err := tx.MarkActorMessagesDelivered(task.ID, leadID, []int64{messages[0].ID}); err != nil {
			return err
		}
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.State, current.ResumeState = store.Reviewing, ""
		return tx.SaveTask(&current)
	}); err != nil {
		t.Fatal(err)
	}
	if task, err = engine.Store.Task(t.Context(), task.ID); err != nil {
		t.Fatal(err)
	}
	run2 := runReview()
	if run1.ID == run2.ID || task.ReviewRounds != 0 {
		t.Fatalf("runs %d/%d rounds=%d, want distinct runs on the same logical round",
			run1.ID, run2.ID, task.ReviewRounds)
	}
	first, second := fmt.Sprintf("review/run=%d", run1.ID), fmt.Sprintf("review/run=%d", run2.ID)
	events, err := engine.Store.AuditEvents(t.Context(), 10)
	if err != nil || len(events) != 2 || events[0].Key != first || events[1].Key != second ||
		events[0].Round != run1.ID || events[1].Round != run2.ID {
		t.Fatalf("exact-run outbox = %+v, %v", events, err)
	}
	for _, event := range events {
		if !strings.Contains(event.Evidence, `"round":1`) || strings.Contains(event.Evidence, `"round":2`) {
			t.Fatalf("milestone %s lost the shared logical round: %s", event.Key, event.Evidence)
		}
	}
	stop := startRunnerAudit(t, engine.Publisher)
	for i, key := range []string{first, second} {
		body := waitAuditPost(t, posts)
		marker := audit.MarkerLine(task.ID, store.AuditReview, key)
		if !strings.HasSuffix(strings.TrimSpace(body), marker) || !strings.Contains(body, fmt.Sprintf("#pullrequestreview-%d", i+1)) {
			t.Fatalf("POST did not carry %s: %s", key, body)
		}
		if req := <-reviews; req.Marker != marker || req.Event != "COMMENT" || !strings.Contains(req.Body, "WAIT (round 1)") {
			t.Fatalf("WAIT Review did not carry %s: %+v", key, req)
		}
	}
	if len(posts) != 0 {
		t.Fatalf("exact-run milestones posted more than once: %d extra", len(posts))
	}
	stop()
}
