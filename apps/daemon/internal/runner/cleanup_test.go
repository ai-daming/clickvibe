package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCleanupRemovesOnlyTheTerminalIssueWorktrees(t *testing.T) {
	ctx := context.Background()
	origin := newOriginRepo(t)
	worktrees := newWorktrees(t, origin)
	done := mustPrepare(t, worktrees, 1)
	other := mustPrepare(t, worktrees, 10)
	sub, err := worktrees.CreateSubtask(ctx, done, "failed")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub.Dir, "uncommitted.txt"), []byte("retain until terminal"), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := worktrees.Cleanup(ctx, testRepo(origin), 1); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{done.Dir, sub.Dir} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("terminal worktree remains: %s err=%v", path, err)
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
