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
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/recovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// reconHost counts lifecycle reads and post-terminal branch cleanup.
// Delivery mutations other than cleanup fail the test.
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
	failIssue       bool
	getPRs          int
	getIssues       int
	deletedBranches []string
	onLifecycleRead func()
	onDeleteBranch  func(context.Context, config.Repo)
}

func (h *reconHost) GetPRLifecycle(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	if h.onLifecycleRead != nil {
		h.onLifecycleRead()
	}
	return h.GetPR(ctx, repo, number)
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

// CloseIssue keeps the reconciliation host fail-closed: a Lead already-merged
// verdict converges terminally without any Issue write, so a remote close
// attempt here is always a bug.
func (h *reconHost) CloseIssue(context.Context, config.Repo, int) error {
	h.t.Fatal("unexpected source Issue close on a Lead reconciliation path")
	return errors.New("unexpected CloseIssue")
}

// GetCommit keeps the reconciliation host fail-closed: exact commit evidence
// is fetched only by the reviewed merge-delivery proof gate, never on a Lead
// reconciliation path.
func (h *reconHost) GetCommit(context.Context, config.Repo, string) (merge.Commit, error) {
	h.t.Fatal("unexpected merged-commit evidence read on a Lead reconciliation path")
	return merge.Commit{}, errors.New("unexpected GetCommit")
}

func (h *reconHost) GetBranchSHA(_ context.Context, _ config.Repo, branch string) (string, bool, error) {
	if h.branchSHA == nil {
		h.t.Fatal("unexpected GetBranchSHA")
		return "", false, errors.New("unexpected GetBranchSHA")
	}
	return h.branchSHA(branch)
}

func (h *reconHost) DeleteBranch(ctx context.Context, repo config.Repo, branch string) error {
	if h.onDeleteBranch != nil {
		h.onDeleteBranch(ctx, repo)
	}
	h.deletedBranches = append(h.deletedBranches, branch)
	return nil
}

// reconWorktrees counts delivery mutations around the real local Worktrees.
type reconWorktrees struct {
	*Worktrees
	commits     int
	pushes      int
	prepares    int
	failPrepare error
	rounds      []int
	workspace   Workspace
}

func (w *reconWorktrees) Commit(ctx context.Context, ws Workspace) (string, error) {
	w.commits++
	return w.Worktrees.Commit(ctx, ws)
}

func (w *reconWorktrees) PushSHA(ctx context.Context, repo config.Repo, ws Workspace, sha string) error {
	w.pushes++
	return w.Worktrees.PushSHA(ctx, repo, ws, sha)
}

func (w *reconWorktrees) Prepare(ctx context.Context, repo config.Repo, number, round int) (Workspace, error) {
	w.prepares++
	if w.failPrepare != nil {
		return Workspace{}, w.failPrepare
	}
	w.rounds = append(w.rounds, round)
	ws, err := w.Worktrees.Prepare(ctx, repo, number, round)
	if err == nil {
		w.workspace = ws
	}
	return ws, err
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
		SameRepositoryHead: true,
	}
}

// A question a person answers in ordinary words stays open while the task runs
// on that answer. When the Lead then starts and finds the pull request already
// merged, or the Issue closed, the task ends on that finding: the question
// closes with it, or it would outlive the task and keep being polled for the
// answer it already got.
func TestLeadPreflightEndsTheTaskWithItsOpenAttentionClosed(t *testing.T) {
	openPR := func(number int, branch, base string) merge.PullRequest {
		return merge.PullRequest{Number: number, URL: fmt.Sprintf("https://example.test/pull/%d", number),
			State: "open", HeadBranch: branch, BaseBranch: base,
			HeadSHA: "abcdef1234567890", BaseSHA: "base9999shaft"}
	}
	for _, tc := range []struct {
		name  string
		pr    func(number int, branch, base string) merge.PullRequest
		issue discovery.Issue
		end   string
	}{
		{"merged pull request", mergedPR, discovery.Issue{}, store.Merged},
		{"closed Issue", openPR, discovery.Issue{State: "closed"}, store.Cancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root, logs := checkpointDir(t)
			db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			w := newWorktrees(t, newOriginRepo(t))
			repo := testRepo("unused")
			host := &reconHost{t: t, pr: tc.pr(47, "clickvibe/issue-47", repo.BaseBranch), issue: tc.issue}
			task := newReconTask(t, db, "clickvibe/issue-47", func(latest *store.Task) {
				latest.PRNumber = 47
			})
			if err := db.Change(ctx, func(tx *store.Tx) error {
				return tx.NewAttention(task, store.NeedsInput, "审查暂停。请回复情况，Lead 会核对后决定是否复审。")
			}); err != nil {
				t.Fatal(err)
			}
			engine := &Engine{Store: db, GitHub: host, Worktrees: &reconWorktrees{Worktrees: w}, LogRoot: logs}
			if err := engine.lead(ctx, &task, repo); err != nil {
				t.Fatalf("lead preflight: %v", err)
			}
			if task.State != tc.end {
				t.Fatalf("preflight did not end the task: %+v", task)
			}
			if _, err := db.OpenAttention(ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("finished task kept its open attention: %v", err)
			}
			var closed store.Attention
			if err := db.Change(ctx, func(tx *store.Tx) error {
				var err error
				closed, err = tx.LatestAttention(task.ID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if closed.Kind != store.NeedsInput || closed.Status != "resolved" ||
				closed.ResolvedByChannel != "" || closed.Response != "" || closed.ResolvedAt == nil {
				t.Fatalf("the attention left behind: %+v", closed)
			}
		})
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
	repo.Repo = task.Repo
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
	if host.getPRs != 1 || host.getIssues != 0 || rw.prepares != 0 || rw.commits != 0 || rw.pushes != 0 || len(host.deletedBranches) != 0 {
		t.Fatalf("preflight boundary violated: getPRs=%d getIssues=%d prepares=%d commits=%d pushes=%d deletes=%v",
			host.getPRs, host.getIssues, rw.prepares, rw.commits, rw.pushes, host.deletedBranches)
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

func TestLeadLifecycleReadSkipsRequiredChecks(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	log := filepath.Join(dir, "calls")
	writeScript(t, dir, "gh", fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
case "$1 $2" in
  "pr view")
    printf '%%s\n' '{"number":61,"url":"https://example.test/pull/61","state":"OPEN","headRefName":"clickvibe/issue-61","headRefOid":"1111","baseRefName":"main","baseRefOid":"2222","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN"}'
    ;;
  "pr checks")
    printf 'HTTP 403: checks permission denied\n' >&2
    exit 1
    ;;
  *) exit 98 ;;
esac
`, log))
	client := github.New(nil)
	engine := &Engine{GitHub: client}
	task := &store.Task{PRNumber: 61, Branch: "clickvibe/issue-61"}
	repo := config.Repo{Repo: "testorg/project", BaseBranch: "main"}
	pr, merged, err := engine.provenMergedPR(t.Context(), task, repo)
	calls, readErr := os.ReadFile(log)
	if err != nil || readErr != nil || merged || pr.State != "open" {
		t.Fatalf("lifecycle read: PR=%+v merged=%t err=%v calls=%q (%v)", pr, merged, err, calls, readErr)
	}
	want := "pr view 61 --repo testorg/project --json number,url,state,headRefName,headRefOid,baseRefName,baseRefOid,isCrossRepository,mergeCommit\n"
	if string(calls) != want {
		t.Fatalf("unexpected lifecycle CLI calls: %q", calls)
	}
	if _, err := client.GetPR(t.Context(), repo, 61); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("review/merge PR read lost its required-check gate: %v", err)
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
	repo.Repo = task.Repo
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
	if len(host.deletedBranches) != 1 || host.deletedBranches[0] != task.Branch {
		t.Fatalf("stale push recovery cleanup = %v, want %s once", host.deletedBranches, task.Branch)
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
	if task2.State != store.Running || task2.PendingEffect != "push:stale0000sha" || len(host2.deletedBranches) != 0 {
		t.Fatalf("rejection mutated the task, journal or branch: task=%+v deletes=%v", task2, host2.deletedBranches)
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
// commit, its checkpoint and a claimed running task.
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
	repo.Roles.Lead.Backend = config.BackendCodex
	task := newReconTask(t, db, ws.Branch, func(latest *store.Task) {
		latest.IssueNumber = number
		latest.PRNumber = number
	})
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

func claimAfterNoChangesReply(t *testing.T, db *store.Store, task store.Task, reply string) store.Task {
	t.Helper()
	ctx := t.Context()
	if err := db.SetAttention(ctx, task.ID, store.Running, store.NeedsInput, "needs_input", "What should Lead do?"); err != nil {
		t.Fatal(err)
	}
	replyToNeedsInput(t, ctx, db, task.ID, reply)
	claimed, ok, err := db.Claim(ctx, 1, []string{task.Repo})
	if err != nil || !ok {
		t.Fatalf("claim after human reply: ok=%t err=%v", ok, err)
	}
	return claimed
}

func completeNoChangesTurn(t *testing.T, db *store.Store, task store.Task, repo config.Repo, ws Workspace) int64 {
	t.Helper()
	var turn store.ActorTurn
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		actor := newLeadActor(task.ID, repo, filepath.Join(filepath.Dir(ws.Dir), ".lead-sessions"), ws)
		if _, err := tx.Actor(task.ID, actor.ID); errors.Is(err, store.ErrNotFound) {
			if err := tx.CreateActor(&actor); err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else if err := tx.HydrateLeadActor(&actor); err != nil {
			return err
		}
		messages, err := tx.PendingActorMessages(task.ID, actor.ID)
		if err != nil {
			return err
		}
		ids := make([]int64, 0, len(messages))
		for _, message := range messages {
			ids = append(ids, message.ID)
		}
		if err := tx.MarkActorMessagesDelivered(task.ID, actor.ID, ids); err != nil {
			return err
		}
		turn = store.ActorTurn{TaskID: task.ID, ActorID: actor.ID, TriggerKind: "initial"}
		if err := tx.StartActorTurn(&turn, nil); err != nil {
			return err
		}
		actor.State, actor.LastAction = store.ActorIdle, leadDone
		turn.Status = store.TurnDone
		return tx.FinishActorTurn(&turn, actor)
	}); err != nil {
		t.Fatal(err)
	}
	return turn.ID
}

func TestConcludeNoChangesCancelsWithoutDelivery(t *testing.T) {
	ctx := t.Context()
	engine, host, rw, ws, before, ckPath, db, task, repo := concludeFixture(t, 31)
	task = claimAfterNoChangesReply(t, db, task, "无需继续改动，结单")
	turnID := completeNoChangesTurn(t, db, task, repo, ws)
	host.failIssue = true
	// A no-PR task closes without any remote read at all.
	var err error
	task, err = db.UpdateTask(ctx, task.ID, store.Running, func(current *store.Task) error {
		current.PRNumber = 0
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.concludeNoChanges(ctx, &task, repo, ws, before, ckPath, turnID); err != nil {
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
	repo.Repo = task.Repo
	task = claimAfterNoChangesReply(t, db, task, "无需继续改动，结单")
	turnID := completeNoChangesTurn(t, db, task, repo, ws)
	host.pr = mergedPR(32, ws.Branch, repo.BaseBranch)
	if err := engine.concludeNoChanges(ctx, &task, repo, ws, before, ckPath, turnID); err != nil {
		t.Fatalf("concludeNoChanges: %v", err)
	}
	if task.State != store.Merged || task.PendingEffect != "" {
		t.Fatalf("proven merge was not finalized at the explicit closure: %+v", task)
	}
	if rw.commits != 0 || rw.pushes != 0 || len(host.deletedBranches) != 0 {
		t.Fatalf("merged closure ran delivery mutations: commits=%d pushes=%d deletes=%v", rw.commits, rw.pushes, host.deletedBranches)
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
			task = claimAfterNoChangesReply(t, db, task, "无需继续改动，结单")
			turnID := completeNoChangesTurn(t, db, task, repo, ws)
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
			err := engine.concludeNoChanges(t.Context(), &task, repo, ws, before, ckPath, turnID)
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
	engine, host, rw, ws, before, ckPath, db, task, repo := concludeFixture(t, 36)
	task = claimAfterNoChangesReply(t, db, task, "无需继续改动，结单")
	turnID := completeNoChangesTurn(t, db, task, repo, ws)
	host.pr = merge.PullRequest{Number: 36, URL: "https://example.test/pull/36",
		State: "closed", HeadBranch: ws.Branch, BaseBranch: repo.BaseBranch,
		HeadSHA: "abcdef1234567890", BaseSHA: "base9999shaft"}
	if err := engine.concludeNoChanges(t.Context(), &task, repo, ws, before, ckPath, turnID); err != nil {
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
	task = claimAfterNoChangesReply(t, db, task, "无需继续改动，结单")
	turnID := completeNoChangesTurn(t, db, task, repo, ws)
	host.pr = merge.PullRequest{Number: 37, URL: "https://example.test/pull/37",
		State: "open", HeadBranch: "clickvibe/other-branch", BaseBranch: repo.BaseBranch,
		HeadSHA: "abcdef1234567890", BaseSHA: "base9999shaft"}
	err := engine.concludeNoChanges(t.Context(), &task, repo, ws, before, ckPath, turnID)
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
	engine, host, rw, ws, before, _, db, task, repo := concludeFixture(t, 35)
	task = claimAfterNoChangesReply(t, db, task, "无需继续改动，结单")
	turnID := completeNoChangesTurn(t, db, task, repo, ws)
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
	host.pr = mergedPR(35, ws.Branch, repo.BaseBranch)
	if err := engine.concludeNoChanges(t.Context(), &task, repo, ws, before, "", turnID); !errors.Is(err, errUnauthorizedNoChanges) {
		t.Fatalf("no_changes closure accepted without a persisted human reply: %v", err)
	}
	if task.State != store.Running {
		t.Fatalf("missing reply mutated the task: %+v", task)
	}
	if rw.commits != 0 || rw.pushes != 0 {
		t.Fatal("rejected closure ran delivery mutations")
	}
}

func TestLeadNoChangesRequiresCurrentHumanConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name, reply         string
		old, prior, allowed bool
	}{
		{name: "explicit closure", reply: "无需继续改动，结单", allowed: true},
		{name: "defer fix via the mailbox", reply: "暂不修复", prior: true, allowed: true},
		{name: "continue fixing", reply: "继续修复"},
		{name: "embedded confirmation", reply: "请不要回复「无需继续改动，结单」"},
		{name: "confirmation from a previous turn", reply: "无需继续改动，结单", old: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, host, rw, ws, _, _, db, task, repo := concludeFixture(t, 61)
			host.pr = mergedPR(61, ws.Branch, repo.BaseBranch)
			host.pr.State = "closed"
			if tc.prior {
				completeNoChangesTurn(t, db, task, repo, ws)
			}
			if err := engine.pauseClosedPR(t.Context(), &task, host.pr, ""); err != nil {
				t.Fatal(err)
			}
			replyToNeedsInput(t, t.Context(), db, task.ID, tc.reply)
			claimed, ok, err := db.Claim(t.Context(), 1, []string{task.Repo})
			if err != nil || !ok {
				t.Fatalf("claim after human reply: ok=%t err=%v", ok, err)
			}
			if tc.old {
				completeNoChangesTurn(t, db, claimed, repo, ws)
			}
			engine.NewDriver = func(config.Role) (SessionDriver, error) {
				return &reconDriver{events: make(chan SessionEvent, 4),
					result: `{"status":"no_changes","summary":"The human authorized closure"}`}, nil
			}
			runErr := engine.lead(t.Context(), &claimed, repo)
			stored, err := db.Task(t.Context(), task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.allowed {
				if runErr != nil || stored.State != store.Cancelled || host.getPRs != 2 {
					t.Fatalf("current confirmation was not settled: state=%s reads=%d err=%v", stored.State, host.getPRs, runErr)
				}
			} else if runErr == nil || !strings.Contains(runErr.Error(), "unauthorized no_changes") ||
				stored.State != store.Running || host.getPRs != 1 {
				t.Fatalf("invalid confirmation was not rejected: state=%s reads=%d err=%v", stored.State, host.getPRs, runErr)
			}
			if stored.PRBody != "" || rw.commits != 0 || rw.pushes != 0 {
				t.Fatalf("closure attempted delivery: PR body=%q commits=%d pushes=%d", stored.PRBody, rw.commits, rw.pushes)
			}
		})
	}
}

func TestConcludeNoChangesRechecksGuardsAfterPRRead(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*store.Tx, store.Task) error
		want   error
	}{
		{
			name: "unread Lead mailbox input",
			change: func(tx *store.Tx, task store.Task) error {
				_, err := tx.EnqueueActorMessage(store.ActorMessage{
					TaskID: task.ID, ToActorID: store.LeadActorID(task.ID), Kind: "steer",
					Payload: []byte(`{"message":"New work arrived while checking the PR."}`),
				})
				return err
			},
			want: errUndeliveredLeadInput,
		},
		{
			name: "newer attention",
			change: func(tx *store.Tx, task store.Task) error {
				return tx.NewAttention(task, "needs_input", "A new decision is required.")
			},
			want: errUnauthorizedNoChanges,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, host, _, ws, before, checkpoint, db, task, repo := concludeFixture(t, 62)
			task = claimAfterNoChangesReply(t, db, task, "无需继续改动，结单")
			turnID := completeNoChangesTurn(t, db, task, repo, ws)
			host.pr = mergedPR(62, ws.Branch, repo.BaseBranch)
			host.onLifecycleRead = func() {
				if err := db.Change(t.Context(), func(tx *store.Tx) error { return tc.change(tx, task) }); err != nil {
					t.Fatal(err)
				}
			}
			if err := engine.concludeNoChanges(t.Context(), &task, repo, ws, before, checkpoint, turnID); !errors.Is(err, tc.want) {
				t.Fatalf("terminal CAS returned %v, want %v", err, tc.want)
			}
			stored, err := db.Task(t.Context(), task.ID)
			if err != nil || stored.State != store.Running {
				t.Fatalf("PR read race settled the task: %+v (%v)", stored, err)
			}
		})
	}
}

type failingCancelledCleanup struct{ *reconWorktrees }

func (failingCancelledCleanup) Cleanup(context.Context, config.Repo, int) error {
	return errors.New("git worktree remove: fixture permission denied\nghp_supersecrettokenvalue " + strings.Repeat("extra ", 500))
}

func TestEngineRunKeepsCancellationWhenCleanupFails(t *testing.T) {
	engine, host, rw, ws, _, checkpoint, db, task, repo := concludeFixture(t, 64)
	host.pr = mergedPR(64, ws.Branch, repo.BaseBranch)
	host.pr.State = "closed"
	task = claimAfterNoChangesReply(t, db, task, "无需继续改动，结单")
	engine.Worktrees = failingCancelledCleanup{rw}
	engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return repo, nil }
	lead := newMockDetached()
	engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession { return lead }}
	var logs bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- engine.Run(ctx, task) }()
	nextValue(t, ctx, lead.initial)
	lead.finish(t, `{"status":"no_changes","summary":"The human authorized closure"}`)
	if err := nextValue(t, ctx, done); err != nil {
		t.Fatalf("run: %v", err)
	}
	stored, err := db.Task(t.Context(), task.ID)
	if err != nil || stored.State != store.Cancelled || stored.ResumeState != "" || stored.ReconcileReason != "" {
		t.Fatalf("cleanup failure reopened cancellation: %+v (%v)", stored, err)
	}
	actor, err := db.Actor(t.Context(), task.ID, store.LeadActorID(task.ID))
	if err != nil || actor.State != store.ActorClosed {
		t.Fatalf("cancellation left the Lead actor open: %+v (%v)", actor, err)
	}
	if _, err := os.Stat(checkpoint); !os.IsNotExist(err) {
		t.Fatalf("cancellation left a resumable checkpoint: %v", err)
	}
	logText := logs.String()
	if !strings.Contains(logText, "cancelled task worktree cleanup failed") ||
		!strings.Contains(logText, "fixture permission denied") ||
		strings.Contains(logText, "supersecrettokenvalue") || len(logText) > 1000 {
		t.Fatalf("cleanup log is missing a bounded, redacted cause: %q", logText)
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
	d.events <- SessionEvent{Kind: SessionTurnFinished, leadSubmission: d.result, SessionID: "recon-session"}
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
		&discovery.Issue{Repo: repo.Repo, Number: 51, Title: "fixture", State: "open"},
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

func TestConcludeNoChangesRechecksWorktreeAfterPRRead(t *testing.T) {
	for _, edit := range []string{"clean", "untracked", "staged", "tracked", "commit"} {
		t.Run(edit, func(t *testing.T) {
			ctx := t.Context()
			engine, host, rw, ws, head, checkpoint, db, task, repo := concludeFixture(t, 69)
			task = claimAfterNoChangesReply(t, db, task, "暂不修复")
			turn := completeNoChangesTurn(t, db, task, repo, ws)
			host.pr = mergedPR(69, ws.Branch, repo.BaseBranch)
			host.pr.State = "open"
			path := filepath.Join(ws.Dir, "late.txt")
			if edit == "tracked" {
				path = filepath.Join(ws.Dir, "earlier.txt")
			}
			host.onLifecycleRead = func() {
				if edit == "clean" {
					return
				}
				if err := os.WriteFile(path, []byte("user edit"), 0o600); err != nil {
					t.Fatal(err)
				}
				switch edit {
				case "staged":
					gitT(t, ws.Dir, "add", "late.txt")
				case "commit":
					if _, err := rw.Worktrees.Commit(ctx, ws); err != nil {
						t.Fatal(err)
					}
				}
			}
			runErr := engine.concludeNoChanges(ctx, &task, repo, ws, head, checkpoint, turn)
			got, err := db.Task(ctx, task.ID)
			if err != nil || host.getPRs != 1 || rw.pushes != 0 {
				t.Fatalf("unexpected PR I/O: reads=%d pushes=%d (%v)", host.getPRs, rw.pushes, err)
			}
			if edit == "clean" {
				if runErr != nil || got.State != store.Cancelled {
					t.Fatalf("clean task did not cancel: %s (%v)", got.State, runErr)
				}
				if _, err := os.Stat(ws.Dir); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("clean checkout remains: %v", err)
				}
				return
			}
			want := "staged, tracked or untracked edits"
			if edit == "commit" {
				want = "HEAD moved"
			}
			if runErr == nil || !strings.Contains(runErr.Error(), want) || got.State != store.Running {
				t.Fatalf("late %s allowed cancellation or lost cause: %s (%v)", edit, got.State, runErr)
			}
			if content, err := os.ReadFile(path); err != nil || string(content) != "user edit" {
				t.Fatalf("lost late %s change: %q (%v)", edit, content, err)
			}
		})
	}
}

// claimReconcileResume applies the plain resume action on the paused task
// through the transactional HITL path and claims it back for execution.
func claimReconcileResume(t *testing.T, db *store.Store, task store.Task) store.Task {
	t.Helper()
	ctx := t.Context()
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(ctx, tx, task.ID, "resume", hitl.ChannelControlAPI, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := db.Claim(ctx, 1, []string{task.Repo})
	if err != nil || !ok {
		t.Fatalf("claim: ok=%t err=%v", ok, err)
	}
	return claimed
}

func TestResumeWithoutPendingEffectSettlesMergedBeforeCleanup(t *testing.T) {
	ctx := t.Context()
	engine, host, rw, ws, head, ckPath, db, task, repo := concludeFixture(t, 296)
	repo.Repo = task.Repo
	engine.ResolveRepo = func(_ context.Context, _ string) (config.Repo, error) { return repo, nil }
	engine.NewDriver = func(config.Role) (SessionDriver, error) {
		t.Error("unexpected Lead driver on the reconcile recovery path")
		return nil, errors.New("unexpected driver")
	}
	host.failIssue = true
	host.getPRErr = errors.New("fixture: lifecycle read failed")
	if err := engine.Run(ctx, task); err != nil {
		t.Fatalf("failed-lifecycle run: %v", err)
	}
	paused, err := db.Task(ctx, task.ID)
	if err != nil || paused.State != store.Reconcile || paused.PendingEffect != "" || paused.ReconcileAction != "" ||
		!strings.Contains(paused.ReconcileReason, "lifecycle read failed") {
		t.Fatalf("failed PR lifecycle read did not pause for reconcile: %+v (%v)", paused, err)
	}
	if host.getPRs != 1 || len(host.deletedBranches) != 0 {
		t.Fatalf("failed preflight made %d PR reads and attempted deletes %v", host.getPRs, host.deletedBranches)
	}
	claimed := claimReconcileResume(t, db, paused)
	if claimed.State != store.Running || claimed.PendingEffect != "" ||
		claimed.ReconcileAction != reconcile.Resume || claimed.ReconcileReason != "" {
		t.Fatalf("unexpected resumed admission: %+v", claimed)
	}
	host.getPRErr = nil
	host.pr = mergedPR(task.PRNumber, ws.Branch, repo.BaseBranch)
	host.pr.HeadSHA = head
	host.onDeleteBranch = func(ctx context.Context, target config.Repo) {
		if target.Repo != task.Repo {
			t.Errorf("branch cleanup targeted %q, want %q", target.Repo, task.Repo)
		}
		atDelete, err := db.Task(ctx, task.ID)
		if err != nil || atDelete.State != store.Merged || atDelete.PendingEffect != "" ||
			atDelete.ReconcileReason != "" || atDelete.ReconcileAction != "" {
			t.Errorf("branch deletion ran before the merged terminal row: %+v (%v)", atDelete, err)
		}
	}
	if err := engine.Run(ctx, claimed); err != nil {
		t.Fatalf("resumed run: %v", err)
	}
	got, err := db.Task(ctx, task.ID)
	if err != nil || got.State != store.Merged || got.PRURL != host.pr.URL ||
		got.PendingEffect != "" || got.ReconcileReason != "" || got.ReconcileAction != "" || got.BaseDriftRounds != 0 {
		t.Fatalf("the resumed preflight did not settle the proven merge: %+v (%v)", got, err)
	}
	if len(host.deletedBranches) != 1 || host.deletedBranches[0] != ws.Branch {
		t.Fatalf("cleanup = %v, want %s exactly once", host.deletedBranches, ws.Branch)
	}
	if host.getPRs != 2 || host.getIssues != 0 || rw.prepares != 0 || rw.commits != 0 || rw.pushes != 0 {
		t.Fatalf("recovery boundary violated: getPRs=%d getIssues=%d prepares=%d commits=%d pushes=%d",
			host.getPRs, host.getIssues, rw.prepares, rw.commits, rw.pushes)
	}
	if _, err := os.Stat(ckPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale lead checkpoint survived the resumed settle: %v", err)
	}
}

// TestRecoverUnrecordedCreationSettlesProvenMerge covers the F8 recovery:
// the PR creation receipt was never persisted (pr_number stays 0) and the
// unique PR at the exact journaled candidate is already merged. The full
// cold-startup → HITL → claim → engine path must settle the task terminally
// with the discovered PR identity, clearing stale effect/reconcile state and
// the leftover Lead checkpoint. The only remote mutation is the terminal
// branch cleanup.
func TestRecoverUnrecordedCreationSettlesProvenMerge(t *testing.T) {
	ctx := t.Context()
	engine, _, rw, ws, head, ckPath, db, task, repo := concludeFixture(t, 72)
	repo.Repo = task.Repo
	engine.ResolveRepo = func(_ context.Context, _ string) (config.Repo, error) { return repo, nil }
	host := &fakePRHost{branchHead: func(string) string { return head },
		pr: mergedPR(72, ws.Branch, repo.BaseBranch)}
	engine.GitHub = host
	if _, err := db.UpdateTask(ctx, task.ID, store.Running, func(row *store.Task) error {
		row.PRNumber, row.PRURL = 0, ""
		row.PendingEffect = "create_pr:" + head
		row.PRBody = "Intended body"
		row.BaseDriftRounds = 2
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A leftover Lead actor with a pending mailbox message must be closed
	// and drained by the terminal settle.
	seededLeadActor(t, db, repo, ws, task.ID)
	if err := recovery.Startup(ctx, db); err != nil {
		t.Fatal(err)
	}
	paused, err := db.Task(ctx, task.ID)
	if err != nil || paused.State != store.Reconcile || paused.PendingEffect != "create_pr:"+head {
		t.Fatalf("startup did not pause with the journaled operation: %+v (%v)", paused, err)
	}
	if err := engine.Run(ctx, claimReconcileResume(t, db, task)); err != nil {
		t.Fatal(err)
	}
	got, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != store.Merged || got.PRNumber != 72 || got.PRURL == "" ||
		got.PendingEffect != "" || got.ReconcileReason != "" || got.ReconcileAction != "" || got.BaseDriftRounds != 0 {
		t.Fatalf("unrecorded creation did not settle the proven merge: %+v", got)
	}
	if host.published != 0 || host.bodyEdits != 0 || host.merged != 0 || rw.pushes != 0 || rw.prepares != 0 || rw.commits != 0 {
		t.Fatalf("settling a proven merge mutated state: creates=%d edits=%d merges=%d pushes=%d prepares=%d commits=%d",
			host.published, host.bodyEdits, host.merged, rw.pushes, rw.prepares, rw.commits)
	}
	if len(host.deletedBranches) != 1 || host.deletedBranches[0] != ws.Branch {
		t.Fatalf("recovered creation cleanup = %v, want %s once", host.deletedBranches, ws.Branch)
	}
	actor, err := db.Actor(ctx, got.ID, store.LeadActorID(got.ID))
	if err != nil || actor.State != store.ActorClosed {
		t.Fatalf("the proven-merge settle did not close the Lead actor: %+v (%v)", actor, err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		messages, err := tx.PendingActorMessages(got.ID, store.LeadActorID(got.ID))
		if err != nil {
			return err
		}
		if len(messages) != 0 {
			return fmt.Errorf("the Lead mailbox kept %d messages", len(messages))
		}
		return nil
	}); err != nil {
		t.Fatalf("the proven-merge settle did not drain the Lead mailbox: %v", err)
	}
	if _, err := os.Stat(ckPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale lead checkpoint survived the merged settle: %v", err)
	}
}

// TestRecoverUnrecordedCreationNeverSettlesForeignPR pins the negative
// read-back outcomes for both the known and the discovered PR: a
// closed-unmerged PR, a moved head SHA and a foreign configured base never
// settle the task and never write, regardless of which recovery action is
// queued.
func TestRecoverUnrecordedCreationNeverSettlesForeignPR(t *testing.T) {
	for _, tc := range []struct {
		name, state, headBranch, headSHA, base string
		known                                  bool
		wantCause                              string
	}{
		{"discovered closed unmerged", "closed", "", "", "", false, "Reopen the same PR"},
		{"discovered moved branch", "merged", "someone-elses-branch", "", "", false, "does not match the recorded task branch"},
		{"discovered moved head sha", "merged", "", "other-sha", "", false, "moved off the recorded candidate"},
		{"discovered wrong base", "merged", "", "", "dev", false, "does not match the recorded task branch"},
		{"known open moved head sha", "open", "", "other-sha", "", true, "moved off the recorded candidate"},
		{"known merged wrong sha", "merged", "", "other-sha", "", true, "merged off the recorded candidate"},
		{"known wrong base", "open", "", "", "dev", true, "does not match the task branch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			engine, _, rw, ws, head, _, db, task, repo := concludeFixture(t, 73)
			engine.ResolveRepo = func(_ context.Context, _ string) (config.Repo, error) { return repo, nil }
			base := tc.base
			if base == "" {
				base = repo.BaseBranch
			}
			pr := mergedPR(73, ws.Branch, base)
			pr.State = tc.state
			if tc.headBranch != "" {
				pr.HeadBranch = tc.headBranch
			}
			branchHead := func(string) string { return head }
			if tc.headSHA != "" {
				branchHead = func(string) string { return tc.headSHA }
			}
			host := &fakePRHost{branchHead: branchHead, pr: pr}
			engine.GitHub = host
			if _, err := db.UpdateTask(ctx, task.ID, store.Running, func(row *store.Task) error {
				row.PRNumber, row.PRURL = 0, ""
				if tc.known {
					row.PRNumber = 73
				}
				row.PendingEffect = "create_pr:" + head
				row.PRBody = "Intended body"
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := recovery.Startup(ctx, db); err != nil {
				t.Fatal(err)
			}
			claimed := claimReconcileResume(t, db, task)
			runErr := engine.runPhase(ctx, &claimed, repo)
			if runErr == nil || !strings.Contains(runErr.Error(), tc.wantCause) {
				t.Fatalf("foreign PR was not rejected with the cause: %v", runErr)
			}
			if err := engine.fail(ctx, claimed, runErr); err != nil {
				t.Fatal(err)
			}
			got, err := db.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			wantPRNumber := 0
			if tc.known {
				wantPRNumber = 73
			}
			if got.State != store.Reconcile || got.PendingEffect != "create_pr:"+head ||
				got.PRNumber != wantPRNumber || !strings.Contains(got.ReconcileReason, tc.wantCause) {
				t.Fatalf("foreign PR recovery did not preserve the journal: %+v", got)
			}
			if host.published != 0 || host.bodyEdits != 0 || host.merged != 0 || rw.pushes != 0 || rw.prepares != 0 {
				t.Fatalf("foreign PR recovery wrote: creates=%d edits=%d merges=%d pushes=%d prepares=%d",
					host.published, host.bodyEdits, host.merged, rw.pushes, rw.prepares)
			}
		})
	}
}

// TestLegacyQueuedResolveUnmergedOnDeliveryFailsClosed proves a legacy
// persisted resolve_unmerged on a delivery record pauses with the journal
// preserved. A subsequent resume can retry the push once the guards pass.
func TestLegacyQueuedResolveUnmergedOnDeliveryFailsClosed(t *testing.T) {
	const cause = "legacy merge authorization cannot recover this delivery operation"
	ctx := t.Context()
	engine, host, rw, _, head, _, db, task, repo := concludeFixture(t, 74)
	engine.ResolveRepo = func(_ context.Context, _ string) (config.Repo, error) { return repo, nil }
	// The remote branch does not exist: a read-back proves the journaled
	// push never completed.
	host.branchSHA = func(string) (string, bool, error) { return "", false, nil }
	engine.GitHub = host
	if _, err := db.UpdateTask(ctx, task.ID, store.Running, func(row *store.Task) error {
		row.PRNumber = 0
		row.PendingEffect = "push:" + head
		row.ReconcileAction = "resolve_unmerged" // legacy residue from an older daemon
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = engine.runPhase(ctx, &task, repo)
	if err == nil || !strings.Contains(err.Error(), cause) {
		t.Fatalf("legacy resolve_unmerged on push was not rejected: %v", err)
	}
	if strings.Contains(err.Error(), "/") {
		t.Fatalf("legacy rejection diagnostic must not carry a command: %v", err)
	}
	if task.State != store.Running || task.PendingEffect != "push:"+head || task.ReconcileAction != "resolve_unmerged" {
		t.Fatalf("rejection mutated the task or its authorization: %+v", task)
	}
	if rw.pushes != 0 || rw.prepares != 0 {
		t.Fatalf("rejection pushed or prepared worktrees: pushes=%d prepares=%d", rw.pushes, rw.prepares)
	}
	// The failure pauses with the factual cause and clears the stale
	// authorization. A fresh resume can recover the recorded push.
	if err := engine.fail(ctx, task, err); err != nil {
		t.Fatal(err)
	}
	paused, err := db.Task(ctx, task.ID)
	if err != nil || paused.State != store.Reconcile ||
		!strings.Contains(paused.ReconcileReason, cause) ||
		strings.Contains(paused.ReconcileReason, "/") || paused.ReconcileAction != "" {
		t.Fatalf("rejection did not pause with its factual cause: %+v (%v)", paused, err)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil || attention.Kind != hitl.KindReconcileRequired || attention.Prompt != paused.ReconcileReason ||
		!strings.Contains(reconcile.Diagnostic(attention.Prompt), cause) {
		t.Fatalf("reconcile attention lost the real prompt: %+v (%v)", attention, err)
	}
	claimed := claimReconcileResume(t, db, paused)
	err = engine.runPhase(ctx, &claimed, repo)
	// The fake still reports the branch absent after the replay, so no PR
	// can be created until GitHub confirms the exact pushed SHA.
	if err == nil || !strings.Contains(err.Error(), "did not confirm the pushed branch") {
		t.Fatalf("resume lost the post-push confirmation failure: %v", err)
	}
	if rw.pushes != 1 || rw.prepares != 1 {
		t.Fatalf("resume did not replay the push once: pushes=%d prepares=%d", rw.pushes, rw.prepares)
	}
	if claimed.PendingEffect != "push:"+head || claimed.PRNumber != 0 {
		t.Fatalf("resume lost the unconfirmed push journal: %+v", claimed)
	}
}

// TestRecoveryCASRejectsConcurrentJournalChange proves the recovery CAS: a
// same-state concurrent effect change during the read-back must never be
// clobbered — the stale recovery loses, the concurrent journal survives and
// nothing is written or paused over the stale snapshot.
func TestRecoveryCASRejectsConcurrentJournalChange(t *testing.T) {
	ctx := t.Context()
	engine, _, rw, _, head, _, db, task, repo := concludeFixture(t, 75)
	engine.ResolveRepo = func(_ context.Context, _ string) (config.Repo, error) { return repo, nil }
	pr := mergedPR(75, task.Branch, repo.BaseBranch)
	pr.State = "open"
	host := &fakePRHost{branchHead: func(string) string { return head }, pr: pr}
	var concurrent store.Task
	host.onRead = func() {
		if concurrent.ID != "" {
			return
		}
		// A same-state concurrent writer changes the journal while the
		// recovery is reading back.
		updated, err := db.UpdateTask(ctx, task.ID, store.Running, func(row *store.Task) error {
			row.PendingEffect = "push:concurrent0sha"
			return nil
		})
		if err != nil {
			t.Error(err)
		}
		concurrent = updated
	}
	engine.GitHub = host
	if _, err := db.UpdateTask(ctx, task.ID, store.Running, func(row *store.Task) error {
		row.PRNumber, row.PRURL = 0, ""
		row.PendingEffect = "create_pr:" + head
		row.PRBody = "Intended body"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := recovery.Startup(ctx, db); err != nil {
		t.Fatal(err)
	}
	claimed := claimReconcileResume(t, db, task)
	err := engine.runPhase(ctx, &claimed, repo)
	if err == nil || !strings.Contains(err.Error(), "task or journal changed during the recovery read-back") {
		t.Fatalf("the stale recovery was not rejected by the CAS: %v", err)
	}
	if err := engine.fail(ctx, claimed, err); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a stale recovery could pause the replacement journal: %v", err)
	}
	got, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != store.Running || got.PendingEffect != "push:concurrent0sha" {
		t.Fatalf("the concurrent journal was clobbered by the stale recovery: %+v", got)
	}
	if host.published != 0 || host.bodyEdits != 0 || rw.pushes != 0 || rw.prepares != 0 {
		t.Fatalf("the lost recovery wrote: creates=%d edits=%d pushes=%d prepares=%d",
			host.published, host.bodyEdits, rw.pushes, rw.prepares)
	}
}

// TestBareResumeConfirmFailsClosed proves a bare resume_confirm (or any
// stale authorization string) never reaches a write: it fails closed with
// the journal preserved.
func TestBareResumeConfirmFailsClosed(t *testing.T) {
	ctx := t.Context()
	engine, _, rw, _, head, _, db, task, repo := concludeFixture(t, 78)
	engine.ResolveRepo = func(_ context.Context, _ string) (config.Repo, error) { return repo, nil }
	host := &fakePRHost{branchHead: func(string) string { return head }}
	engine.GitHub = host
	if _, err := db.UpdateTask(ctx, task.ID, store.Running, func(row *store.Task) error {
		row.PRNumber = 0
		row.PendingEffect = "push:" + head
		row.ReconcileAction = "resume_confirm" // bare: no journaled operation bound
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var runErr error
	if task, runErr = db.Task(ctx, task.ID); runErr != nil {
		t.Fatal(runErr)
	}
	err := engine.runPhase(ctx, &task, repo)
	if err == nil || !strings.Contains(err.Error(), "queued explicit recovery authorization does not match") {
		t.Fatalf("a bare resume_confirm was not rejected: %v", err)
	}
	if task.State != store.Running || task.ReconcileAction != "resume_confirm" || task.PendingEffect != "push:"+head {
		t.Fatalf("rejection mutated the task: %+v", task)
	}
	if rw.pushes != 0 || rw.prepares != 0 {
		t.Fatalf("bare resume_confirm wrote: pushes=%d prepares=%d", rw.pushes, rw.prepares)
	}
}

// TestPlainResumeConfirmsMatchingBodyWithoutWrite proves the already-proved
// body update: a plain read-back whose remote body already matches the
// intended body advances review with zero remote writes.
func TestPlainResumeConfirmsMatchingBodyWithoutWrite(t *testing.T) {
	ctx := t.Context()
	engine, _, rw, ws, head, _, db, task, repo := concludeFixture(t, 76)
	engine.ResolveRepo = func(_ context.Context, _ string) (config.Repo, error) { return repo, nil }
	host := &fakePRHost{branchHead: func(string) string { return head },
		pr: mergedPR(76, ws.Branch, repo.BaseBranch)}
	host.pr.State = "open"
	engine.GitHub = host
	if _, err := db.UpdateTask(ctx, task.ID, store.Running, func(row *store.Task) error {
		row.PRNumber = 76
		row.PendingEffect = "update_pr_body:" + head
		row.PRBody = "Intended body"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	latest, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	host.pr.Body = buildPRBody(&latest)
	if err := recovery.Startup(ctx, db); err != nil {
		t.Fatal(err)
	}
	claimed := claimReconcileResume(t, db, latest)
	if err := engine.runPhase(ctx, &claimed, repo); err != nil {
		t.Fatalf("matching-body read-back did not advance: %v", err)
	}
	got, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != store.Reviewing || got.PendingEffect != "" || got.ReconcileAction != "" {
		t.Fatalf("the proved body update did not advance review: %+v", got)
	}
	if host.bodyEdits != 0 || host.published != 0 || rw.pushes != 0 || rw.prepares != 0 {
		t.Fatalf("a proved body was rewritten: edits=%d creates=%d pushes=%d prepares=%d",
			host.bodyEdits, host.published, rw.pushes, rw.prepares)
	}
}

// TestRecoveredBodyUpdateSettlesMergeArrivingBetweenReads proves the shared
// verdict handles a merge that lands between the lifecycle and delivery
// reads of a journaled body update: it settles merged with zero edits.
func TestRecoveredBodyUpdateSettlesMergeArrivingBetweenReads(t *testing.T) {
	ctx := t.Context()
	engine, _, rw, ws, head, _, db, task, repo := concludeFixture(t, 77)
	repo.Repo = task.Repo
	engine.ResolveRepo = func(_ context.Context, _ string) (config.Repo, error) { return repo, nil }
	host := &fakePRHost{branchHead: func(string) string { return head },
		pr: mergedPR(77, ws.Branch, repo.BaseBranch)}
	host.pr.State = "open"
	reads := 0
	host.onRead = func() {
		reads++
		if reads >= 2 {
			host.pr.State = "merged"
		}
	}
	engine.GitHub = host
	if _, err := db.UpdateTask(ctx, task.ID, store.Running, func(row *store.Task) error {
		row.PRNumber = 77
		row.PendingEffect = "update_pr_body:" + head
		row.PRBody = "Intended body"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := recovery.Startup(ctx, db); err != nil {
		t.Fatal(err)
	}
	claimed := claimReconcileResume(t, db, task)
	if err := engine.runPhase(ctx, &claimed, repo); err != nil {
		t.Fatalf("the between-reads merge did not settle: %v", err)
	}
	got, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != store.Merged || got.PendingEffect != "" || got.PRNumber != 77 {
		t.Fatalf("the between-reads merge was not settled: %+v", got)
	}
	if len(host.deletedBranches) != 1 || host.deletedBranches[0] != ws.Branch {
		t.Fatalf("delivery recovery cleanup = %v, want %s once", host.deletedBranches, ws.Branch)
	}
	if host.bodyEdits != 0 || host.published != 0 || rw.pushes != 0 {
		t.Fatalf("settling between reads wrote: edits=%d creates=%d pushes=%d",
			host.bodyEdits, host.published, rw.pushes)
	}
}

// A partial delivery keeps its record when the Lead finds its PR already
// merged: the convergence writes no Issue, and the record is what labels the
// Issue as partially delivered instead of delivered.
func TestLeadPreflightKeepsPartialDeliveryRecord(t *testing.T) {
	ctx := t.Context()
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ws := mustPrepare(t, w, 23)
	repo := testRepo("unused")
	// failIssue makes any Issue read fail loudly.
	host := &reconHost{t: t, pr: mergedPR(23, ws.Branch, repo.BaseBranch), failIssue: true}
	record := &store.TaskPartialDelivery{TurnID: 3, Deferred: []string{"真实机构验收"}, Remaining: "- [ ] 真实机构验收"}
	task := newReconTask(t, db, ws.Branch, func(latest *store.Task) {
		latest.PRNumber = 23
		latest.PartialDelivery = record
	})
	repo.Repo = task.Repo
	engine := &Engine{Store: db, GitHub: host, Worktrees: &reconWorktrees{Worktrees: w}, LogRoot: logs}
	if err := engine.lead(ctx, &task, repo); err != nil {
		t.Fatalf("lead preflight: %v", err)
	}
	if task.State != store.Merged || !reflect.DeepEqual(task.PartialDelivery, record) {
		t.Fatalf("proven merge lost the partial-delivery record: %+v", task)
	}
	if host.getIssues != 0 {
		t.Fatalf("the convergence of a partial delivery read the Issue %d times", host.getIssues)
	}
}

// TestLeadPreflightLeavesAContinuedRoundAlone pins the start-up boundary a
// continued task depends on: the continue transition clears the recorded PR
// number, and a running task without one is never converged by the merged-PR
// preflight — not even when a merged PR exists remotely — and proceeds into
// the ordinary Lead flow, preparing the worktree under its round's names:
// with one finished round in the history this is round 2.
func TestLeadPreflightLeavesAContinuedRoundAlone(t *testing.T) {
	ctx := t.Context()
	_, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(logs, "..", "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	repo := testRepo("unused")
	// A merged PR for the issue's round-1 branch waits behind the preflight:
	// if the precheck ever read it, the task would converge straight to
	// merged.
	host := &reconHost{t: t, pr: mergedPR(47, "clickvibe/issue-47", repo.BaseBranch)}
	// The failing worktree setup stops the flow deterministically right
	// after the worktree preparation, before any Lead session starts.
	repo.WorktreeSetupCmd = "exit 3"
	task := newReconTask(t, db, "clickvibe/issue-47", func(latest *store.Task) {
		latest.Branch = "" // the continue transition clears the recorded branch
		latest.PRNumber = 0
		latest.DeliveryHistory = []store.TaskDeliveryRound{{
			Round: 1, PRNumber: 46, PRURL: "https://example.test/pull/46", MergedAt: time.Now().UTC(),
		}}
	})
	repo.Repo = task.Repo
	rw := &reconWorktrees{Worktrees: w}
	engine := &Engine{Store: db, GitHub: host, Worktrees: rw, LogRoot: logs, Agent: &CLI{}}
	if err := engine.lead(ctx, &task, repo); err != nil {
		t.Fatalf("continued-round lead preflight: %v", err)
	}
	if task.State != store.NeedsInput {
		t.Fatalf("continued round ended in %s, want the setup pause past the preflight", task.State)
	}
	if host.getPRs != 0 {
		t.Fatalf("the preflight read %d PRs for a task without a recorded PR number", host.getPRs)
	}
	if host.getIssues != 1 {
		t.Fatalf("issue reads = %d, want exactly 1 on the ordinary Lead flow", host.getIssues)
	}
	if rw.prepares != 1 || len(rw.rounds) != 1 || rw.rounds[0] != 2 {
		t.Fatalf("worktree preparations = %d (rounds %v), want exactly one for round 2", rw.prepares, rw.rounds)
	}
	if rw.workspace.Branch != "clickvibe/issue-47-r2" ||
		!strings.HasSuffix(filepath.Clean(rw.workspace.Dir), filepath.Join("worktrees", "issue-47-r2")) {
		t.Fatalf("continued round prepared %+v, want the round 2 names", rw.workspace)
	}
	if task.Branch != "clickvibe/issue-47-r2" {
		t.Fatalf("the prepared branch was not recorded on the task (%q)", task.Branch)
	}
}
