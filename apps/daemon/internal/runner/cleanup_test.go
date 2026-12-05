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
