package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/google/uuid"
)

type workerSession struct {
	Subtask string `json:"subtask"`
	Backend string `json:"backend"`
	ID      string `json:"id"`
}

func (e *Engine) execute(ctx context.Context, task *store.Task, repo config.Repo) error {
	issue, err := e.GitHub.GetIssue(ctx, repo, task.IssueKey)
	if err != nil {
		return err
	}
	if issue.IsPullRequest || issue.State != "open" {
		return e.update(ctx, task, func(t *store.Task) { t.State = store.Cancelled })
	}
	root, err := e.Worktrees.Prepare(ctx, repo, task.IssueNumber)
	if err != nil {
		return err
	}
	if task.ReviewRounds > 0 && task.ReviewReport != "" {
		if err := e.hotFix(ctx, task, repo, root, issue); err != nil {
			return err
		}
	} else if err := e.runPlan(ctx, task, repo, root, issue); err != nil {
		return err
	}
	head, err := e.Worktrees.Head(ctx, root)
	if err != nil {
		return err
	}
	if root.BaseSHA == head {
		return ErrNoChanges
	}
	if err := e.update(ctx, task, func(t *store.Task) {
		t.PendingEffect = "push:" + head
		t.Branch = root.Branch
	}); err != nil {
		return err
	}
	if err := e.Worktrees.PushSHA(ctx, repo, root, head); err != nil {
		return fmt.Errorf("push %s: %w", root.Branch, err)
	}
	return e.afterPush(ctx, task, repo, head)
}

func (e *Engine) runPlan(ctx context.Context, task *store.Task, repo config.Repo,
	root Workspace, issue discovery.Issue) error {
	plan, err := loadPlan(task.PlanJSON)
	if err != nil {
		return err
	}
	if err := plan.validate(); err != nil {
		return err
	}
	waves, err := orderWaves(plan.Waves)
	if err != nil {
		return err
	}
	if plan.CompletedWaves < 0 || plan.CompletedWaves > len(waves) {
		return fmt.Errorf("invalid completed wave index")
	}

	for i := plan.CompletedWaves; i < len(waves); i++ {
		if plan.WaveBaseSHA == "" {
			plan.WaveBaseSHA, err = e.Worktrees.Head(ctx, root)
			if err != nil {
				return err
			}
			blob, err := json.Marshal(plan)
			if err != nil {
				return err
			}
			if err := e.update(ctx, task, func(t *store.Task) { t.PlanJSON = string(blob) }); err != nil {
				return err
			}
		}
		current, err := e.Store.Task(ctx, task.ID)
		if err != nil {
			return err
		}
		role, err := e.ResolveRepo(ctx, repo.Repo)
		if err != nil {
			return err
		}
		session, err := e.runWave(ctx, current, role.Roles.Worker, root, issue, waves[i], i+1, plan.WaveBaseSHA)
		if err != nil {
			return err
		}
		plan.CompletedWaves = i + 1
		plan.WaveBaseSHA = ""
		blob, err := json.Marshal(plan)
		if err != nil {
			return err
		}
		if err := e.update(ctx, task, func(t *store.Task) {
			t.PlanJSON = string(blob)
			t.SessionID = session
			t.ReconcileAction = ""
		}); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) runWave(ctx context.Context, task store.Task, role config.Role, root Workspace,
	issue discovery.Issue, wave []Subtask, index int, baseSHA string) (string, error) {
	type work struct {
		spec    Subtask
		ws      Workspace
		session workerSession
		prior   store.Run
		err     error
	}
	priorRuns := make(map[string]store.Run)
	recovering := task.ReconcileAction != ""
	if recovering {
		runs, err := e.Store.Runs(ctx, task.ID, false)
		if err != nil {
			return "", err
		}
		for _, run := range runs {
			if run.Stage == "wave" && run.WaveIndex == index {
				priorRuns[run.SubtaskID] = run
			}
		}
	}
	items := make([]work, len(wave))
	for i, subtask := range wave {
		item := work{spec: subtask, session: workerSession{Subtask: subtask.ID, Backend: role.Backend, ID: uuid.NewString()}}
		var reopened bool
		if recovering {
			var err error
			item.ws, reopened, err = e.Worktrees.ReopenSubtask(ctx, root, subtask.ID, baseSHA)
			if err != nil {
				return "", err
			}
		}
		if reopened {
			item.prior = priorRuns[subtask.ID]
		} else {
			if recovering {
				head, err := e.Worktrees.Head(ctx, root)
				if err != nil {
					return "", err
				}
				if head != baseSHA {
					return "", fmt.Errorf("cannot recreate a missing subtask from a changed wave baseline")
				}
			}
			var err error
			item.ws, err = e.Worktrees.CreateSubtask(ctx, root, subtask.ID)
			if err != nil {
				return "", err
			}
			if item.ws.BaseSHA != baseSHA {
				return "", fmt.Errorf("cannot recreate a missing subtask from a changed wave baseline")
			}
		}
		items[i] = item
	}

	waveCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var group sync.WaitGroup
	for i := range items {
		entry := &items[i]
		group.Add(1)
		go func() {
			defer group.Done()
			var err error
			if entry.prior.Status == "done" {
				entry.session.Backend, entry.session.ID = entry.prior.Backend, entry.prior.SessionID
			} else {
				req := AgentRequest{
					Role: role, WorkDir: entry.ws.Dir, SessionDir: sessionDir(entry.ws),
					SessionID: entry.session.ID, Prompt: workerPrompt(issue, entry.spec, task.Steering, task.ReplyText),
				}
				if entry.prior.ID != 0 {
					req.Prompt += "\nThis is a resumed wave. Inspect the existing uncommitted work and continue it."
					if role.Backend == "pi" && entry.prior.Backend == role.Backend {
						if _, sessionErr := piSession(req.SessionDir, entry.prior.SessionID, req.WorkDir); sessionErr == nil {
							req.SessionID, req.Resume = entry.prior.SessionID, true
						}
					}
				}
				var result Result
				result, err = e.runAgent(waveCtx, task.ID, store.Run{Stage: "wave", WaveIndex: index, SubtaskID: entry.spec.ID}, req)
				if result.SessionID != "" {
					entry.session.ID = result.SessionID
				}
			}
			if err == nil {
				err = e.commitSubtask(waveCtx, entry.ws)
			}
			if err != nil {
				entry.err = fmt.Errorf("subtask %s: %w", entry.spec.ID, err)
				cancel()
			}
		}()
	}
	group.Wait()
	var failures []error
	for _, item := range items {
		if item.err != nil {
			failures = append(failures, item.err)
		}
	}
	if len(failures) != 0 {
		return "", errors.Join(failures...)
	}
	for _, item := range items {
		if err := e.Worktrees.Integrate(ctx, root, item.ws); err != nil {
			return "", fmt.Errorf("integrate %s: %w", item.spec.ID, err)
		}
	}
	blob, err := json.Marshal(items[len(items)-1].session)
	return string(blob), err
}

func (e *Engine) commitSubtask(ctx context.Context, ws Workspace) error {
	head, err := e.Worktrees.Commit(ctx, ws)
	if errors.Is(err, ErrNoChanges) {
		return nil
	}
	if err != nil {
		return err
	}
	return validatePatchSize(ctx, ws.Dir, ws.BaseSHA, head)
}

func (e *Engine) hotFix(ctx context.Context, task *store.Task, repo config.Repo, root Workspace, issue discovery.Issue) error {
	var prior workerSession
	if err := json.Unmarshal([]byte(task.SessionID), &prior); err != nil {
		return fmt.Errorf("load prior worker session: %w", err)
	}
	var ws Workspace
	var attempt store.Run
	if task.ReconcileAction != "" {
		runs, err := e.Store.Runs(ctx, task.ID, false)
		if err != nil {
			return err
		}
		for _, run := range runs {
			switch {
			case run.Stage == "review":
				attempt = store.Run{}
			case run.Stage == "wave" && run.WaveIndex == 0 && run.SubtaskID == prior.Subtask:
				attempt = run
			}
		}
	}
	if attempt.ID != 0 {
		verdict, err := review.Parse(task.ReviewReport)
		if err != nil {
			return err
		}
		var found bool
		ws, found, err = e.Worktrees.ReopenSubtask(ctx, root, prior.Subtask, verdict.Baseline)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("interrupted hot-fix worktree is missing")
		}
		prior.Backend, prior.ID = attempt.Backend, attempt.SessionID
	} else {
		var err error
		ws, err = e.Worktrees.ResumeSubtask(ctx, root, prior.Subtask)
		if err != nil {
			return err
		}
	}
	latest, err := e.Store.Task(ctx, task.ID)
	if err != nil {
		return err
	}
	if attempt.Status != "done" {
		if prior.Backend != repo.Roles.Worker.Backend {
			prior.Backend, prior.ID = repo.Roles.Worker.Backend, ""
		}
		prompt := hotFixPrompt(issue, latest.ReviewReport, latest.Steering, latest.ReplyText)
		if attempt.ID != 0 {
			prompt += "\nThis hot fix was interrupted. Preserve and continue its existing changes."
		}
		result, err := e.runAgent(ctx, task.ID, store.Run{Stage: "wave", SubtaskID: prior.Subtask},
			AgentRequest{
				Role: repo.Roles.Worker, WorkDir: ws.Dir, SessionDir: sessionDir(ws), SessionID: prior.ID, Resume: prior.ID != "",
				Prompt: prompt,
			})
		if err != nil {
			return err
		}
		if result.SessionID != "" {
			prior.ID = result.SessionID
		}
	}
	if err := e.commitSubtask(ctx, ws); err != nil {
		return err
	}
	if err := e.Worktrees.Integrate(ctx, root, ws); err != nil {
		return err
	}
	blob, err := json.Marshal(prior)
	if err != nil {
		return err
	}
	return e.update(ctx, task, func(t *store.Task) {
		t.SessionID = string(blob)
		t.ReconcileAction = ""
	})
}

func sessionDir(ws Workspace) string {
	return filepath.Join(filepath.Dir(filepath.Dir(ws.Dir)), "sessions")
}
