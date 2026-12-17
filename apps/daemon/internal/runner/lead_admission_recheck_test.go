package runner

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// TestLeadCancelsOptedOutIssueBeforeWorktree covers the queued-task
// recheck: a task whose issue gained an opt-out label (or lost its
// required label) after queueing must cancel before any worktree
// preparation, using only the issue read the Lead preflight already does.
func TestLeadCancelsOptedOutIssueBeforeWorktree(t *testing.T) {
	for _, tc := range []struct {
		name  string
		issue discovery.Issue
	}{
		{"canonical ignore label", discovery.Issue{Labels: []string{"clickvibe:ignore"}}},
		{"ignored alias label", discovery.Issue{Labels: []string{"clickvibe:ignored"}}},
		{"draft label", discovery.Issue{Labels: []string{"draft"}}},
		{"wontfix label", discovery.Issue{Labels: []string{"wontfix"}}},
		{"question label", discovery.Issue{Labels: []string{"question"}}},
		{"wip title", discovery.Issue{Title: "[WIP] stalled work"}},
		{"draft title", discovery.Issue{Title: "[Draft] sketch"}},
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
			rw := &reconWorktrees{Worktrees: w}
			repo := testRepo("unused")
			host := &reconHost{t: t, issue: tc.issue}
			task := newQueuedReconTask(t, db)
			if task.Branch != "" {
				t.Fatal("fixture must model a queued task with no recorded branch")
			}
			repo.Repo = task.Repo
			engine := &Engine{Store: db, GitHub: host, Worktrees: rw, LogRoot: logs}
			if err := engine.lead(ctx, &task, repo); err != nil {
				t.Fatalf("lead preflight: %v", err)
			}
			if task.State != store.Cancelled {
				t.Fatalf("opted-out issue did not cancel the task: %+v", task)
			}
			if rw.prepares != 0 || rw.commits != 0 || rw.pushes != 0 {
				t.Fatalf("worktree was prepared for an opted-out issue: prepares=%d commits=%d pushes=%d",
					rw.prepares, rw.commits, rw.pushes)
			}
			if host.getIssues != 1 {
				t.Fatalf("admission recheck must reuse the single preflight read, got %d", host.getIssues)
			}
		})
	}
}

// TestLeadCancelsIssueMissingRequiredLabel covers the required-label side of
// the recheck: a queued task whose issue no longer carries the configured
// admission label cancels before execution.
func TestLeadCancelsIssueMissingRequiredLabel(t *testing.T) {
	ctx := t.Context()
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := newWorktrees(t, newOriginRepo(t))
	rw := &reconWorktrees{Worktrees: w}
	repo := testRepo("unused")
	repo.RequiredLabel = "clickvibe:go"
	host := &reconHost{t: t, issue: discovery.Issue{Labels: []string{"unrelated"}}}
	task := newQueuedReconTask(t, db)
	repo.Repo = task.Repo
	engine := &Engine{Store: db, GitHub: host, Worktrees: rw, LogRoot: logs}
	if err := engine.lead(ctx, &task, repo); err != nil {
		t.Fatalf("lead preflight: %v", err)
	}
	if task.State != store.Cancelled {
		t.Fatalf("issue without the required label did not cancel the task: %+v", task)
	}
	if rw.prepares != 0 {
		t.Fatalf("worktree was prepared for a disqualified issue: %d", rw.prepares)
	}
}

// TestLeadAdmittedIssueKeepsRunning guards the opposite edge: a still-admitted
// issue must not be cancelled by the recheck.
func TestLeadAdmittedIssueKeepsRunning(t *testing.T) {
	ctx := t.Context()
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := newWorktrees(t, newOriginRepo(t))
	rw := &reconWorktrees{Worktrees: w}
	repo := testRepo("unused")
	host := &reconHost{t: t, issue: discovery.Issue{Labels: []string{"clickvibe:go"}}}
	// Stop the flow right after the recheck with a worktree failure, so the
	// test observes that the admission gate passed without driving a full
	// Lead session.
	rw.failPrepare = errors.New("stop after the admission recheck")
	task := newQueuedReconTask(t, db)
	repo.Repo = task.Repo
	engine := &Engine{Store: db, GitHub: host, Worktrees: rw, LogRoot: logs}
	if err := engine.lead(ctx, &task, repo); err == nil {
		t.Fatal("expected the injected worktree failure to stop the flow")
	}
	if task.State == store.Cancelled {
		t.Fatalf("admitted issue was wrongly cancelled: %+v", task)
	}
	if rw.prepares != 1 {
		t.Fatalf("admitted issue did not reach worktree preparation: %d", rw.prepares)
	}
}

// TestLeadIssueReadFailureKeepsTaskForReconcile covers the failure path: a
// GetIssue error must not be read as a disqualification; the task stays in
// its state and the wrapped error propagates for the ordinary reconcile path.
func TestLeadIssueReadFailureKeepsTaskForReconcile(t *testing.T) {
	ctx := t.Context()
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := newWorktrees(t, newOriginRepo(t))
	rw := &reconWorktrees{Worktrees: w}
	repo := testRepo("unused")
	host := &reconHost{t: t, issueErr: errors.New("gh: network unreachable")}
	task := newQueuedReconTask(t, db)
	repo.Repo = task.Repo
	engine := &Engine{Store: db, GitHub: host, Worktrees: rw, LogRoot: logs}
	err = engine.lead(ctx, &task, repo)
	if err == nil || !errors.Is(err, host.issueErr) {
		t.Fatalf("expected the wrapped read failure, got %v", err)
	}
	if task.State != store.Running {
		t.Fatalf("read failure must not cancel the task: %+v", task)
	}
	if rw.prepares != 0 {
		t.Fatalf("worktree was prepared on a failed issue read: %d", rw.prepares)
	}
}

// TestLeadResumeOfStartedTaskIgnoresOptOut covers the non-goal edge: a task
// that already started Lead execution (it has a recorded branch) and is
// resumed re-enters lead(); the admission recheck must not cancel it, since
// #246 only scopes the gate to tasks queued before their first execution.
func TestLeadResumeOfStartedTaskIgnoresOptOut(t *testing.T) {
	ctx := t.Context()
	root, logs := checkpointDir(t)
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := newWorktrees(t, newOriginRepo(t))
	rw := &reconWorktrees{Worktrees: w}
	// Stop the flow right after the gate with a worktree failure, so the
	// test observes the gate outcome without driving a full Lead session.
	rw.failPrepare = errors.New("stop after the admission recheck")
	repo := testRepo("unused")
	host := &reconHost{t: t, issue: discovery.Issue{Labels: []string{"clickvibe:ignore"}}}
	task := newReconTask(t, db, "clickvibe/issue-47", nil)
	repo.Repo = task.Repo
	engine := &Engine{Store: db, GitHub: host, Worktrees: rw, LogRoot: logs}
	if err := engine.lead(ctx, &task, repo); err == nil {
		t.Fatal("expected the injected worktree failure to stop the flow")
	}
	if task.State == store.Cancelled {
		t.Fatalf("resumed task that already started Lead was cancelled by the admission gate: %+v", task)
	}
	if rw.prepares != 1 {
		t.Fatalf("resumed task did not reach worktree preparation: %d", rw.prepares)
	}
}

// newQueuedReconTask seeds a task that was claimed but never executed: no
// recorded branch, so it models the queued-before-first-execution state the
// admission gate targets.
func newQueuedReconTask(t *testing.T, db *store.Store) store.Task {
	t.Helper()
	task := newResumeTask(t, db, "testorg/project", "", 47)
	return task
}
