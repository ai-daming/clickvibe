package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
