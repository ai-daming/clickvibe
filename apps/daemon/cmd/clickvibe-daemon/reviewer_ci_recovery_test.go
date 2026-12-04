package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
