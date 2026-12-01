package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// CreateSubtask creates a detached private worktree from the current
// committed HEAD of the task workspace.
func (w *Worktrees) CreateSubtask(ctx context.Context, ws Workspace, id string) (Workspace, error) {
	if ws.Branch == "" {
		return Workspace{}, errors.New("runner: cannot subtask a detached workspace")
	}
	if !subtaskRe.MatchString(id) {
		return Workspace{}, fmt.Errorf("runner: invalid subtask id %q", id)
	}
	if err := w.validateWorkspace(ctx, nil, ws); err != nil {
		return Workspace{}, err
	}
	head, err := w.Head(ctx, ws)
	if err != nil {
		return Workspace{}, err
	}
	sub := filepath.Join(filepath.Dir(ws.Dir), issueNumber(ws.Branch)+"-sub-"+id)
	if _, err := os.Stat(sub); err == nil {
		return Workspace{}, fmt.Errorf("runner: subtask worktree %s already exists", sub)
	}
	if _, err := w.git(ctx, nil, ws.Dir, "worktree", "add", "--detach", sub, head); err != nil {
		return Workspace{}, fmt.Errorf("runner: create subtask worktree: %w", err)
	}
	return Workspace{Dir: sub, Branch: "", BaseSHA: head}, nil
}

// ReopenSubtask keeps work from an interrupted wave, including uncommitted edits.
func (w *Worktrees) ReopenSubtask(ctx context.Context, target Workspace, id, baseSHA string) (Workspace, bool, error) {
	if !subtaskRe.MatchString(id) || target.Branch == "" || baseSHA == "" {
		return Workspace{}, false, errors.New("invalid interrupted subtask identity")
	}
	dir := filepath.Join(filepath.Dir(target.Dir), issueNumber(target.Branch)+"-sub-"+id)
	if fi, err := os.Lstat(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Workspace{}, false, nil
		}
		return Workspace{}, false, err
	} else if !fi.IsDir() {
		return Workspace{}, false, errors.New("interrupted subtask is not a directory")
	}
	source := Workspace{Dir: dir, BaseSHA: baseSHA}
	if err := w.sameCache(ctx, target, source); err != nil {
		return Workspace{}, false, err
	}
	if _, err := w.git(ctx, nil, source.Dir, "merge-base", "--is-ancestor", baseSHA, "HEAD"); err != nil {
		return Workspace{}, false, fmt.Errorf("interrupted subtask no longer descends from its wave base: %w", err)
	}
	return source, true, nil
}

// ResumeSubtask reuses the original detached working directory and agent
// session. The clean prior patch has already been integrated into target.
func (w *Worktrees) ResumeSubtask(ctx context.Context, target Workspace, id string) (Workspace, error) {
	if !subtaskRe.MatchString(id) || target.Branch == "" {
		return Workspace{}, fmt.Errorf("runner: invalid retained subtask identity")
	}
	dir := filepath.Join(filepath.Dir(target.Dir), issueNumber(target.Branch)+"-sub-"+id)
	source := Workspace{Dir: dir}
	if err := w.sameCache(ctx, target, source); err != nil {
		return Workspace{}, err
	}
	status, err := w.git(ctx, nil, dir, "status", "--porcelain")
	if err != nil || status != "" {
		return Workspace{}, fmt.Errorf("runner: subtask worktree is not clean")
	}
	head, err := w.Head(ctx, target)
	if err != nil {
		return Workspace{}, err
	}
	if _, err := w.git(ctx, nil, dir, "checkout", "--detach", head); err != nil {
		return Workspace{}, err
	}
	source.BaseSHA = head
	return source, nil
}

// Integrate cherry-picks the legitimate (not already applied) commits from
// the detached source subtask onto the target branch. It is a no-op when
// nothing to integrate and aborts the cherry-pick on conflict.
func (w *Worktrees) Integrate(ctx context.Context, target, source Workspace) error {
	if target.Branch == "" || source.Branch != "" {
		return errors.New("runner: integration requires a task branch and a detached subtask")
	}
	if err := w.sameCache(ctx, target, source); err != nil {
		return err
	}
	out, err := w.git(ctx, nil, source.Dir, "cherry", target.Branch, "HEAD", source.BaseSHA)
	if err != nil {
		return err
	}
	needed := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		if sha, found := strings.CutPrefix(line, "+ "); found {
			needed[sha] = true
		}
	}
	history, err := w.git(ctx, nil, source.Dir, "rev-list", "--reverse", "--topo-order", source.BaseSHA+"..HEAD")
	if err != nil {
		return err
	}
	args := []string{"cherry-pick", "--no-gpg-sign"}
	for _, sha := range strings.Fields(history) {
		if needed[sha] {
			args = append(args, sha)
		}
	}
	if len(args) == 2 {
		return nil
	}
	if _, err := w.git(ctx, nil, target.Dir, identityArgs(args...)...); err != nil {
		abortCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, abortErr := w.git(abortCtx, nil, target.Dir, "cherry-pick", "--abort")
		return errors.Join(err, abortErr)
	}
	return nil
}

func (w *Worktrees) sameCache(ctx context.Context, target, source Workspace) error {
	if filepath.Clean(target.Dir) == filepath.Clean(source.Dir) || filepath.Dir(target.Dir) != filepath.Dir(source.Dir) {
		return errors.New("runner: invalid subtask location")
	}
	if err := w.validateWorkspace(ctx, nil, target); err != nil {
		return err
	}
	if err := w.validateWorkspace(ctx, nil, source); err != nil {
		return err
	}
	belongs := func(ws Workspace) (string, error) {
		return w.git(ctx, nil, ws.Dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	}
	a, err := belongs(target)
	if err != nil {
		return err
	}
	b, err := belongs(source)
	if err != nil {
		return err
	}
	if a != b {
		return errors.New("runner: subtask belongs to a different Git cache")
	}
	return nil
}

// RemoveSubtask safely removes an ephemeral subtask worktree only; the main
// task workspace and branch are untouched.
func (w *Worktrees) RemoveSubtask(ctx context.Context, target, source Workspace) error {
	if source.Branch != "" || !strings.HasPrefix(filepath.Base(source.Dir), issueNumber(target.Branch)+"-sub-") {
		return errors.New("runner: only detached issue subtasks can be removed")
	}
	if err := w.sameCache(ctx, target, source); err != nil {
		return err
	}
	_, err := w.git(ctx, nil, target.Dir, "worktree", "remove", source.Dir)
	return err
}
