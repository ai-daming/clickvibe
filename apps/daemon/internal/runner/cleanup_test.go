package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

func TestCleanupRemovesOnlyTheTerminalIssueWorktrees(t *testing.T) {
	ctx := context.Background()
	origin := newOriginRepo(t)
	worktrees := newWorktrees(t, origin)
	done := mustPrepare(t, worktrees, 1)
	continued, err := worktrees.Prepare(ctx, testRepo(origin), 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	other := mustPrepare(t, worktrees, 10)
	sub, err := worktrees.CreateSubtask(ctx, done, "failed")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub.Dir, "uncommitted.txt"), []byte("retain until terminal"), 0600); err != nil {
		t.Fatal(err)
	}
	// Leaves that name no round the runner prepares must survive a terminal
	// cleanup of issue 1.
	registered := filepath.Dir(done.Dir)
	cache := filepath.Join(filepath.Dir(registered), "repo.git")
	head := gitT(t, other.Dir, "rev-parse", "HEAD")
	for _, leaf := range []string{"issue-1-r0", "issue-1-r1", "issue-1-rx", "issue-10-r2"} {
		gitT(t, registered, "--git-dir="+cache, "worktree", "add", "--detach", filepath.Join(registered, leaf), head)
	}
	for range 2 {
		if err := worktrees.Cleanup(ctx, testRepo(origin), 1); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{done.Dir, continued.Dir, sub.Dir} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("terminal worktree remains: %s err=%v", path, err)
		}
	}
	for _, leaf := range []string{"issue-1-r0", "issue-1-r1", "issue-1-rx", "issue-10-r2"} {
		if _, err := os.Stat(filepath.Join(registered, leaf)); err != nil {
			t.Fatalf("terminal cleanup removed %s: %v", leaf, err)
		}
	}
	if _, err := worktrees.Head(ctx, other); err != nil {
		t.Fatalf("another issue was affected: %v", err)
	}
	if got := gitT(t, other.Dir, "rev-parse", "refs/heads/"+done.Branch); got == "" {
		t.Fatal("cleaning a worktree removed its branch")
	}
}

func TestManagedTerminalCleanupRejectsRedirectedRepository(t *testing.T) {
	w := newManagedWorktrees(t)
	temp := filepath.Join(w.StateDir, "agent-tmp")
	other := filepath.Join(temp, "other__demo", "issue-2")
	if err := os.MkdirAll(other, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other__demo", filepath.Join(temp, "octo__demo")); err != nil {
		t.Fatal(err)
	}
	err := w.Cleanup(t.Context(), testRepo(""), 2)
	if err == nil || !strings.Contains(err.Error(), "reject symlink") {
		t.Fatalf("redirected repository was accepted: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("terminal cleanup entered redirected repository: %v", err)
	}
}

func TestManagedTerminalCleanupWhenGitCacheIsMissing(t *testing.T) {
	w := newManagedWorktrees(t)
	lead := mustPrepare(t, w, 2)
	other := mustPrepare(t, w, 20)
	review := prepareManagedReview(t, w, lead)
	cli := CLI{StateDir: w.StateDir}
	leadPaths, _, err := cli.prepareManagedPaths(t.Context(), lead.Dir)
	if err != nil {
		t.Fatal(err)
	}
	reviewPaths, _, err := cli.prepareManagedPaths(t.Context(), review.Dir)
	if err != nil {
		t.Fatal(err)
	}
	otherPaths, _, err := cli.prepareManagedPaths(t.Context(), other.Dir)
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(reviewPaths.tempDir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(w.Root, "octo__demo", "repo.git")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := w.Cleanup(t.Context(), testRepo(""), 2); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(filepath.Dir(leadPaths.tempDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("terminal issue temp remains: %v", err)
	}
	for _, dir := range []string{otherPaths.tempDir, leadPaths.goCache, outside} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("terminal cleanup affected %s: %v", dir, err)
		}
	}
}

func TestManagedTerminalCleanupUnlinksIssueSymlink(t *testing.T) {
	w := newManagedWorktrees(t)
	repo := filepath.Join(w.StateDir, "agent-tmp", "octo__demo")
	target := t.TempDir()
	link := filepath.Join(repo, "issue-2")
	if err := os.MkdirAll(repo, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := w.Cleanup(t.Context(), testRepo(""), 2); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("issue symlink remains: %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("cleanup removed issue symlink target: %v", err)
	}
}

func TestCleanupRetainsUnsavedLeadEdits(t *testing.T) {
	for _, edit := range []string{"tracked", "staged", "untracked"} {
		t.Run(edit, func(t *testing.T) {
			ctx := t.Context()
			origin := newOriginRepo(t)
			w := newWorktrees(t, origin)
			ws := mustPrepare(t, w, 1)
			sub, err := w.CreateSubtask(ctx, ws, "discard")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(sub.Dir, "worker.txt"), []byte("worker residue"), 0o600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(ws.Dir, "late.txt")
			if edit == "tracked" {
				path = filepath.Join(ws.Dir, gitT(t, ws.Dir, "ls-files"))
			}
			const content = "unsaved Lead edits"
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if edit == "staged" {
				gitT(t, ws.Dir, "add", "late.txt")
			}
			// Both maintenance and eager cancellation call this cleanup.
			err = w.Cleanup(ctx, testRepo(origin), 1)
			if err == nil || !strings.Contains(err.Error(), "modified or untracked files") {
				t.Fatalf("non-force Git diagnostic missing: %v", err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != content {
				t.Fatalf("lost unsaved %s edit: %q (%v)", edit, got, err)
			}
			if _, err := os.Stat(sub.Dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("cleanup retained disposable worker worktree: %v", err)
			}
		})
	}
}

// TestCleanupRecheckRunsUnderTheRepositoryCacheLock proves the terminal
// recheck the service passes is consulted while the cleanup holds the same
// per-repository lock Worktrees.Prepare takes: while the recheck runs, a
// second TryLock on the cache lock file is busy.
func TestCleanupRecheckRunsUnderTheRepositoryCacheLock(t *testing.T) {
	ctx := context.Background()
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	done := mustPrepare(t, w, 5)
	lockPath := filepath.Join(w.Root, "octo__demo", "cache.lock")
	cleaned, err := w.CleanupTerminal(ctx, testRepo(origin), 5, func(context.Context) (bool, error) {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := sysproc.TryLock(f); !errors.Is(err, sysproc.ErrLockBusy) {
			t.Errorf("the recheck ran without the repository cache lock held: err=%v", err)
		}
		return true, nil
	})
	if err != nil || !cleaned {
		t.Fatalf("CleanupTerminal = (%t, %v), want (true, nil)", cleaned, err)
	}
	if _, err := os.Stat(done.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("terminal worktree remains: %v", err)
	}
}

// TestCleanupTerminalSkipsWhenTheTaskLeftItsTerminalRevision proves a stale
// recheck removes nothing: the continued round's fresh worktree and the
// earlier round's leftover both survive, no branch is touched, and the step
// reports no failure.
func TestCleanupTerminalSkipsWhenTheTaskLeftItsTerminalRevision(t *testing.T) {
	ctx := context.Background()
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	round1 := mustPrepare(t, w, 5)
	round2, err := w.Prepare(ctx, testRepo(origin), 5, 2)
	if err != nil {
		t.Fatal(err)
	}
	cleaned, err := w.CleanupTerminal(ctx, testRepo(origin), 5, func(context.Context) (bool, error) {
		return false, nil
	})
	if err != nil || cleaned {
		t.Fatalf("stale cleanup = (%t, %v), want (false, nil)", cleaned, err)
	}
	for _, ws := range []Workspace{round1, round2} {
		if _, err := os.Stat(ws.Dir); err != nil {
			t.Fatalf("stale cleanup removed %s: %v", ws.Dir, err)
		}
		if got, err := w.Head(ctx, ws); err != nil || got == "" {
			t.Fatalf("stale cleanup broke %s: HEAD=%q err=%v", ws.Dir, got, err)
		}
	}
}

// TestCleanupTerminalRechecksAgainBeforeTheIssueTempRemoval proves the
// second recheck under the managed temp lock keeps the next round's live
// issue temp directory even when the locked Git removal already ran.
func TestCleanupTerminalRechecksAgainBeforeTheIssueTempRemoval(t *testing.T) {
	ctx := t.Context()
	w := newManagedWorktrees(t)
	round1 := mustPrepare(t, w, 11)
	cli := CLI{StateDir: w.StateDir}
	paths, _, err := cli.prepareManagedPaths(ctx, round1.Dir)
	if err != nil {
		t.Fatal(err)
	}
	issueTemp := filepath.Dir(paths.tempDir)
	calls := 0
	cleaned, err := w.CleanupTerminal(ctx, testRepo(""), 11, func(context.Context) (bool, error) {
		calls++
		return calls == 1, nil // the Git removal recheck passes, the temp recheck is stale
	})
	if err != nil || cleaned {
		t.Fatalf("stale temp cleanup = (%t, %v), want (false, nil)", cleaned, err)
	}
	if calls != 2 {
		t.Fatalf("recheck calls = %d, want exactly 2", calls)
	}
	if _, err := os.Stat(issueTemp); err != nil {
		t.Fatalf("stale cleanup removed the live issue temp %s: %v", issueTemp, err)
	}
	if _, err := os.Stat(round1.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the checked Git worktree survived the rechecked removal: %v", err)
	}
}
