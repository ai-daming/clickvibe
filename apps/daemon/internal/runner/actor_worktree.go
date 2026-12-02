package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func actorWorktree(target Workspace, actor store.Actor) (Workspace, error) {
	if target.Branch == "" || actor.Role != "worker" || !strings.HasPrefix(actor.ID, "w-") ||
		!subtaskRe.MatchString(actor.ID) || actor.BaseSHA == "" {
		return Workspace{}, errors.New("invalid worker worktree identity")
	}
	dir := filepath.Join(filepath.Dir(target.Dir), issueNumber(target.Branch)+"-sub-"+actor.ID)
	if actor.WorktreePath != dir {
		return Workspace{}, errors.New("worker worktree path does not match its recorded identity")
	}
	return Workspace{Dir: dir, BaseSHA: actor.BaseSHA}, nil
}

// RemoveActorWorktree discards the recorded detached checkout, even if the
// actor failed with dirty files. The Lead checkout and branch remain intact.
func (w *Worktrees) RemoveActorWorktree(ctx context.Context, target Workspace, actor store.Actor) error {
	ws, err := actorWorktree(target, actor)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(ws.Dir); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := w.sameCache(ctx, target, ws); err != nil {
		return err
	}
	_, err = w.git(ctx, nil, target.Dir, "worktree", "remove", "--force", ws.Dir)
	return err
}

// FinalizeActorWorktree records changes from the actor's frozen base and
// commits a successful patch in the detached worktree for the Lead.
func (w *Worktrees) FinalizeActorWorktree(ctx context.Context, target Workspace, actor store.Actor, commit bool) ([]string, error) {
	ws, err := actorWorktree(target, actor)
	if err != nil {
		return nil, err
	}
	if err := w.sameCache(ctx, target, ws); err != nil {
		return nil, err
	}
	if _, err := w.git(ctx, nil, ws.Dir, "merge-base", "--is-ancestor", ws.BaseSHA, "HEAD"); err != nil {
		return nil, fmt.Errorf("worker HEAD no longer descends from its frozen base: %w", err)
	}
	var names []string
	for _, args := range [][]string{
		{"diff", "--no-ext-diff", "--no-renames", "--name-only", "-z", ws.BaseSHA, "--"},
		{"ls-files", "--others", "--exclude-standard", "-z"},
	} {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir, cmd.Env = ws.Dir, w.operationEnv(nil)
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("collect worker changed files: %w", err)
		}
		for name := range strings.SplitSeq(string(out), "\x00") {
			if name != "" {
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	if !commit {
		return names, nil
	}
	for _, name := range names {
		if len(actor.TargetFiles) > 0 && !slices.ContainsFunc(actor.TargetFiles, func(target string) bool {
			return name == target || strings.HasPrefix(name, target+"/")
		}) {
			return names, fmt.Errorf("worker changed %q outside its file assignment", name)
		}
	}
	if _, err := w.Commit(ctx, ws); err != nil && !errors.Is(err, ErrNoChanges) {
		return names, err
	}
	return names, nil
}

func (e *Engine) discardExpiredActorWorktrees(ctx context.Context, taskID string, repo config.Repo) error {
	task, err := e.Store.Task(ctx, taskID)
	if err != nil || task.State == store.Cancelled || task.PendingEffect != "" {
		return err
	}
	actors, err := e.Store.Actors(ctx, task.ID)
	if err != nil {
		return err
	}
	var lead store.Actor
	for _, actor := range actors {
		if actor.State == store.ActorRunning || ProcessAlive(ctx, actor.PID, actor.ProcessStartTime) {
			return fmt.Errorf("actor %s still has active resources after its budget ended", actor.ID)
		}
		if actor.Role == roleLead {
			lead = actor
		}
	}
	for _, actor := range actors {
		if actor.Role != "worker" || actor.State == store.ActorClosed {
			continue
		}
		w, ok := e.Worktrees.(*Worktrees)
		if !ok || lead.ID == "" {
			return errors.New("runner: previous worker worktree cannot be located")
		}
		target := Workspace{Dir: lead.WorktreePath, Branch: task.Branch, BaseSHA: lead.BaseSHA}
		if err := w.RemoveActorWorktree(ctx, target, actor); err != nil {
			return err
		}
		if err := e.Store.Change(ctx, func(tx *store.Tx) error {
			actor.State = store.ActorClosed
			if err := tx.SaveActor(&actor); err != nil {
				return err
			}
			return tx.DropActorMessages(task.ID, actor.ID)
		}); err != nil {
			return err
		}
	}
	if lead.ID != "" {
		return e.reclaimBudgetWorkspace(ctx, task, repo, Workspace{
			Dir: lead.WorktreePath, Branch: task.Branch, BaseSHA: lead.BaseSHA,
		})
	}
	return nil
}

// Reclaim the checkout at a budget boundary while preserving local edits on
// the issue branch. An authorized new budget recreates the checkout there.
func (e *Engine) reclaimBudgetWorkspace(ctx context.Context, task store.Task, repo config.Repo, ws Workspace) error {
	w, ok := e.Worktrees.(*Worktrees)
	if !ok || ws.Dir == "" {
		return nil
	}
	if _, err := os.Lstat(ws.Dir); err == nil {
		if _, err := w.Commit(ctx, ws); err != nil && !errors.Is(err, ErrNoChanges) {
			return fmt.Errorf("checkpoint Lead workspace before removing it: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := w.Cleanup(ctx, repo, task.IssueNumber); err != nil {
		return err
	}
	_, err := e.Store.UpdateTask(ctx, task.ID, task.State, func(t *store.Task) error {
		t.SetupComplete = false
		return nil
	})
	return err
}
