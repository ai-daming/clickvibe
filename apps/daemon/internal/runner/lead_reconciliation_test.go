package runner

// Issue #247 reconciliation coverage:
//   - fresh Lead preflight: a recorded PR proven merged converges the task to
//     merged without any issue read, session, worktree preparation or remote
//     write, clearing stale journal and reconcile bookkeeping;
//   - a closed-unmerged PR never fakes a merged terminal state and pauses for
//     an explicit human choice instead of pushing to the known-closed PR;
//   - a failed PR preflight read surfaces its sanitized cause without any
//     terminal transition (the production gh client is exercised directly);
//   - the explicit "no_changes" closure guards the workspace read-only and
//     skips Commit/push/delivery entirely, converging to merged (proven PR
//     merge) or cancelled (human-confirmed no-change closure);
//   - a real ErrNoChanges pauses with an actionable needs_input prompt and no
//     blind /resume guidance, preserving both diagnostics when the PR recheck
//     fails;
//   - a Running task with a pending effect clears the stale journal record
//     only when the PR merge is proven, never bypassing journal recovery.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// reconHost is a GitHub fake with read counters; every remote write fails the
// test: none of the reconciliation paths may publish anything.
type reconHost struct {
	t *testing.T

	pr       merge.PullRequest
	getPRErr error
	issue    discovery.Issue
	// issueErr, when set, is returned by GetIssue without failing the test:
	// it stops the ordinary Lead flow right after the preflight.
	issueErr  error
	branchSHA func(string) (string, bool, error)
	// failIssue makes GetIssue fail: the preflight must decide before any
	// issue read.
	failIssue bool
	getPRs    int
	getIssues int
}

func (h *reconHost) GetPR(_ context.Context, _ config.Repo, _ int) (merge.PullRequest, error) {
	h.getPRs++
	if h.getPRErr != nil {
		return merge.PullRequest{}, h.getPRErr
	}
	return h.pr, nil
}

func (h *reconHost) GetIssue(_ context.Context, r config.Repo, _ string) (discovery.Issue, error) {
	h.getIssues++
	if h.failIssue {
		h.t.Error("unexpected issue read on the Lead preflight path")
		return discovery.Issue{}, errors.New("unexpected issue read")
	}
	if h.issueErr != nil {
		return discovery.Issue{}, h.issueErr
	}
	issue := h.issue
	issue.Repo = r.Repo
	if issue.State == "" {
		issue.State = "open"
	}
	return issue, nil
}

func (h *reconHost) FindPR(context.Context, config.Repo, string) (merge.PullRequest, bool, error) {
	h.t.Fatal("unexpected FindPR")
	return merge.PullRequest{}, false, nil
}

func (h *reconHost) CreatePR(context.Context, config.Repo, string, string, string) (merge.PullRequest, error) {
	h.t.Fatal("unexpected CreatePR")
	return merge.PullRequest{}, errors.New("unexpected CreatePR")
}

func (h *reconHost) UpdatePRBody(context.Context, config.Repo, int, string) error {
	h.t.Fatal("unexpected UpdatePRBody")
	return errors.New("unexpected UpdatePRBody")
}

func (h *reconHost) GetBranchSHA(_ context.Context, _ config.Repo, branch string) (string, bool, error) {
	if h.branchSHA == nil {
		h.t.Fatal("unexpected GetBranchSHA")
		return "", false, errors.New("unexpected GetBranchSHA")
	}
	return h.branchSHA(branch)
}

// reconWorktrees counts delivery mutations around the real local Worktrees.
type reconWorktrees struct {
	*Worktrees
	commits  int
	pushes   int
	prepares int
}

func (w *reconWorktrees) Commit(ctx context.Context, ws Workspace) (string, error) {
	w.commits++
	return w.Worktrees.Commit(ctx, ws)
}

func (w *reconWorktrees) PushSHA(ctx context.Context, repo config.Repo, ws Workspace, sha string) error {
	w.pushes++
	return w.Worktrees.PushSHA(ctx, repo, ws, sha)
}

func (w *reconWorktrees) Prepare(ctx context.Context, repo config.Repo, number int) (Workspace, error) {
	w.prepares++
	return w.Worktrees.Prepare(ctx, repo, number)
}

// issueNumberOfBranch extracts the trailing issue number of a
// "clickvibe/issue-<n>" branch so each fixture task gets a distinct issue.
func issueNumberOfBranch(branch string) int {
	n, _ := strconv.Atoi(issueNumber(branch))
	return n
}

func newReconTask(t *testing.T, db *store.Store, branch string, mutate func(*store.Task)) store.Task {
	t.Helper()
	task := newResumeTask(t, db, "testorg/project", branch, issueNumberOfBranch(branch))
	if mutate != nil {
		if _, err := db.UpdateTask(t.Context(), task.ID, store.Running, func(latest *store.Task) error {
			mutate(latest)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	latest, err := db.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return latest
}

func seededLeadActor(t *testing.T, db *store.Store, repo config.Repo, ws Workspace, taskID string) {
	t.Helper()
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		actor := newLeadActor(taskID, repo, filepath.Join(filepath.Dir(ws.Dir), ".lead-sessions"), ws)
		if err := tx.CreateActor(&actor); err != nil {
			return err
		}
		_, err := tx.EnqueueActorMessage(store.ActorMessage{
			TaskID: taskID, ToActorID: actor.ID, Kind: "steer",
			Payload: []byte(`{"message":"继续吗？"}`),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// mergedPR builds a merged PR record with the given task identity; the head
// SHA is deliberately unrelated to any reviewed SHA to model an external merge.
func mergedPR(number int, branch, base string) merge.PullRequest {
	return merge.PullRequest{
		Number: number, URL: fmt.Sprintf("https://example.test/pull/%d", number),
		State: "merged", HeadBranch: branch, BaseBranch: base,
		HeadSHA: "external-merged-8f2c41aa", BaseSHA: "base9999shaft",
	}
}

func TestLeadPreflightConvergesProvenMerge(t *testing.T) {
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
	repo := testRepo("unused")
	host := &reconHost{t: t, pr: mergedPR(21, ws.Branch, repo.BaseBranch), failIssue: true}
	task := newReconTask(t, db, ws.Branch, func(latest *store.Task) {
		latest.PRNumber = 21
		latest.ReconcileReason = "过期的对账原因"
		latest.ReconcileAction = "resume"
		latest.BaseDriftRounds = 2
	})
	seededLeadActor(t, db, repo, ws, task.ID)
	ckPath, err := writeLeadCheckpoint(logs, task.ID, ws, ws.BaseSHA, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	rw := &reconWorktrees{Worktrees: w}
	engine := &Engine{Store: db, GitHub: host, Worktrees: rw, LogRoot: logs}
	if err := engine.lead(ctx, &task, repo); err != nil {
		t.Fatalf("lead preflight: %v", err)
	}
	if task.State != store.Merged || task.PRURL != host.pr.URL {
		t.Fatalf("proven merge did not converge the task: %+v", task)
	}
	if task.PendingEffect != "" || task.ReconcileReason != "" || task.ReconcileAction != "" || task.BaseDriftRounds != 0 {
		t.Fatalf("stale journal and reconcile bookkeeping survived the convergence: %+v", task)
	}
	if host.getPRs != 1 || host.getIssues != 0 || rw.prepares != 0 || rw.commits != 0 || rw.pushes != 0 {
		t.Fatalf("preflight boundary violated: getPRs=%d getIssues=%d prepares=%d commits=%d pushes=%d",
			host.getPRs, host.getIssues, rw.prepares, rw.commits, rw.pushes)
	}
	actor, err := db.Actor(ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil || actor.State != store.ActorClosed {
		t.Fatalf("lead actor was not closed by the finalization: %+v (%v)", actor, err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		messages, err := tx.PendingActorMessages(task.ID, store.LeadActorID(task.ID))
		if err != nil {
			return err
		}
		if len(messages) != 0 {
			return fmt.Errorf("lead mailbox kept %d messages", len(messages))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ckPath); !os.IsNotExist(err) {
		t.Fatalf("stale lead checkpoint survived the preflight convergence: %v", err)
	}
}

func TestLeadPreflightRejectsMergedIdentityMismatch(t *testing.T) {
	ctx := t.Context()
	root, _ := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := newWorktrees(t, newOriginRepo(t))
	repo := testRepo("unused")
	host := &reconHost{t: t, pr: mergedPR(22, "clickvibe/other-branch", repo.BaseBranch)}
	task := newReconTask(t, db, "clickvibe/issue-22", func(latest *store.Task) { latest.PRNumber = 22 })
	rw := &reconWorktrees{Worktrees: w}
	engine := &Engine{Store: db, GitHub: host, Worktrees: rw}
	err = engine.lead(ctx, &task, repo)
	if err == nil || !strings.Contains(err.Error(), "identity does not match") {
		t.Fatalf("mismatched merged PR identity was not rejected: %v", err)
	}
	if task.State != store.Running || task.PRNumber != 22 {
		t.Fatalf("rejection mutated the task: %+v", task)
	}
	if rw.prepares != 0 || host.getIssues != 0 {
		t.Fatalf("rejection must precede preparation and issue reads: prepares=%d issues=%d", rw.prepares, host.getIssues)
	}
}

func TestLeadPreflightClosedUnmergedPausesForHuman(t *testing.T) {
	ctx := t.Context()
	root, _ := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := newWorktrees(t, newOriginRepo(t))
	ws := mustPrepare(t, w, 23)
	repo := testRepo("unused")
	host := &reconHost{t: t, pr: merge.PullRequest{Number: 23, URL: "https://example.test/pull/23",
		State: "closed", HeadBranch: ws.Branch, BaseBranch: repo.BaseBranch,
		HeadSHA: "abcdef1234567890", BaseSHA: "base9999shaft"}}
	task := newReconTask(t, db, ws.Branch, func(latest *store.Task) { latest.PRNumber = 23 })
	rw := &reconWorktrees{Worktrees: w}
	engine := &Engine{Store: db, GitHub: host, Worktrees: rw}
	if err := engine.lead(ctx, &task, repo); err != nil {
		t.Fatalf("lead preflight: %v", err)
	}
	if task.State != store.NeedsInput || task.ResumeState != store.Running {
		t.Fatalf("closed PR did not pause for a human choice: %+v", task)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"已关闭且未合入", "重新打开", "无需继续改动", "23"} {
		if !strings.Contains(attention.Prompt, want) {
			t.Fatalf("closed-PR prompt %q misses %q", attention.Prompt, want)
		}
	}
	// The generic cancel command is deliberately not offered: the Feishu
	// channel rejects /cancel while a task is in needs_input, and an explicit
	// no-change closure is the correct way to end the task here.
	for _, forbidden := range []string{"/cancel", "取消操作", "取消任务"} {
		if strings.Contains(attention.Prompt, forbidden) {
			t.Fatalf("closed-PR prompt advertises an invalid generic cancel %q: %s", forbidden, attention.Prompt)
		}
	}
	if rw.prepares != 0 || rw.commits != 0 || host.getIssues != 0 {
		t.Fatalf("closed PR must not prepare, commit or read issues: prepares=%d commits=%d issues=%d",
			rw.prepares, rw.commits, host.getIssues)
	}
}

func TestLeadPreflightClosedPRAllowsLeadAfterHumanReply(t *testing.T) {
	ctx := t.Context()
	root, _ := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := newWorktrees(t, newOriginRepo(t))
	ws := mustPrepare(t, w, 26)
	repo := testRepo("unused")
	host := &reconHost{t: t, issueErr: errors.New("fixture: stop after the preflight"),
		pr: merge.PullRequest{Number: 26, URL: "https://example.test/pull/26",
			State: "closed", HeadBranch: ws.Branch, BaseBranch: repo.BaseBranch,
			HeadSHA: "abcdef1234567890", BaseSHA: "base9999shaft"}}
	task := newReconTask(t, db, ws.Branch, func(latest *store.Task) {
		latest.PRNumber = 26
		latest.ReplyText = "已重新打开 PR，继续修复"
	})
	rw := &reconWorktrees{Worktrees: w}
	engine := &Engine{Store: db, GitHub: host, Worktrees: rw}
	// After a human reply the Lead is allowed to run: the preflight must not
	// re-pause on every answer. The stopping issue fake proves the preflight
	// handed control to the ordinary Lead flow.
	if err := engine.lead(ctx, &task, repo); err == nil || !strings.Contains(err.Error(), "stop after the preflight") {
		t.Fatalf("human reply did not re-enter the Lead flow: %v", err)
	}
	if task.State != store.Running {
		t.Fatalf("re-entry mutated the task: %+v", task)
	}
	if _, err := db.OpenAttention(ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("re-entry created an attention: %v", err)
	}
	if host.getPRs != 1 || host.getIssues != 1 {
		t.Fatalf("re-entry read boundaries wrong: getPRs=%d getIssues=%d", host.getPRs, host.getIssues)
	}
}

func TestLeadPreflightPRFailureSurfacesSanitizedCause(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	calls := filepath.Join(dir, "gh-calls")
	writeScript(t, dir, "gh", fmt.Sprintf(`#!/bin/sh
printf 'gh: api token ghp_supersecrettokenvalue HTTP 404 (Not Found)\n' >&2
echo run >> %q
exit 1
`, calls))
	root, _ := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := config.Repo{Repo: "octo/demo", BaseBranch: "main"}
	task := newReconTask(t, db, "clickvibe/issue-33", func(latest *store.Task) { latest.PRNumber = 33 })
	// Exercise the production GitHub client end to end, including its
	// single-line, credential-redacted CLI failure contract.
	engine := &Engine{Store: db, GitHub: github.New(nil), Worktrees: newWorktrees(t, newOriginRepo(t))}
	err = engine.lead(ctx, &task, repo)
	if err == nil || !strings.Contains(err.Error(), "recheck recorded PR #33") ||
		!strings.Contains(err.Error(), "GitHub CLI exited with status 1") ||
		!strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("PR preflight failure lost the sanitized CLI cause with PR context: %v", err)
	}
	if strings.Contains(err.Error(), "supersecrettokenvalue") {
		t.Fatalf("PR preflight failure leaked credentials: %v", err)
	}
	if task.State != store.Running {
		t.Fatalf("failed preflight mutated the task: %+v", task)
	}
	data, readErr := os.ReadFile(calls)
	if readErr != nil || len(strings.Split(strings.TrimSpace(string(data)), "\n")) != 1 {
		t.Fatalf("preflight must run exactly one gh read before any issue read: %v (%q)", readErr, data)
	}
	// The startup failure keeps the existing reconcile handling: the
	// sanitized cause lands in the reconcile notification, never in a
	// needs_input prompt and never with a misleading slash command.
	if err := engine.fail(ctx, task, err); err != nil {
		t.Fatalf("startup preflight failure did not reconcile: %v", err)
	}
	stored, err := db.Task(ctx, task.ID)
	if err != nil || stored.State != store.Reconcile || stored.ReconcileAction != "" {
		t.Fatalf("startup PR failure did not pause for reconcile: %+v (%v)", stored, err)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil || attention.Kind != "reconcile_required" {
		t.Fatalf("startup PR failure notification is not reconcile_required: %+v (%v)", attention, err)
	}
	if !strings.Contains(attention.Prompt, "HTTP 404") || strings.Contains(attention.Prompt, "supersecrettokenvalue") {
		t.Fatalf("reconcile notification lost the sanitized cause or leaked credentials: %s", attention.Prompt)
	}
}

func TestProvenMergedPRSkipsReadWithoutPR(t *testing.T) {
	host := &reconHost{t: t, pr: mergedPR(1, "clickvibe/issue-1", "main"), failIssue: true}
	engine := &Engine{GitHub: host}
	pr, merged, err := engine.provenMergedPR(t.Context(), &store.Task{PRNumber: 0}, testRepo("unused"))
	if err != nil || merged {
		t.Fatalf("PRNumber == 0 must not read or converge: pr=%+v merged=%v err=%v", pr, merged, err)
	}
	if host.getPRs != 0 {
		t.Fatalf("PRNumber == 0 triggered %d PR reads", host.getPRs)
	}
}

func TestRunPhaseProvenMergeClearsStalePendingEffect(t *testing.T) {
	ctx := t.Context()
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := newWorktrees(t, newOriginRepo(t))
	repo := testRepo("unused")
	host := &reconHost{t: t, pr: mergedPR(24, "clickvibe/issue-24", repo.BaseBranch)}
	task := newReconTask(t, db, "clickvibe/issue-24", func(latest *store.Task) {
		latest.PRNumber = 24
		latest.PendingEffect = "push:stale0000sha"
	})
	// The interrupted delivery attempt left its Lead checkpoint behind; the
	// durable merge in the pending-effect path must serve it too.
	ckPath, err := writeLeadCheckpoint(logs, task.ID, Workspace{Dir: "d", Branch: task.Branch}, "before", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	engine := &Engine{Store: db, GitHub: host, Worktrees: &reconWorktrees{Worktrees: w}, LogRoot: logs}
	if err := engine.runPhase(ctx, &task, repo); err != nil {
		t.Fatalf("runPhase: %v", err)
	}
	if task.State != store.Merged || task.PendingEffect != "" {
		t.Fatalf("proven merge did not clear the stale pending effect: %+v", task)
	}
	if host.getPRs != 1 {
		t.Fatalf("runPhase performed %d PR reads, want exactly the preflight one", host.getPRs)
	}
	if _, err := os.Stat(ckPath); !os.IsNotExist(err) {
		t.Fatalf("stale lead checkpoint survived the pending-effect merge: %v", err)
	}

	// A merged PR with a foreign identity is rejected without any terminal
	// transition and without bypassing the journal record.
	host2 := &reconHost{t: t, pr: mergedPR(46, "clickvibe/other", repo.BaseBranch)}
	task2 := newReconTask(t, db, "clickvibe/issue-46", func(latest *store.Task) {
		latest.PRNumber = 46
		latest.PendingEffect = "push:stale0000sha"
	})
	ckPath2, err := writeLeadCheckpoint(logs, task2.ID, Workspace{Dir: "d", Branch: task2.Branch}, "before", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	engine2 := &Engine{Store: db, GitHub: host2, Worktrees: &reconWorktrees{Worktrees: w}, LogRoot: logs}
	if err := engine2.runPhase(ctx, &task2, repo); err == nil || !strings.Contains(err.Error(), "identity does not match") {
		t.Fatalf("mismatched merged PR was not rejected: %v", err)
	}
	if task2.State != store.Running || task2.PendingEffect != "push:stale0000sha" {
		t.Fatalf("rejection mutated the task or its journal record: %+v", task2)
	}
	if _, err := os.Stat(ckPath2); err != nil {
		t.Fatalf("rejection served the lead checkpoint: %v", err)
	}
}

func TestRunPhaseKeepsJournalRecoveryWhenPRUnmerged(t *testing.T) {
	ctx := t.Context()
	root, _ := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := newWorktrees(t, newOriginRepo(t))
	repo := testRepo("unused")
	host := &reconHost{t: t,
		pr: merge.PullRequest{Number: 25, URL: "https://example.test/pull/25",
			State: "open", HeadBranch: "clickvibe/issue-25", BaseBranch: repo.BaseBranch},
		branchSHA: func(string) (string, bool, error) { return "", false, nil },
	}
	task := newReconTask(t, db, "clickvibe/issue-25", func(latest *store.Task) {
		latest.PRNumber = 25
		latest.PendingEffect = "push:deadbeefcafe"
		latest.ReconcileAction = "resume"
	})
	engine := &Engine{Store: db, GitHub: host, Worktrees: &reconWorktrees{Worktrees: w}}
	err = engine.runPhase(ctx, &task, repo)
	// The unmerged PR must not bypass journal recovery: recoverPush reports
	// that GitHub never confirmed the journaled push.
	if err == nil || !strings.Contains(err.Error(), "did not confirm the recorded push") {
		t.Fatalf("journal recovery was bypassed or lost its cause: %v", err)
	}
	if task.State != store.Running || task.PendingEffect != "push:deadbeefcafe" {
		t.Fatalf("recovery attempt mutated the task: %+v", task)
	}
}

// concludeFixture prepares a real local Lead worktree with one pre-turn
// commit, its checkpoint, a seeded (running) Lead actor with one pending
// mailbox message and a claimed running task; the returned counters prove the
// closure never touches delivery.
func concludeFixture(t *testing.T, number int) (*Engine, *reconHost, *reconWorktrees, Workspace, string, string, *store.Store, store.Task, config.Repo) {
	t.Helper()
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ws := mustPrepare(t, w, number)
	repo := testRepo("unused")
	task := newReconTask(t, db, ws.Branch, func(latest *store.Task) {
		latest.IssueNumber = number
		latest.PRNumber = number
		latest.ReplyText = "无需继续改动，结单"
	})
	seededLeadActor(t, db, repo, ws, task.ID)
	// A pre-turn commit is allowed to remain: freeze the checkpoint after it.
	if err := os.WriteFile(filepath.Join(ws.Dir, "earlier.txt"), []byte("earlier\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	before, err := w.Head(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	ckPath, err := writeLeadCheckpoint(logs, task.ID, ws, before, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	host := &reconHost{t: t}
	rw := &reconWorktrees{Worktrees: w}
	engine := &Engine{Store: db, GitHub: host, Worktrees: rw, LogRoot: logs}
	return engine, host, rw, ws, before, ckPath, db, task, repo
}

func TestConcludeNoChangesCancelsWithoutDelivery(t *testing.T) {
	ctx := t.Context()
	engine, host, rw, ws, before, ckPath, db, task, repo := concludeFixture(t, 31)
	host.failIssue = true
	// A no-PR task closes without any remote read at all.
	task.PRNumber = 0
	if err := engine.concludeNoChanges(ctx, &task, repo, ws, before, ckPath); err != nil {
		t.Fatalf("concludeNoChanges: %v", err)
	}
	if task.State != store.Cancelled || task.ResumeState != "" || task.ReconcileReason != "" ||
		task.ReconcileAction != "" || task.PendingEffect != "" {
		t.Fatalf("human-confirmed closure did not cancel cleanly: %+v", task)
	}
	if rw.commits != 0 || rw.pushes != 0 || host.getPRs != 0 {
		t.Fatalf("no_changes closure touched delivery or GitHub: commits=%d pushes=%d getPRs=%d",
			rw.commits, rw.pushes, host.getPRs)
	}
	if _, err := os.Stat(ws.Dir); !os.IsNotExist(err) {
		t.Fatalf("cancelled closure kept the retained worktree: %v", err)
	}
	if _, err := os.Stat(ckPath); !os.IsNotExist(err) {
		t.Fatalf("cancelled closure kept the lead checkpoint: %v", err)
	}
	// The terminal closure atomically closes the remaining Lead actor and
	// drops its mailbox, exactly like the merged finalization.
	actor, err := db.Actor(ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil || actor.State != store.ActorClosed {
		t.Fatalf("cancelled closure did not close the lead actor: %+v (%v)", actor, err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		messages, err := tx.PendingActorMessages(task.ID, store.LeadActorID(task.ID))
		if err != nil {
			return err
		}
		if len(messages) != 0 {
			return fmt.Errorf("cancelled closure kept %d mailbox messages", len(messages))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stored, err := db.Task(ctx, task.ID)
	if err != nil || stored.State != store.Cancelled {
		t.Fatalf("closure was not persisted: %+v (%v)", stored, err)
	}
}

func TestConcludeNoChangesMergesProvenPR(t *testing.T) {
	ctx := t.Context()
	engine, host, rw, ws, before, ckPath, db, task, repo := concludeFixture(t, 32)
	host.pr = mergedPR(32, ws.Branch, repo.BaseBranch)
	if err := engine.concludeNoChanges(ctx, &task, repo, ws, before, ckPath); err != nil {
		t.Fatalf("concludeNoChanges: %v", err)
	}
	if task.State != store.Merged || task.PendingEffect != "" {
		t.Fatalf("proven merge was not finalized at the explicit closure: %+v", task)
	}
	if rw.commits != 0 || rw.pushes != 0 {
		t.Fatalf("merged closure ran delivery mutations: commits=%d pushes=%d", rw.commits, rw.pushes)
	}
	actor, err := db.Actor(ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil || actor.State != store.ActorClosed {
		t.Fatalf("merged closure did not close the lead actor: %+v (%v)", actor, err)
	}
	if _, err := os.Stat(ws.Dir); err != nil {
		t.Fatalf("merged closure removed the retained worktree: %v", err)
	}
	if _, err := os.Stat(ckPath); !os.IsNotExist(err) {
		t.Fatalf("merged closure kept the lead checkpoint: %v", err)
	}
}

func TestConcludeNoChangesWorkspaceGuard(t *testing.T) {
	for _, tc := range []struct {
		name     string
		dirty    bool
		newHead  bool
		wantPart string
	}{
		{"untracked-edit", true, false, "staged, tracked or untracked edits"},
		{"new-commit", false, true, "HEAD moved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, host, rw, ws, before, ckPath, db, task, repo := concludeFixture(t, 34)
			if tc.dirty {
				if err := os.WriteFile(filepath.Join(ws.Dir, "stray.txt"), []byte("dirty\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.newHead {
				if err := os.WriteFile(filepath.Join(ws.Dir, "late.txt"), []byte("late\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if _, err := rw.Commit(t.Context(), ws); err != nil {
					t.Fatal(err)
				}
			}
			err := engine.concludeNoChanges(t.Context(), &task, repo, ws, before, ckPath)
			if err == nil || !strings.Contains(err.Error(), tc.wantPart) {
				t.Fatalf("workspace guard missed %s: %v", tc.name, err)
			}
			if task.State != store.Running {
				t.Fatalf("guard failure must not transition the task: %+v", task)
			}
			if host.getPRs != 0 {
				t.Fatalf("guard must precede the PR recheck: %d reads", host.getPRs)
			}
			latest, err := db.Task(t.Context(), task.ID)
			if err != nil || latest.State != store.Running {
				t.Fatalf("guard failure mutated the stored task: %+v (%v)", latest, err)
			}
			if rw.pushes != 0 {
				t.Fatal("guard failure ran delivery mutations")
			}
			if _, err := os.Stat(ckPath); err != nil {
				t.Fatalf("guard failure served the lead checkpoint: %v", err)
			}
		})
	}
}

func TestConcludeNoChangesClosedUnmergedCancels(t *testing.T) {
	engine, host, rw, ws, before, ckPath, _, task, repo := concludeFixture(t, 36)
	host.pr = merge.PullRequest{Number: 36, URL: "https://example.test/pull/36",
		State: "closed", HeadBranch: ws.Branch, BaseBranch: repo.BaseBranch,
		HeadSHA: "abcdef1234567890", BaseSHA: "base9999shaft"}
	if err := engine.concludeNoChanges(t.Context(), &task, repo, ws, before, ckPath); err != nil {
		t.Fatalf("concludeNoChanges: %v", err)
	}
	if task.State != store.Cancelled {
		t.Fatalf("verified closed-unmerged PR did not finish cancelled: %+v", task)
	}
	if host.getPRs != 1 {
		t.Fatalf("explicit closure performed %d PR reads, want exactly the closure recheck", host.getPRs)
	}
	if rw.commits != 0 || rw.pushes != 0 {
		t.Fatal("cancelled closure ran delivery mutations")
	}
	if _, err := os.Stat(ws.Dir); !os.IsNotExist(err) {
		t.Fatalf("cancelled closure kept the retained worktree: %v", err)
	}
	if _, err := os.Stat(ckPath); !os.IsNotExist(err) {
		t.Fatalf("cancelled closure kept the lead checkpoint: %v", err)
	}
}

func TestConcludeNoChangesRejectsUnmergedIdentityMismatch(t *testing.T) {
	engine, host, rw, ws, before, ckPath, db, task, repo := concludeFixture(t, 37)
	host.pr = merge.PullRequest{Number: 37, URL: "https://example.test/pull/37",
		State: "open", HeadBranch: "clickvibe/other-branch", BaseBranch: repo.BaseBranch,
		HeadSHA: "abcdef1234567890", BaseSHA: "base9999shaft"}
	err := engine.concludeNoChanges(t.Context(), &task, repo, ws, before, ckPath)
	if err == nil || !strings.Contains(err.Error(), "identity does not match") {
		t.Fatalf("unmerged identity mismatch was not verified before cancelling: %v", err)
	}
	if task.State != store.Running {
		t.Fatalf("identity mismatch transitioned the task: %+v", task)
	}
	stored, err := db.Task(t.Context(), task.ID)
	if err != nil || stored.State != store.Running {
		t.Fatalf("identity mismatch persisted a transition: %+v (%v)", stored, err)
	}
	if rw.commits != 0 || rw.pushes != 0 {
		t.Fatal("rejected closure ran delivery mutations")
	}
	if _, err := os.Stat(ckPath); err != nil {
		t.Fatalf("rejected closure served the lead checkpoint: %v", err)
	}
}
func TestConcludeNoChangesRequiresPersistedReply(t *testing.T) {
	engine, _, rw, ws, before, _, db, task, repo := concludeFixture(t, 35)
	// Clear the persisted human reply behind the closure's back to prove it
	// refuses the explicit no-change closure without one.
	if _, err := db.UpdateTask(t.Context(), task.ID, store.Running, func(latest *store.Task) error {
		latest.ReplyText = ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	task = current
	if err := engine.concludeNoChanges(t.Context(), &task, repo, ws, before, ""); err == nil ||
		!strings.Contains(err.Error(), "persisted human reply") {
		t.Fatalf("no_changes closure accepted without a persisted human reply: %v", err)
	}
	if task.State != store.Running {
		t.Fatalf("missing reply mutated the task: %+v", task)
	}
	if rw.commits != 0 || rw.pushes != 0 {
		t.Fatal("rejected closure ran delivery mutations")
	}
}

func TestPauseNoChangesAsksForConcreteChanges(t *testing.T) {
	ctx := t.Context()
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := newWorktrees(t, newOriginRepo(t))
	repo := testRepo("unused")
	host := &reconHost{t: t, pr: merge.PullRequest{Number: 41, URL: "https://example.test/pull/41",
		State: "open", HeadBranch: "clickvibe/issue-41", BaseBranch: repo.BaseBranch}}
	task := newReconTask(t, db, "clickvibe/issue-41", func(latest *store.Task) { latest.PRNumber = 41 })
	ckPath, err := writeLeadCheckpoint(logs, task.ID, Workspace{Dir: "d", Branch: task.Branch}, "before", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	engine := &Engine{Store: db, GitHub: host, Worktrees: &reconWorktrees{Worktrees: w}, LogRoot: logs}
	if err := engine.pauseNoChanges(ctx, &task, repo, ErrNoChanges, ckPath); err != nil {
		t.Fatalf("pauseNoChanges: %v", err)
	}
	if task.State != store.NeedsInput || task.ResumeState != store.Running {
		t.Fatalf("ErrNoChanges did not pause for input: %+v", task)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"no changes relative to base", "无需继续改动", "具体改动"} {
		if !strings.Contains(attention.Prompt, want) {
			t.Fatalf("ErrNoChanges prompt %q misses %q", attention.Prompt, want)
		}
	}
	for _, forbidden := range []string{"/resume", "/resolve-unmerged", "/resolve_unmerged"} {
		if strings.Contains(attention.Prompt, forbidden) {
			t.Fatalf("ErrNoChanges prompt advertises blind recovery %q: %s", forbidden, attention.Prompt)
		}
	}
	if _, err := os.Stat(ckPath); !os.IsNotExist(err) {
		t.Fatalf("paused task kept the served checkpoint: %v", err)
	}
}

func TestPauseNoChangesConvergesProvenMerge(t *testing.T) {
	ctx := t.Context()
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := newWorktrees(t, newOriginRepo(t))
	repo := testRepo("unused")
	host := &reconHost{t: t, pr: mergedPR(42, "clickvibe/issue-42", repo.BaseBranch)}
	task := newReconTask(t, db, "clickvibe/issue-42", func(latest *store.Task) { latest.PRNumber = 42 })
	ckPath, err := writeLeadCheckpoint(logs, task.ID, Workspace{Dir: "d", Branch: task.Branch}, "before", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	engine := &Engine{Store: db, GitHub: host, Worktrees: &reconWorktrees{Worktrees: w}, LogRoot: logs}
	if err := engine.pauseNoChanges(ctx, &task, repo, ErrNoChanges, ckPath); err != nil {
		t.Fatalf("pauseNoChanges: %v", err)
	}
	if task.State != store.Merged || task.ReconcileReason != "" || task.ReconcileAction != "" || task.PendingEffect != "" {
		t.Fatalf("ErrNoChanges with a merged PR did not converge cleanly: %+v", task)
	}
	if _, err := os.Stat(ckPath); !os.IsNotExist(err) {
		t.Fatalf("converged task kept the lead checkpoint: %v", err)
	}
}

// TestEngineFailNoChangesRecheckFailureNotifiesNeedsInput proves the end of
// the failed-recheck flow: pauseNoChanges returns the wrapped two-diagnostic
// error for its caller, and Engine.fail — seeing ErrNoChanges on a Running
// task with no pending effect — turns it into a needs_input notification with
// the useful choices instead of the generic reconcile slash-command prompt.
func TestEngineFailNoChangesRecheckFailureNotifiesNeedsInput(t *testing.T) {
	ctx := t.Context()
	root, _ := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task := newReconTask(t, db, "clickvibe/issue-47", func(latest *store.Task) { latest.PRNumber = 47 })
	engine := &Engine{Store: db, Worktrees: &reconWorktrees{Worktrees: newWorktrees(t, newOriginRepo(t))}}
	// Exactly what pauseNoChanges returns when the PR recheck fails: both
	// diagnostics wrapped, still matching ErrNoChanges for errors.Is.
	cause := fmt.Errorf("%w (recheck recorded PR #47: GitHub CLI exited with status 1: snapshot lost)", ErrNoChanges)
	if err := engine.fail(ctx, task, cause); err != nil {
		t.Fatalf("fail: %v", err)
	}
	stored, err := db.Task(ctx, task.ID)
	if err != nil || stored.State != store.NeedsInput || stored.ResumeState != store.Running {
		t.Fatalf("failed recheck did not pause for input: %+v (%v)", stored, err)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil || attention.Kind != "needs_input" {
		t.Fatalf("failed recheck notification is not needs_input: %+v (%v)", attention, err)
	}
	for _, want := range []string{"no changes relative to base", "无需继续改动", "snapshot lost", "具体改动"} {
		if !strings.Contains(attention.Prompt, want) {
			t.Fatalf("failed recheck notification %q misses %q", attention.Prompt, want)
		}
	}
	for _, forbidden := range []string{"/resume", "/resolve-unmerged", "/resolve_unmerged"} {
		if strings.Contains(attention.Prompt, forbidden) {
			t.Fatalf("failed recheck notification advertises slash recovery %q: %s", forbidden, attention.Prompt)
		}
	}
}

func TestPauseNoChangesPRFailureJoinsDiagnostics(t *testing.T) {
	ctx := t.Context()
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := newWorktrees(t, newOriginRepo(t))
	repo := testRepo("unused")
	host := &reconHost{t: t, getPRErr: errors.New("read PR #43: GitHub CLI exited with status 1: snapshot lost")}
	task := newReconTask(t, db, "clickvibe/issue-43", func(latest *store.Task) { latest.PRNumber = 43 })
	ckPath, err := writeLeadCheckpoint(logs, task.ID, Workspace{Dir: "d", Branch: task.Branch}, "before", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	engine := &Engine{Store: db, GitHub: host, Worktrees: &reconWorktrees{Worktrees: w}, LogRoot: logs}
	err = engine.pauseNoChanges(ctx, &task, repo, ErrNoChanges, ckPath)
	if err == nil || !errors.Is(err, ErrNoChanges) ||
		!strings.Contains(err.Error(), "recheck recorded PR #43") ||
		!strings.Contains(err.Error(), "snapshot lost") {
		t.Fatalf("failed recheck lost one of the two diagnostics: %v", err)
	}
	if task.State != store.Running {
		t.Fatalf("failed recheck claimed a terminal state: %+v", task)
	}
	if _, err := os.Stat(ckPath); err != nil {
		t.Fatalf("failed recheck served the lead checkpoint: %v", err)
	}
}

func TestPauseNoChangesClosedPRPausesForHuman(t *testing.T) {
	ctx := t.Context()
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := newWorktrees(t, newOriginRepo(t))
	repo := testRepo("unused")
	host := &reconHost{t: t, pr: merge.PullRequest{Number: 44, URL: "https://example.test/pull/44",
		State: "closed", HeadBranch: "clickvibe/issue-44", BaseBranch: repo.BaseBranch}}
	task := newReconTask(t, db, "clickvibe/issue-44", func(latest *store.Task) { latest.PRNumber = 44 })
	ckPath, err := writeLeadCheckpoint(logs, task.ID, Workspace{Dir: "d", Branch: task.Branch}, "before", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	engine := &Engine{Store: db, GitHub: host, Worktrees: &reconWorktrees{Worktrees: w}, LogRoot: logs}
	if err := engine.pauseNoChanges(ctx, &task, repo, ErrNoChanges, ckPath); err != nil {
		t.Fatalf("pauseNoChanges: %v", err)
	}
	if task.State != store.NeedsInput {
		t.Fatalf("closed-unmerged PR did not pause: %+v", task)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil || !strings.Contains(attention.Prompt, "已关闭且未合入") {
		t.Fatalf("closed PR pause lost its prompt: %+v (%v)", attention, err)
	}
	// The no-change diagnostic must survive the closed-PR pause.
	for _, want := range []string{"no changes relative to base", "重新打开", "无需继续改动"} {
		if !strings.Contains(attention.Prompt, want) {
			t.Fatalf("ErrNoChanges closed-PR prompt %q misses %q", attention.Prompt, want)
		}
	}
	// The explicit no-change closure must additionally offer reopen or the
	// explicit closure choice, never a generic cancel.
	for _, forbidden := range []string{"/cancel", "取消操作", "取消任务"} {
		if strings.Contains(attention.Prompt, forbidden) {
			t.Fatalf("ErrNoChanges closed-PR prompt advertises an invalid generic cancel %q: %s", forbidden, attention.Prompt)
		}
	}
	if task.State == store.Merged {
		t.Fatal("closed-unmerged PR became merged")
	}
}

func TestParseLeadResultNoChangesProtocol(t *testing.T) {
	valid := []string{
		`{"status":"no_changes","summary":"无需继续改动，关联 PR 已合入"}`,
		"```json\n" + `{"status":"no_changes","summary":"no further code is needed"}` + "\n```",
	}
	for _, raw := range valid {
		res, err := parseLeadResult(raw)
		if err != nil || res.Status != "no_changes" {
			t.Errorf("valid no_changes rejected: %q: %v (%+v)", raw, err, res)
		}
	}
	invalid := []string{
		`{"status":"no_changes","summary":"   "}`,
		`{"status":"no_changes"}`,
		`{"status":"no_changes","summary":"ok","question":"still open?"}`,
		`{"status":"no_changes","summary":"ok","options":["a"]}`,
		`{"status":"no_changes","summary":"ok","pr_body":"must not carry a PR body"}`,
	}
	for _, raw := range invalid {
		if _, err := parseLeadResult(raw); err == nil {
			t.Errorf("invalid no_changes accepted: %q", raw)
		}
	}
	// Existing verdicts stay compatible.
	for _, raw := range []string{
		`{"status":"done","summary":"done"}`,
		`{"status":"needs_input","question":"Which plan?","options":["a","b"]}`,
	} {
		if _, err := parseLeadResult(raw); err != nil {
			t.Errorf("existing verdict broke: %q: %v", raw, err)
		}
	}
}

// reconDriver is a minimal session driver whose first turn applies the
// scripted worktree edit and emits the scripted result text, so controlLead
// runs end to end against the real controller.
type reconDriver struct {
	events chan SessionEvent
	result string
	edit   func(workDir string) error
	cfg    SessionConfig
}

func (d *reconDriver) Start(_ context.Context, cfg SessionConfig) error {
	d.cfg = cfg
	return nil
}

func (d *reconDriver) Send(_ context.Context, _ string, _ SendMode) error {
	d.events <- SessionEvent{Kind: SessionTurnStarted, SessionID: "recon-session"}
	if d.edit != nil {
		if err := d.edit(d.cfg.WorkDir); err != nil {
			d.events <- SessionEvent{Kind: SessionTurnFinished, Err: err, SessionID: "recon-session"}
			return nil
		}
	}
	d.events <- SessionEvent{Kind: SessionTurnFinished, Text: d.result, SessionID: "recon-session"}
	return nil
}

func (d *reconDriver) Abort(context.Context) error { return nil }
func (d *reconDriver) Close() error                { close(d.events); return nil }
func (d *reconDriver) Events() <-chan SessionEvent { return d.events }
func (d *reconDriver) SessionID() string           { return "recon-session" }
func (d *reconDriver) ProcessInfo() (int, string)  { return 0, "" }

// TestControlLeadHoldsDeliveryOnClosedStartupPR drives controlLead end to end
// against the real controller with an ordinary done verdict: while the
// startup PR snapshot is closed-unmerged, the attempted delivery must not
// commit or push — it pauses again with the closed-PR instructions until the
// human reopens the PR or confirms the no-change closure.
func TestControlLeadHoldsDeliveryOnClosedStartupPR(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ws := mustPrepare(t, w, 51)
	repo := testRepo("unused")
	host := &reconHost{t: t, pr: merge.PullRequest{Number: 51, URL: "https://example.test/pull/51",
		State: "closed", HeadBranch: ws.Branch, BaseBranch: repo.BaseBranch,
		HeadSHA: "abcdef1234567890", BaseSHA: "base9999shaft"}}
	task := newReconTask(t, db, ws.Branch, func(latest *store.Task) { latest.PRNumber = 51 })
	before, err := w.Head(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	rw := &reconWorktrees{Worktrees: w}
	driver := &reconDriver{events: make(chan SessionEvent, 4),
		result: `{"status":"done","summary":"改完了"}`,
		edit: func(workDir string) error {
			return os.WriteFile(filepath.Join(workDir, "readme.txt"), []byte("edited\n"), 0o644)
		}}
	engine := &Engine{Store: db, GitHub: host, Worktrees: rw, LogRoot: logs,
		NewDriver: func(config.Role) (SessionDriver, error) { return driver, nil }}
	startup := host.pr
	if err := engine.controlLead(ctx, &task, repo,
		discovery.Issue{Repo: repo.Repo, Number: 51, Title: "fixture", State: "open"},
		ws, before, startup, nil, nil, nil, "", false); err != nil {
		t.Fatalf("controlLead: %v", err)
	}
	if task.State != store.NeedsInput || task.ResumeState != store.Running {
		t.Fatalf("attempted delivery on a closed PR did not pause: %+v", task)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"已关闭且未合入", "重新打开", "交付尝试被拒绝"} {
		if !strings.Contains(attention.Prompt, want) {
			t.Fatalf("closed delivery prompt %q misses %q", attention.Prompt, want)
		}
	}
	if rw.commits != 0 || rw.pushes != 0 {
		t.Fatalf("delivery mutated the remote or committed behind the gate: commits=%d pushes=%d", rw.commits, rw.pushes)
	}
	if host.getPRs != 1 {
		t.Fatalf("closed gate performed %d PR reads, want exactly the recheck", host.getPRs)
	}
	stored, err := db.Task(context.WithoutCancel(ctx), task.ID)
	if err != nil || stored.State != store.NeedsInput {
		t.Fatalf("closed delivery pause was not persisted: %+v (%v)", stored, err)
	}
}
