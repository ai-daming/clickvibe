package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// Cleanup removes the terminal issue's registered worktrees and managed temp
// directory, retaining Git history.
func (w *Worktrees) Cleanup(ctx context.Context, repo config.Repo, number int) error {
	if w.StateDir == "" {
		return w.cleanupGitWorktrees(ctx, repo, number)
	}
	key, err := managedRepoKey(repo)
	if err != nil {
		return err
	}
	if number <= 0 {
		return errors.New("invalid issue number for worktree cleanup")
	}
	gitErr := w.cleanupGitWorktrees(ctx, repo, number)
	state, err := openManagedState(w.StateDir, w.Proxy)
	if err != nil {
		return errors.Join(gitErr, err)
	}
	defer state.Close()
	_, tempErr := w.removeManagedTemp(ctx, state, key, fmt.Sprintf("issue-%d", number), "", nil)
	return errors.Join(gitErr, tempErr)
}

func (w *Worktrees) cleanupGitWorktrees(ctx context.Context, repo config.Repo, number int) error {
	owner, err := sanitize(repoOwner(repo), "owner")
	if err != nil {
		return err
	}
	name, err := sanitize(repoName(repo), "repo")
	if err != nil {
		return err
	}
	if number <= 0 {
		return errors.New("invalid issue number for worktree cleanup")
	}
	root, err := w.root()
	if err != nil {
		return err
	}
	cache := w.cacheDir(root, owner, name)
	if _, err := os.Lstat(cache); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	lock, err := lockRepo(ctx, filepath.Join(filepath.Dir(cache), "cache.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	url, err := w.git(ctx, &repo, cache, "config", "--get", "remote.origin.url")
	if err != nil {
		return fmt.Errorf("read Git origin for worktree cleanup: %w", err)
	}
	if url != w.cloneURL(repo) {
		return errors.New("cannot clean a worktree with a different Git origin")
	}
	registered, err := w.git(ctx, &repo, cache, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return err
	}
	dir := worktreesDir(cache)
	issue := fmt.Sprintf("issue-%d", number)
	subtaskPrefix := issueNumber("clickvibe/"+issue) + "-sub-"
	var leadErr error
	for _, line := range strings.Split(registered, "\x00") {
		path, ok := strings.CutPrefix(line, "worktree ")
		if !ok {
			continue
		}
		base := filepath.Base(path)
		taskWorktree := filepath.Dir(path) == dir && (base == issue || strings.HasPrefix(base, subtaskPrefix))
		reviewWorktree := filepath.Dir(path) == filepath.Join(dir, ".reviews") && strings.HasPrefix(base, issue+"-")
		if !taskWorktree && !reviewWorktree {
			continue
		}
		if taskWorktree && base == issue {
			// Git refuses to remove a Lead checkout that has unsaved edits.
			// This also covers edits made after a terminal state was committed.
			_, leadErr = w.git(ctx, &repo, cache, "worktree", "remove", path)
			continue
		}
		if _, err := w.git(ctx, &repo, cache, "worktree", "remove", "--force", path); err != nil {
			return errors.Join(leadErr, err)
		}
	}
	return errors.Join(leadErr, os.RemoveAll((Workspace{Dir: filepath.Join(dir, issue)}).WorkerRoot()))
}
