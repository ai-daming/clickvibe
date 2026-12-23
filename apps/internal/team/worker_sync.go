package team

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// cv_sync's one-way baseline sync. The team Lead advances the integration
// baseline t.base through cv_integrate; an in-flight worker pulls that
// baseline into its own private clone through this file's helpers:
// syncBaseline (tool entry point), importBaselineCommits (one-way pack,
// mirror of importPrivateCommits) and abortBaselineMerge (clean rollback).
// Invariants: the private clone never regains a writable origin; the merge
// runs entirely in the sandbox; a dirty worktree or conflict aborts with no
// residual merge state; t.base unchanged is an idempotent no-op; git never
// runs under t.mu.

// syncBaseline is the entry point the cv_sync tool invocation reaches for a
// worker session. It reads the team's current integration baseline t.base
// and, when it has advanced past the member's effective baseline
// (m.syncedBase, initially m.start), imports the new baseline commits
// one-way into the member's private clone and merges them into its
// worktree branch. It returns a human-readable English status naming the
// effective baseline SHA; a no-op when t.base has not advanced reports
// "up to date" at the current baseline.
//
// Failure contract: a dirty worktree or a merge conflict aborts cleanly —
// no merge state is left behind and the error names the cause and the
// conflicting paths. Cancellation propagates: the merge rollback runs on a
// detached context so a cancelled sync still leaves no residual state.
func (t *team) syncBaseline(ctx context.Context, m *member) (string, error) {
	if m == nil {
		return "", errors.New("cv_sync requires a member session")
	}
	// Snapshot under the team lock; git runs entirely outside it.
	t.mu.Lock()
	base := t.base
	synced := m.syncedBase
	if synced == "" {
		synced = m.start
	}
	wt, repo := m.wt, t.repo
	t.mu.Unlock()
	if wt == "" || repo == "" {
		return "", errors.New("cv_sync: no private workspace to sync into")
	}
	if base == synced {
		return fmt.Sprintf("Already up to date: integration baseline %s is the latest the Lead has integrated; no changes to merge.", base), nil
	}
	if err := importBaselineCommits(ctx, repo, wt, synced, base); err != nil {
		return "", fmt.Errorf("cv_sync: %v", err)
	}
	if err := mergeBaseline(ctx, wt, base); err != nil {
		return "", err
	}
	// Only a fully merged worktree advances the member's baseline, so the
	// next cv_done packs head ^syncedBase without losing or duplicating
	// history.
	t.mu.Lock()
	m.syncedBase = base
	t.mu.Unlock()
	return fmt.Sprintf("Synced integration baseline %s into your workspace: the Lead's integrated commits are now merged and ready to build on.", base), nil
}

// importBaselineCommits streams the missing baseline objects one-way from
// the trusted project repository into the worker's private clone — the
// mirror image of importPrivateCommits — so the sandboxed merge can run
// without the clone ever holding a writable remote. from is the member's
// current synced baseline, into the team baseline to import.
func importBaselineCommits(ctx context.Context, repo, wt, from, into string) error {
	if !fullGitSHA(from) || !fullGitSHA(into) {
		return fmt.Errorf("baseline import: invalid full commit SHA")
	}
	indexArgv, err := privateGitArgv([]string{"index-pack", "--stdin", "--strict"}, wt)
	if err != nil {
		return fmt.Errorf("index-pack argv: %s", redactSecrets(oneLine(err.Error())))
	}
	// pack-objects runs in the trusted repository; index-pack runs sandboxed
	// inside the private clone, reading no private repository configuration.
	if err := pipePack(ctx, []string{"git", "-C", repo, "pack-objects", "--stdout", "--revs"}, repo, into+"\n^"+from+"\n", indexArgv, wt); err != nil {
		return fmt.Errorf("baseline import: %v", err)
	}
	return nil
}

// mergeBaseline merges the imported baseline into the member's detached
// worktree head. It refuses a dirty worktree outright, refuses to replace
// local ignored files the baseline would overwrite, and aborts the merge on
// conflict so no residual state survives. Every path is read from git with
// NUL-separated output inside the sandbox; no host filesystem probe decides.
func mergeBaseline(ctx context.Context, wt, into string) error {
	// -z keeps every raw path byte intact (quotes, spaces, non-UTF8 names).
	st, err := privateGit(ctx, wt, "", "status", "--porcelain", "--untracked-files=normal", "-z")
	if err != nil {
		return fmt.Errorf("cv_sync: inspect workspace: %s", privateGitCommandFailure("status", err, st))
	}
	var dirty []string
	fields := strings.Split(st, "\x00")
	for i := 0; i < len(fields); i++ {
		entry := fields[i]
		if entry == "" {
			continue
		}
		// A rename/copy record carries its origin path as a second field.
		if len(entry) > 1 && (entry[0] == 'R' || entry[0] == 'C') && entry[1] == ' ' {
			i++
		}
		if len(entry) > 3 {
			dirty = append(dirty, entry[3:])
		}
	}
	if len(dirty) != 0 {
		return fmt.Errorf("cv_sync: dirty with uncommitted changes to %s; commit them or hand off with cv_done before syncing", oneLine(strings.Join(dirty, "; ")))
	}
	// A pre-existing merge state belongs to the worker (an earlier crashed
	// sync or its own merge): refuse instead of silently clobbering it.
	if mergeHead, err := privateGit(ctx, wt, "", "rev-parse", "-q", "--verify", "MERGE_HEAD"); err == nil {
		return fmt.Errorf("cv_sync: a previous merge (into %s) is still in progress in your workspace; finish or roll it back (git merge --abort) before syncing", short(strings.TrimSpace(mergeHead)))
	}
	// Local ignored files present in the worktree, listed by git itself so
	// no host probe decides and every path byte survives verbatim.
	ignored, ierr := privateGit(ctx, wt, "", "ls-files", "--others", "--ignored", "--exclude-standard", "-z")
	if ierr != nil {
		return fmt.Errorf("cv_sync: inspect ignored files: %s", privateGitCommandFailure("ls-files", ierr, ignored))
	}
	// git's own --no-overwrite-ignore still silently replaces local ignored
	// files here, so the guard is ours: any incoming path that collides with
	// a local ignored file — exactly or as a directory prefix — is refused
	// by name.
	changed, cerr := privateGit(ctx, wt, "", "diff", "--name-only", "--no-renames", "-z", "HEAD", into)
	if cerr != nil {
		return fmt.Errorf("cv_sync: diff baseline: %s", privateGitCommandFailure("diff", cerr, changed))
	}
	if len(ignored) != 0 && strings.TrimSpace(changed) != "" {
		changedSet := map[string]bool{}
		for _, p := range strings.Split(changed, "\x00") {
			if p != "" {
				changedSet[p] = true
			}
		}
		var overwritten []string
		for _, p := range strings.Split(ignored, "\x00") {
			if p == "" {
				continue
			}
			collision := changedSet[p]
			if !collision {
				for c := range changedSet {
					// A changed path can collide either way: nested under an
					// ignored path, or as a file where an ignored directory sits.
					if strings.HasPrefix(c, p+"/") || strings.HasPrefix(p, c+"/") {
						collision = true
						break
					}
				}
			}
			if collision {
				overwritten = append(overwritten, p)
			}
		}
		if len(overwritten) != 0 {
			return fmt.Errorf("cv_sync: the new baseline would overwrite your local ignored files %s; move or commit them before syncing", oneLine(strings.Join(overwritten, "; ")))
		}
	}
	// --ff and --commit pin the merge against private merge.ff=only or
	// --no-commit style configuration that would refuse or leave an
	// uncommitted merge behind; --no-overwrite-ignore is defense in depth
	// for untracked files.
	_, merr := privateGit(ctx, wt, "", "-c", "user.name=clickvibe", "-c", "user.email=clickvibe@local", "-c", "merge.autostash=false", "merge", "--no-edit", "--ff", "--commit", "--no-overwrite-ignore", into)
	if merr == nil {
		return nil
	}
	// A refusal without MERGE_HEAD (untracked overwrites, lock failures, ...)
	// left nothing to roll back: report git's own diagnostic as-is.
	if _, probeErr := privateGit(ctx, wt, "", "rev-parse", "-q", "--verify", "MERGE_HEAD"); probeErr != nil {
		return fmt.Errorf("cv_sync: merge baseline %s: %s", short(into), privateGitCommandFailure("merge", merr, ""))
	}
	// Collect the conflict paths before the rollback clears the index.
	conflicts, cerr := privateGit(ctx, wt, "", "diff", "--name-only", "--diff-filter=U", "-z")
	if cerr != nil {
		conflicts = ""
	}
	if abortErr := abortBaselineMerge(ctx, wt); abortErr != nil {
		return fmt.Errorf("cv_sync: merge baseline %s failed and the rollback failed (%s)%s", short(into), abortErr, conflictHint(conflicts))
	}
	if hint := conflictHint(conflicts); hint != "" {
		return fmt.Errorf("cv_sync: merge conflicts with baseline %s%s; resolve them in your own commits and sync again, or coordinate with the Lead", short(into), hint)
	}
	// The merge diagnostic already carries git's own refusal wording and
	// the offending paths (untracked overwrites, lock failures, ...).
	return fmt.Errorf("cv_sync: merge baseline %s: %s", short(into), privateGitCommandFailure("merge", merr, ""))
}

// conflictHint renders the NUL-separated unmerged paths for diagnostics.
func conflictHint(conflicts string) string {
	var names []string
	for _, p := range strings.Split(conflicts, "\x00") {
		if p != "" {
			names = append(names, p)
		}
	}
	if len(names) == 0 {
		return ""
	}
	return " in " + oneLine(strings.Join(names, "; "))
}

// abortBaselineMerge rolls back the merge cv_sync itself started (merge
// head, MERGE_MSG, index) with git merge --abort so a failed sync leaves
// the tree exactly as the worker had it. It only ever touches state that
// MERGE_HEAD proves is a merge in progress — never a destructive reset —
// and the rollback runs on a context detached from a possibly cancelled
// sync; an abort failure is reported as-is for the worker to act on.
func abortBaselineMerge(ctx context.Context, wt string) error {
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if _, err := privateGit(dctx, wt, "", "rev-parse", "-q", "--verify", "MERGE_HEAD"); err != nil {
		return errors.New("no merge in progress to roll back")
	}
	if _, err := privateGit(dctx, wt, "", "merge", "--abort"); err != nil {
		return fmt.Errorf("%s", privateGitCommandFailure("merge --abort", err, ""))
	}
	return nil
}
