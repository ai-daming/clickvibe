package runner

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/budget"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func startTaskBudget(ctx context.Context, task store.Task, hours int) (context.Context, func()) {
	if remaining, limited := taskBudgetRemaining(task, hours, time.Now()); limited {
		return budget.Start(ctx, remaining)
	}
	return context.WithCancel(ctx)
}

func taskBudgetRemaining(task store.Task, hours int, now time.Time) (time.Duration, bool) {
	if hours == 0 {
		return 0, false
	}
	return time.Duration(hours)*time.Hour - task.ActiveTime(now), true
}

func (e *Engine) setupWorktree(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace) error {
	stage := task.State
	review := stage == store.Reviewing
	if !review && task.SetupComplete {
		return nil
	}
	if strings.TrimSpace(repo.WorktreeSetupCmd) == "" {
		if review {
			return nil
		}
		return e.update(ctx, task, func(t *store.Task) { t.SetupComplete = true })
	}
	cli := CLI{}
	switch agent := e.Agent.(type) {
	case CLI:
		cli = agent
	case *CLI:
		cli = *agent
	}
	env, err := cli.childEnv(AgentRequest{})
	if err != nil {
		return err
	}
	record := store.Run{TaskID: task.ID, Role: roleLead, Label: "worktree setup", Backend: "shell"}
	if review {
		record.Role, record.Label = roleReview, "review worktree setup"
		parent, err := e.latestRun(ctx, task.ID, roleLead)
		if err != nil {
			return err
		}
		if parent != nil {
			record.ParentRunID = &parent.ID
		}
	}
	writer, err := runlog.Open(ctx, e.Store, e.LogRoot, *task, record, repo.WorktreeSetupCmd)
	if err != nil {
		return err
	}
	run := writer.Run
	hooks := Hooks{Started: func(pid int, marker string) error {
		return e.Store.SetProcess(ctx, run.ID, pid, marker)
	}}
	trace := func(kind string) func([]byte) error {
		return func(line []byte) error {
			return writer.Trace(ctx, runlog.Entry{Type: kind, Detail: string(line)})
		}
	}
	runErr := runProcess(ctx, execSpec{
		Path: "/bin/sh", Args: []string{"-c", repo.WorktreeSetupCmd}, Dir: ws.Dir, Env: env,
	}, hooks, trace("message"), trace("stderr"))
	run.Summary = "Worktree setup completed"
	finishErr := finishRun(ctx, writer, run, runErr)
	if ctx.Err() != nil || runErr == nil && finishErr != nil {
		return finishErr
	}
	if runErr != nil {
		prompt := fmt.Sprintf("工作区初始化失败。检查配置或依赖后回复即可重试。\n日志：%s\n%v", run.LogPath, finishErr)
		return e.setAttention(ctx, task, store.NeedsInput, "needs_input", prompt, func(t *store.Task) {
			t.ResumeState = stage
		})
	}
	if review {
		return nil
	}
	return e.update(ctx, task, func(t *store.Task) { t.SetupComplete = true })
}
