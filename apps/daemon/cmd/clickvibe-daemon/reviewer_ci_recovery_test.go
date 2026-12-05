package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/service"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

func TestReviewerCIHandoffStartupSettlesTerminalTaskAndReleasesClaim(t *testing.T) {
	for _, name := range []string{"active_run", "already_finished_run"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			fx := newReviewFixture(t, false)
			task := fx.seedTask(t, store.Reviewing, false)
			db, err := store.Open(fx.dbPath, 100)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			const sessionID = "sess-review-fixture"
			const check = "compile (FAILURE)"
			repo := config.Repo{Repo: reviewRepo, BaseBranch: "main"}
			reviewer := config.Role{Backend: "codex", Model: "fixture-reviewer"}
			repo.Roles.Reviewer = reviewer
			worktrees := &runner.Worktrees{
				Root: fx.workRoot, Env: func(config.Repo) []string { return fx.env() },
			}
			ws, err := worktrees.Prepare(ctx, repo, task.IssueNumber)
			if err != nil {
				t.Fatal(err)
			}
			scratch, err := worktrees.PrepareReview(ctx, ws, fx.candidate)
			if err != nil {
				t.Fatal(err)
			}
			logsDir := filepath.Join(fx.stateDir, "logs")
			writer, err := runlog.Open(ctx, db, logsDir, task, store.Run{TaskID: task.ID,
				Role: "reviewer", Stage: store.Reviewing, Attempt: 1,
				Backend: reviewer.Backend, Model: reviewer.Model, SessionID: sessionID}, "Review candidate")
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			run := writer.Run
			runID := strconv.FormatInt(run.ID, 10)
			meta, err := shim.Launch(ctx, fx.binary, fx.runtimeDir, shim.LaunchSpec{
				ShimID: "terminal-reviewer", TaskID: task.ID, RunID: runID,
				Role: "reviewer", Kind: shim.KindDuplex, Path: filepath.Join(fx.fakeBin, "codex"),
				Dir: scratch.Dir, Env: fx.env(),
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.SetProcess(ctx, run.ID, meta.ChildPID, meta.ChildStartTime); err != nil {
				t.Fatal(err)
			}
			client, err := shim.Attach(ctx, meta)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			if err := client.WriteStdin(ctx, []byte("{\"id\":1,\"method\":\"thread/start\"}\n"), false, ""); err != nil {
				t.Fatal(err)
			}
			if err := client.WriteStdin(ctx, []byte("{\"id\":2,\"method\":\"turn/start\",\"params\":{\"threadId\":\"sess-review-fixture\",\"input\":[]}}\n"), false, runID); err != nil {
				t.Fatal(err)
			}
			writeFile(t, fx.gate, "")
			deadline := time.Now().Add(reviewWaitLimit)
			for {
				completed := false
				_ = shim.Replay(ctx, meta.Dir, 1, func(frame shim.Frame) error {
					completed = completed || strings.Contains(string(frame.Data), "\"method\":\"turn/completed\"")
					return nil
				})
				if completed {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("detached Reviewer never completed the turn")
				}
				time.Sleep(reviewPoll)
			}
			if err := client.Close(); err != nil {
				t.Fatal(err)
			}
			if !processAlive(meta.ChildPID, meta.ChildStartTime) || !processAlive(meta.ShimPID, meta.ShimStartTime) {
				t.Fatal("fixture Reviewer and shim must both survive to startup")
			}

			report := fmt.Sprintf(`{"decision":"APPROVE","baseline":%q,"breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED","summary":"Fixture approve"}`, fx.candidate)
			summary := fmt.Sprintf("merge: ci checks not green (PR #%d, HEAD %s): %s", task.PRNumber, fx.candidate, check)
			// Seed the exact legacy boundary. The runner tests exercise actual
			// transaction writes and interrupted recovery for new continuations.
			binding := map[string]any{
				"version": 1, "run_id": run.ID, "task_id": task.ID, "repo": task.Repo, "pr_number": task.PRNumber,
				"candidate_head": fx.candidate, "frozen_base": fx.base, "task_workspace": ws.Dir,
				"scratch_workspace": scratch.Dir, "backend": run.Backend, "model": run.Model, "pr_digest": "fixture-pr-digest",
				"result":   map[string]any{"text": report, "session_id": sessionID},
				"ci_route": map[string]any{"summary": summary, "state": store.NeedsInput, "review_rounds": 1, "ci_repair_rounds": 2},
			}
			data, err := json.Marshal(binding)
			if err != nil {
				t.Fatal(err)
			}
			continuation := filepath.Join(filepath.Dir(run.LogPath), fmt.Sprintf("run-%d-reviewer-continuation.json", run.ID))
			writeFile(t, continuation, string(data))

			if err := db.Change(ctx, func(tx *store.Tx) error {
				current, err := tx.Task(task.ID)
				if err != nil {
					return err
				}
				current.State, current.ResumeState, current.ReviewReport = store.NeedsInput, store.Running, report
				current.ReviewRounds, current.CIRepairRounds, current.ReviewedBaseSHA = 1, 2, ""
				if err := tx.SaveTask(&current); err != nil {
					return err
				}
				prompt := fmt.Sprintf("代码审查阶段的 GitHub CI 未通过。PR #%d，HEAD %s。%s。已用完 2 轮自动修复额度。", current.PRNumber, fx.candidate, check)
				return tx.NewAttention(current, store.NeedsInput, prompt)
			}); err != nil {
				t.Fatal(err)
			}
			var finishedAt time.Time
			if name == "already_finished_run" {
				run.Status, run.Summary = "failed", summary
				if err := writer.Finish(ctx, run); err != nil {
					t.Fatal(err)
				}
				finished, err := db.Run(ctx, task.ID, run.ID)
				if err != nil || finished.FinishedAt == nil {
					t.Fatalf("seed finished run: %+v (%v)", finished, err)
				}
				finishedAt = *finished.FinishedAt
			} else if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			if err := db.Change(ctx, func(tx *store.Tx) error {
				_, err := hitl.Apply(ctx, tx, task.ID, "cancel", hitl.ChannelControlAPI, nil)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			cancelled, err := db.Task(ctx, task.ID)
			if err != nil || cancelled.State != store.Cancelled || cancelled.CIRepairRounds != 0 {
				t.Fatalf("cancel did not reset the terminal counter: %+v (%v)", cancelled, err)
			}
			now := time.Now().UTC()
			if err := db.CommitDiscovery(ctx, reviewRepo, now, []store.Task{{
				IssueKey: reviewRepo + "#2", Repo: reviewRepo, IssueNumber: 2, State: store.Queued,
			}}, nil); err != nil {
				t.Fatal(err)
			}

			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db, err = store.Open(fx.dbPath, 100)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			// GitHub is deliberately unset. Starting Lead or re-entering CI
			// would use that dependency and fail this test.
			engine := &runner.Engine{
				Store: db, LogRoot: logsDir, Worktrees: worktrees,
				ResolveRepo: func(context.Context, string) (config.Repo, error) { return repo, nil },
				Detached:    runner.NewDetachedSessions(runner.CLI{}, fx.runtimeDir, fx.binary),
				DrainMode: func(context.Context) (string, error) {
					t.Error("cancelled task re-entered execution during settlement")
					return "", nil
				},
			}
			_, unresolved, err := adoptRunners(ctx, ctx, service.NewRuntime(service.Repos{Store: db}), engine, fx.runtimeDir)
			if err != nil || len(unresolved) != 0 {
				t.Fatalf("startup left the cancelled reviewer unsettled: unresolved=%d err=%v", len(unresolved), err)
			}
			if processAlive(meta.ChildPID, meta.ChildStartTime) || processAlive(meta.ShimPID, meta.ShimStartTime) {
				t.Fatal("readiness released admission before the Reviewer and shim closed")
			}
			for _, path := range []string{scratch.Dir, continuation} {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("settled resource %s remains: %v", path, err)
				}
			}
			runs, err := db.Runs(ctx, task.ID, false)
			if err != nil || len(runs) != 1 || runs[0].ID != run.ID || runs[0].Status != "failed" ||
				runs[0].Summary != summary || runs[0].FinishedAt == nil {
				t.Fatalf("startup changed terminal run evidence: %+v (%v)", runs, err)
			}
			if !finishedAt.IsZero() && !finishedAt.Equal(*runs[0].FinishedAt) {
				t.Fatalf("already-finished reviewer was refinished: %v", runs[0].FinishedAt)
			}
			settled, err := db.Task(ctx, task.ID)
			if err != nil || !reflect.DeepEqual(settled, cancelled) {
				t.Fatalf("startup changed the cancelled task: %+v (%v)", settled, err)
			}
			next, claimed, err := db.Claim(ctx, 4, []string{reviewRepo})
			if err != nil || !claimed || next.IssueNumber != 2 {
				t.Fatalf("startup blocked unrelated work: next=%+v claimed=%t err=%v", next, claimed, err)
			}
		})
	}
}

// startupDeferredHandoff seeds the committed legacy-boundary Reviewer CI
// handoff the startup settle path recovers: a live fixture reviewer whose
// approved verdict routed the failed CI into the needs_input route, a real
// HITL reply that queued the successor, one unrelated queued task and a
// finished failed recovery run. Everything survives to the restarted daemon.
type startupDeferredHandoff struct {
	fx           *reviewFixture
	db           *store.Store
	task         store.Task
	run          store.Run
	meta         shim.Meta
	ws, scratch  runner.Workspace
	continuation string
	logsDir      string
	worktrees    *runner.Worktrees
	repo         config.Repo
}

func seedStartupDeferredHandoff(t *testing.T) *startupDeferredHandoff {
	t.Helper()
	ctx := t.Context()
	fx := newReviewFixture(t, false)
	task := fx.seedTask(t, store.Reviewing, false)
	db, err := store.Open(fx.dbPath, 100)
	if err != nil {
		t.Fatal(err)
	}
	h := &startupDeferredHandoff{db: db}
	t.Cleanup(func() { _ = h.db.Close() })
	const sessionID = "sess-review-fixture"
	const check = "compile (FAILURE)"
	repo := config.Repo{Repo: reviewRepo, BaseBranch: "main"}
	reviewer := config.Role{Backend: "codex", Model: "fixture-reviewer"}
	repo.Roles.Reviewer = reviewer
	worktrees := &runner.Worktrees{
		Root: fx.workRoot, Env: func(config.Repo) []string { return fx.env() },
	}
	ws, err := worktrees.Prepare(ctx, repo, task.IssueNumber)
	if err != nil {
		t.Fatal(err)
	}
	scratch, err := worktrees.PrepareReview(ctx, ws, fx.candidate)
	if err != nil {
		t.Fatal(err)
	}
	logsDir := filepath.Join(fx.stateDir, "logs")
	writer, err := runlog.Open(ctx, db, logsDir, task, store.Run{TaskID: task.ID,
		Role: "reviewer", Stage: store.Reviewing, Attempt: 1,
		Backend: reviewer.Backend, Model: reviewer.Model, SessionID: sessionID}, "Review candidate")
	if err != nil {
		t.Fatal(err)
	}
	run := writer.Run
	runID := strconv.FormatInt(run.ID, 10)
	meta, err := shim.Launch(ctx, fx.binary, fx.runtimeDir, shim.LaunchSpec{
		ShimID: "terminal-reviewer", TaskID: task.ID, RunID: runID,
		Role: "reviewer", Kind: shim.KindDuplex, Path: filepath.Join(fx.fakeBin, "codex"),
		Dir: scratch.Dir, Env: fx.env(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if processAlive(meta.ChildPID, meta.ChildStartTime) || processAlive(meta.ShimPID, meta.ShimStartTime) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := stopRunner(ctx, meta); err != nil {
				t.Errorf("fixture cleanup: %v", err)
			}
		}
	})
	if err := db.SetProcess(ctx, run.ID, meta.ChildPID, meta.ChildStartTime); err != nil {
		t.Fatal(err)
	}
	client, err := shim.Attach(ctx, meta)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if err := client.WriteStdin(ctx, []byte("{\"id\":1,\"method\":\"thread/start\"}\n"), false, ""); err != nil {
		t.Fatal(err)
	}
	if err := client.WriteStdin(ctx, []byte("{\"id\":2,\"method\":\"turn/start\",\"params\":{\"threadId\":\"sess-review-fixture\",\"input\":[]}}\n"), false, runID); err != nil {
		t.Fatal(err)
	}
	writeFile(t, fx.gate, "")
	deadline := time.Now().Add(reviewWaitLimit)
	for {
		completed := false
		_ = shim.Replay(ctx, meta.Dir, 1, func(frame shim.Frame) error {
			completed = completed || strings.Contains(string(frame.Data), "\"method\":\"turn/completed\"")
			return nil
		})
		if completed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("detached Reviewer never completed the turn")
		}
		time.Sleep(reviewPoll)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if !processAlive(meta.ChildPID, meta.ChildStartTime) || !processAlive(meta.ShimPID, meta.ShimStartTime) {
		t.Fatal("fixture Reviewer and shim must both survive to startup")
	}
	report := fmt.Sprintf(`{"decision":"APPROVE","baseline":%q,"breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED","summary":"Fixture approve"}`, fx.candidate)
	summary := fmt.Sprintf("merge: ci checks not green (PR #%d, HEAD %s): %s", task.PRNumber, fx.candidate, check)
	binding := map[string]any{
		"version": 1, "run_id": run.ID, "task_id": task.ID, "repo": task.Repo, "pr_number": task.PRNumber,
		"candidate_head": fx.candidate, "frozen_base": fx.base, "task_workspace": ws.Dir,
		"scratch_workspace": scratch.Dir, "backend": run.Backend, "model": run.Model, "pr_digest": "fixture-pr-digest",
		"result":   map[string]any{"text": report, "session_id": sessionID},
		"ci_route": map[string]any{"summary": summary, "state": store.NeedsInput, "review_rounds": 1, "ci_repair_rounds": 2},
	}
	data, err := json.Marshal(binding)
	if err != nil {
		t.Fatal(err)
	}
	continuation := filepath.Join(filepath.Dir(run.LogPath), fmt.Sprintf("run-%d-reviewer-continuation.json", run.ID))
	writeFile(t, continuation, string(data))
	if err := db.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.State, current.ResumeState, current.ReviewReport = store.NeedsInput, store.Running, report
		current.ReviewRounds, current.CIRepairRounds, current.ReviewedBaseSHA = 1, 2, ""
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		prompt := fmt.Sprintf("代码审查阶段的 GitHub CI 未通过。PR #%d，HEAD %s。%s。已用完 2 轮自动修复额度。", current.PRNumber, fx.candidate, check)
		return tx.NewAttention(current, store.NeedsInput, prompt)
	}); err != nil {
		t.Fatal(err)
	}
	run.Status, run.Summary = "failed", summary
	if err := writer.Finish(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(ctx, tx, task.ID, "reply", hitl.ChannelControlAPI, []byte(`{"text":"continue repairing CI"}`))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	queued, err := db.Task(ctx, task.ID)
	if err != nil || queued.State != store.Queued || queued.ResumeState != store.Running {
		t.Fatalf("reply did not queue the original task: %+v %v", queued, err)
	}
	*h = startupDeferredHandoff{fx: fx, db: db, task: queued, run: run, meta: meta,
		ws: ws, scratch: scratch, continuation: continuation, logsDir: logsDir,
		worktrees: worktrees, repo: repo}
	return h
}

// seedQueuedDiscovery inserts one ordinary queued task as unrelated FIFO
// work next to the held handoff.
func (h *startupDeferredHandoff) seedQueuedDiscovery(t *testing.T, number int) store.Task {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	if err := h.db.CommitDiscovery(ctx, reviewRepo, now, []store.Task{{
		IssueKey: fmt.Sprintf("%s#%d", reviewRepo, number), Repo: reviewRepo,
		IssueNumber: number, State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := h.db.Tasks(ctx, store.Filter{Repo: reviewRepo, State: store.Queued})
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if task.IssueNumber == number {
			return task
		}
	}
	t.Fatalf("queued task #%d was not seeded", number)
	return store.Task{}
}

// reopen closes the seeded store and reopens it, so every restart observes
// only durable state plus what startup recovery rebuilds.
func (h *startupDeferredHandoff) reopen(t *testing.T) {
	t.Helper()
	if err := h.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(h.fx.dbPath, 100)
	if err != nil {
		t.Fatal(err)
	}
	h.db = db
}

func startupEngine(h *startupDeferredHandoff, resolve func(context.Context, string) (config.Repo, error)) *runner.Engine {
	return &runner.Engine{
		Store: h.db, LogRoot: h.logsDir, Worktrees: h.worktrees,
		ResolveRepo: resolve,
		Detached:    runner.NewDetachedSessions(runner.CLI{}, h.fx.runtimeDir, h.fx.binary),
	}
}

// TestReviewerCIHandoffStartupHoldsTaskScopedUntilCleanupIsVerified is the
// restart regression for the invariant: the exact committed Reviewer CI
// handoff with an incomplete cleanup keeps only its associated task out of
// scheduling — irrespective of process liveness — while unrelated tasks stay
// claimable. Every arm drives a restart with the blocker still present (so
// the hold is rebuilt while cleanup is owed) before the successful restart
// that verifies the cleanup and releases the hold, and the retained reason
// stays a redacted bounded single line.
func TestReviewerCIHandoffStartupHoldsTaskScopedUntilCleanupIsVerified(t *testing.T) {
	for _, name := range []string{"locked_scratch", "repo_config_failure", "sidecar_unlink_failure"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			h := seedStartupDeferredHandoff(t)
			unrelated := h.seedQueuedDiscovery(t, 2)
			if name == "locked_scratch" {
				cmd := exec.CommandContext(ctx, "git", "-C", h.ws.Dir, "worktree", "lock", h.scratch.Dir)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("lock review worktree: %s (%v)", out, err)
				}
			} else if name == "sidecar_unlink_failure" {
				if os.Geteuid() == 0 {
					t.Skip("file permissions cannot block root unlink")
				}
				// The read-only run-log directory blocks exactly the frozen
				// sidecar removal after the verified scratch cleanup.
				if err := os.Chmod(filepath.Dir(h.run.LogPath), 0500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					_ = os.Chmod(filepath.Dir(h.run.LogPath), 0700)
				})
			}
			resolve := func(context.Context, string) (config.Repo, error) { return h.repo, nil }
			if name == "repo_config_failure" {
				resolve = func(context.Context, string) (config.Repo, error) {
					return config.Repo{}, fmt.Errorf("fixture: repository configuration unavailable\nghp_FIXTURESECRETTOKEN0123456789 %s", strings.Repeat("x", 300))
				}
			}
			assertHold := func(wantCause string, credentials bool) {
				t.Helper()
				reason, held := h.db.TaskHold(h.task.ID)
				if !held {
					t.Fatalf("startup must hold the task whose cleanup is owed (want cause %q)", wantCause)
				}
				if len([]rune(reason)) > 243 || strings.ContainsAny(reason, "\n\r") || strings.Contains(reason, "ghp_FIXTURESECRETTOKEN0123456789") {
					t.Fatalf("the retained reason must be a bounded single line with credentials suppressed: %q", reason)
				}
				if wantCause != "" && !strings.Contains(reason, wantCause) {
					t.Fatalf("the retained reason must carry the cause %q: %q", wantCause, reason)
				}
				if credentials && !strings.Contains(reason, "[REDACTED]") {
					t.Fatalf("the retained reason must redact the credential-bearing cause: %q", reason)
				}
			}

			// Restart 1: the settle fails before the verified cleanup
			// completes. Only the handoff's own task is held.
			h.reopen(t)
			_, unresolved, err := adoptRunners(ctx, ctx, service.NewRuntime(service.Repos{Store: h.db}),
				startupEngine(h, resolve), h.fx.runtimeDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(unresolved) != 0 {
				t.Fatalf("the classified handoff must leave the global unattached protection: %d", len(unresolved))
			}
			switch name {
			case "locked_scratch":
				assertHold("cannot remove a locked working tree", false)
				if processAlive(h.meta.ChildPID, h.meta.ChildStartTime) || processAlive(h.meta.ShimPID, h.meta.ShimStartTime) {
					t.Fatal("the verified close must precede the failed scratch cleanup")
				}
				for _, path := range []string{h.scratch.Dir, h.continuation} {
					if _, serr := os.Stat(path); serr != nil {
						t.Fatalf("the failed cleanup must preserve %s: %v", path, serr)
					}
				}
				// The next startup must rebuild the hold even without an exit
				// journal when both original process identities are gone.
				if err := os.Remove(filepath.Join(h.meta.Dir, "exit.json")); err != nil {
					t.Fatal(err)
				}
			case "repo_config_failure":
				assertHold("repository configuration unavailable", true)
				// Prep failure: the processes are still alive yet must not
				// pause claims for unrelated work.
				if !processAlive(h.meta.ChildPID, h.meta.ChildStartTime) || !processAlive(h.meta.ShimPID, h.meta.ShimStartTime) {
					t.Fatal("the prep failure must happen before any close")
				}
				if _, serr := os.Stat(h.scratch.Dir); serr != nil {
					t.Fatalf("the prep failure must preserve the scratch: %v", serr)
				}
			case "sidecar_unlink_failure":
				assertHold("remove detached Reviewer continuation", false)
				// The verified scratch cleanup succeeded before the blocked
				// sidecar removal, and the durable sidecar stays readable.
				if _, serr := os.Stat(h.scratch.Dir); !errors.Is(serr, os.ErrNotExist) {
					t.Fatalf("the scratch must be cleaned before the blocked sidecar removal: %v", serr)
				}
				if _, serr := os.Stat(h.continuation); serr != nil {
					t.Fatalf("the frozen sidecar must survive the blocked removal: %v", serr)
				}
				if _, serr := os.ReadFile(h.continuation); serr != nil {
					t.Fatalf("the frozen sidecar must stay readable: %v", serr)
				}
				// The removed scratch must leave no Git registration behind.
				listing, lerr := exec.CommandContext(ctx, "git", "-C", h.ws.Dir, "worktree", "list", "--porcelain").CombinedOutput()
				if lerr != nil {
					t.Fatalf("list worktrees: %s (%v)", listing, lerr)
				}
				if strings.Contains(string(listing), h.scratch.Dir) {
					t.Fatalf("the scratch registration remains: %s", listing)
				}
			}
			// Unrelated tasks stay claimable at the same capacity.
			next, claimed, err := h.db.Claim(ctx, 1, []string{reviewRepo})
			if err != nil || !claimed || next.ID != unrelated.ID {
				t.Fatalf("unrelated work must stay claimable: #%d claimed=%t %v", next.IssueNumber, claimed, err)
			}
			// The accepted cancel of the unrelated task releases capacity,
			// and the held task still keeps out of scheduling.
			if err := h.db.Change(ctx, func(tx *store.Tx) error {
				_, err := hitl.Apply(ctx, tx, next.ID, "cancel", hitl.ChannelControlAPI, nil)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, claimed, err = h.db.Claim(ctx, 1, []string{reviewRepo}); err != nil || claimed {
				t.Fatalf("the held task must stay out of scheduling after the blocker: claimed=%t %v", claimed, err)
			}

			// Restart 2 with the blocker still present: the hold is rebuilt
			// from the durable evidence and the blocked task stays out of
			// scheduling while unrelated work flows.
			h.reopen(t)
			if _, held := h.db.TaskHold(h.task.ID); held {
				t.Fatal("the reopened store must start without a hold")
			}
			_ = h.seedQueuedDiscovery(t, 3)
			_, unresolved, err = adoptRunners(ctx, ctx, service.NewRuntime(service.Repos{Store: h.db}),
				startupEngine(h, resolve), h.fx.runtimeDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(unresolved) != 0 {
				t.Fatalf("restart with the blocker still present must keep the classified handoff out of the global protection: %d", len(unresolved))
			}
			assertHold("", false)
			next, claimed, err = h.db.Claim(ctx, 1, []string{reviewRepo})
			if err != nil || !claimed || next.IssueNumber != 3 {
				t.Fatalf("unrelated work must flow past the rebuilt hold: #%d claimed=%t %v", next.IssueNumber, claimed, err)
			}
			if err := h.db.Change(ctx, func(tx *store.Tx) error {
				_, err := hitl.Apply(ctx, tx, next.ID, "cancel", hitl.ChannelControlAPI, nil)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, claimed, err = h.db.Claim(ctx, 1, []string{reviewRepo}); err != nil || claimed {
				t.Fatalf("the rebuilt hold must keep the task out of scheduling: claimed=%t %v", claimed, err)
			}

			// Restart 3 with a cleared blocker and reopened store: the
			// verified cleanup completes and only then is the hold released,
			// so the queued reply becomes claimable again.
			switch name {
			case "locked_scratch":
				cmd := exec.CommandContext(ctx, "git", "-C", h.ws.Dir, "worktree", "unlock", h.scratch.Dir)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("unlock review worktree: %s (%v)", out, err)
				}
			case "repo_config_failure":
				resolve = func(context.Context, string) (config.Repo, error) { return h.repo, nil }
			case "sidecar_unlink_failure":
				if err := os.Chmod(filepath.Dir(h.run.LogPath), 0700); err != nil {
					t.Fatal(err)
				}
			}
			h.reopen(t)
			_, unresolved, err = adoptRunners(ctx, ctx, service.NewRuntime(service.Repos{Store: h.db}),
				startupEngine(h, resolve), h.fx.runtimeDir)
			if err != nil || len(unresolved) != 0 {
				t.Fatalf("the cleared restart must settle cleanly: unresolved=%d err=%v", len(unresolved), err)
			}
			if _, held := h.db.TaskHold(h.task.ID); held {
				t.Fatal("the verified cleanup must release the hold")
			}
			for _, path := range []string{h.scratch.Dir, h.continuation} {
				if _, serr := os.Stat(path); !errors.Is(serr, os.ErrNotExist) {
					t.Fatalf("the settled resource %s remains: %v", path, serr)
				}
			}
			next, claimed, err = h.db.Claim(ctx, 1, []string{reviewRepo})
			if err != nil || !claimed || next.ID != h.task.ID {
				t.Fatalf("the released reply must be claimable: #%d claimed=%t %v", next.IssueNumber, claimed, err)
			}
		})
	}
}

func TestReviewerCIHandoffUnverifiedShimsKeepGlobalProtection(t *testing.T) {
	for _, name := range []string{"third_party", "same_task_sibling", "duplicate_reviewer"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			h := seedStartupDeferredHandoff(t)
			unrelated := h.seedQueuedDiscovery(t, 2)
			cmd := exec.CommandContext(ctx, "git", "-C", h.ws.Dir, "worktree", "lock", h.scratch.Dir)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("lock review worktree: %s (%v)", out, err)
			}
			// A third-party shim: identity-complete but bound to a task with no
			// committed handoff proof. Its recorded child is definitely absent while
			// the shim identity (this process) is still live, so the global
			// unattached protection stays active.
			marker, err := sysproc.ProcessMarker(ctx, os.Getpid())
			if err != nil {
				t.Fatal(err)
			}
			guardDir := filepath.Join(h.fx.runtimeDir, "shims", "third-party-worker")
			if err := os.MkdirAll(guardDir, 0700); err != nil {
				t.Fatal(err)
			}
			guard := shim.Meta{ProtocolVersion: shim.ProtocolVersion, Dir: guardDir,
				ShimID: filepath.Base(guardDir), TaskID: "third-party-task", Role: "worker",
				Kind: shim.KindDuplex, RunID: "1", StartedAt: time.Now().UTC(),
				ChildPID: 4194304, ChildStartTime: "absent-guard-child",
				ShimPID: os.Getpid(), ShimStartTime: marker}
			if name != "third_party" {
				guard.TaskID = h.task.ID
			}
			if name == "duplicate_reviewer" {
				guard.Role = "reviewer"
				guard.RunID = h.meta.RunID
			}
			body, err := json.Marshal(guard)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(guardDir, "meta.json"), body, 0600); err != nil {
				t.Fatal(err)
			}
			_, unresolved, err := adoptRunners(ctx, ctx, service.NewRuntime(service.Repos{Store: h.db}),
				startupEngine(h, func(context.Context, string) (config.Repo, error) { return h.repo, nil }), h.fx.runtimeDir)
			if err != nil {
				t.Fatal(err)
			}
			// The proven handoff is task local (held); the live unverified sibling
			// keeps the global protection, so nothing is claimable.
			if _, held := h.db.TaskHold(h.task.ID); !held {
				t.Fatal("the proven handoff must be held task locally")
			}
			wantGuarded := 1
			if name == "duplicate_reviewer" {
				wantGuarded = 2
			}
			if len(unresolved[guard.TaskID]) != wantGuarded {
				t.Fatalf("the unverified sibling must keep the global protection: %v", unresolved)
			}
			if _, claimed, err := h.db.Claim(ctx, 1, []string{reviewRepo}); err != nil || claimed {
				t.Fatalf("the third-party guard must keep claims paused: claimed=%t %v", claimed, err)
			}
			if name != "third_party" && !processAlive(h.meta.ChildPID, h.meta.ChildStartTime) {
				t.Fatal("a live conflicting record must prevent the Reviewer from being closed")
			}
			// Clear the synthetic guard and recover the task-local hold alone.
			if err := os.Remove(filepath.Join(guardDir, "meta.json")); err != nil {
				t.Fatal(err)
			}
			_, unresolved, err = adoptRunners(ctx, ctx, service.NewRuntime(service.Repos{Store: h.db}),
				startupEngine(h, func(context.Context, string) (config.Repo, error) { return h.repo, nil }), h.fx.runtimeDir)
			if err != nil || len(unresolved) != 0 {
				t.Fatalf("the resolved sibling must leave the global protection: %d %v", len(unresolved), err)
			}
			next, claimed, err := h.db.Claim(ctx, 1, []string{reviewRepo})
			if err != nil || !claimed || next.ID != unrelated.ID {
				t.Fatalf("unrelated work must flow past the task-local hold: #%d claimed=%t %v", next.IssueNumber, claimed, err)
			}
		})
	}
}
