package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestFinalizeActorWorktreeReportsActualChangesIgnoringLegacyTargetFiles(t *testing.T) {
	ctx := context.Background()
	worktrees, leadWS := initTestRepoForActorWorktree(t)
	sub, err := worktrees.CreateSubtask(ctx, leadWS, "w-legacy-scope")
	if err != nil {
		t.Fatalf("CreateSubtask: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sub.Dir, "stream.go"), []byte("package demo\n// actual\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub.Dir, "new.go"), []byte("package demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	actor := store.Actor{
		ID: "w-legacy-scope", Role: "worker", Label: "legacy",
		WorktreePath: sub.Dir, BaseSHA: sub.BaseSHA, TargetFiles: []string{"client.go"},
	}
	changed, err := worktrees.FinalizeActorWorktree(ctx, leadWS, actor, false)
	if err != nil {
		t.Fatalf("FinalizeActorWorktree err = %v", err)
	}
	if !slices.Equal(changed, []string{"new.go", "stream.go"}) {
		t.Fatalf("changed = %v, want [new.go stream.go]", changed)
	}
	if head := runGitCmd(t, sub.Dir, "rev-parse", "HEAD"); head != sub.BaseSHA {
		t.Fatalf("commit=false moved HEAD to %s, want %s", head, sub.BaseSHA)
	}
}
