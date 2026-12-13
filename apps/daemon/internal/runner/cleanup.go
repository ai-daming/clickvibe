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
	_, err := w.CleanupTerminal(ctx, repo, number, nil)
	return err
}

// errCleanupStaleTerminal is the internal sentinel of cleanupGitWorktrees:
// the recheck reported the issue's task no longer terminal at the revision
// the caller selected, so nothing was removed and the caller reports no
// failure.
var errCleanupStaleTerminal = errors.New("runner: terminal issue started another round before cleanup")

// terminalRecheck reports whether the issue's task is still terminal at the
// revision the caller selected. A false result without error skips the
// cleanup; an error fails it.
type terminalRecheck func(context.Context) (bool, error)

// CleanupTerminal removes the terminal issue's registered worktrees and
// managed temp directory, retaining Git history. When recheck is non-nil it
// runs under the per-repository cache lock — the same lock Worktrees.Prepare
// holds — before anything is removed, and again under the managed temp lock
// before the issue temp directory is removed, so a task that starts its next
// round in between keeps its live resources: nothing is removed and the
// caller reports (false, nil), leaving the earlier round's leftovers to the
// next terminal cleanup. The bool reports whether the cleanup ran.
func (w *Worktrees) CleanupTerminal(ctx context.Context, repo config.Repo, number int, recheck terminalRecheck) (bool, error) {
	if w.StateDir == "" {
		if err := w.cleanupGitWorktrees(ctx, repo, number, recheck); err != nil {
			if errors.Is(err, errCleanupStaleTerminal) {
				return false, nil
			}
			return false, err
		}
		return true, nil
	}
	key, err := managedRepoKey(repo)
	if err != nil {
		return false, err
	}
	if number <= 0 {
		return false, errors.New("invalid issue number for worktree cleanup")
	}
	gitErr := w.cleanupGitWorktrees(ctx, repo, number, recheck)
	if errors.Is(gitErr, errCleanupStaleTerminal) {
		return false, nil
	}
	state, err := openManagedState(w.StateDir, w.Proxy)
	if err != nil {
		return false, errors.Join(gitErr, err)
	}
	defer state.Close()
	// The issue temp directory is shared by every round of the issue, and
	// the next round's launch locks the same managed repository directory:
	// re-check under that lock before removing it.
	var eligible func(os.FileInfo) (bool, error)
	stale := false
	if recheck != nil {
		eligible = func(os.FileInfo) (bool, error) {
			still, err := recheck(ctx)
			if err != nil {
				return false, fmt.Errorf("terminal worktree cleanup recheck: %w", err)
			}
			stale = !still
			return still, nil
		}
	}
	_, tempErr := w.removeManagedTempWith(ctx, state, key, fmt.Sprintf("issue-%d", number), "", eligible, removeManagedEntry)
	if tempErr == nil && stale {
		return false, nil
	}
	return gitErr == nil && tempErr == nil, errors.Join(gitErr, tempErr)
}

func (w *Worktrees) cleanupGitWorktrees(ctx context.Context, repo config.Repo, number int, recheck terminalRecheck) error {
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
	if recheck != nil {
		still, err := recheck(ctx)
		if err != nil {
			return fmt.Errorf("terminal worktree cleanup recheck: %w", err)
		}
		if !still {
			return errCleanupStaleTerminal
		}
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
		taskWorktree := filepath.Dir(path) == dir && (isIssueTaskWorktreeLeaf(base, number) || strings.HasPrefix(base, subtaskPrefix))
		reviewWorktree := filepath.Dir(path) == filepath.Join(dir, ".reviews") && strings.HasPrefix(base, issue+"-")
		if !taskWorktree && !reviewWorktree {
			continue
		}
		if taskWorktree && isIssueTaskWorktreeLeaf(base, number) {
			// Git refuses to remove a Lead checkout that has unsaved edits.
			// This also covers edits made after a terminal state was committed.
			_, leadErr = w.git(ctx, &repo, cache, "worktree", "remove", path)
			continue
		}
		if _, err := w.git(ctx, &repo, cache, "worktree", "remove", "--force", path); err != nil {
			return errors.Join(leadErr, err)
		}
	}
	if leadErr != nil {
		return leadErr
	}
	// Every round's task worktree keeps its worker root beside the
	// worktrees; the leaf names the round, so remove exactly the matched
	// leaves and nothing else.
	return removeIssueWorkerRoots(dir, issue, number)
}

// removeIssueWorkerRoots removes the worker root of every round leaf of the
// issue, keeping round 1's exact removal and never touching a foreign leaf.
func removeIssueWorkerRoots(dir, issue string, number int) error {
	removed := os.RemoveAll((Workspace{Dir: filepath.Join(dir, issue)}).WorkerRoot())
	entries, err := os.ReadDir(filepath.Join(dir, ".cv-worker"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return removed
		}
		return errors.Join(removed, err)
	}
	for _, entry := range entries {
		if !isIssueTaskWorktreeLeaf(entry.Name(), number) {
			continue
		}
		if err := os.RemoveAll((Workspace{Dir: filepath.Join(dir, entry.Name())}).WorkerRoot()); err != nil {
			return errors.Join(removed, err)
		}
	}
	return removed
}
