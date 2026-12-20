package team

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Task refs remain useful to a member as a local baseline even though
// publication belongs to Team. A second Worker can use an imported
// predecessor as its base before that commit has a branch name.
func TestPrivateGitUnpublishedBase(t *testing.T) {
	t.Parallel()
	repo := initRepoIn(t, t.TempDir())
	base := headSHA(t, repo)
	tm := &team{repo: repo, dir: t.TempDir(), branch: "clickvibe/local-copy", base: base}
	defer tm.cleanup(context.Background())
	checkout := func(role, start string) string {
		t.Helper()
		wt, err := tm.worktree(t.Context(), start, role)
		if err != nil {
			t.Fatal(err)
		}
		return wt
	}
	lead := checkout("lead", base)
	for _, name := range []string{"main", tm.branch} {
		if head, err := revParse(t.Context(), lead, "refs/heads/"+name); err != nil || head != base {
			t.Fatalf("missing %s at %s: %q %v", name, base, head, err)
		}
	}
	first := checkout("one", base)
	if err := os.WriteFile(filepath.Join(first, "initial.txt"), []byte("worker one"), 0600); err != nil {
		t.Fatal(err)
	}
	commits, err := captureCommits(t.Context(), repo, first, base, "one")
	if err != nil || len(commits) != 1 {
		t.Fatalf("collect: %v %v", commits, err)
	}
	second := checkout("two", commits[0])
	if b, err := os.ReadFile(filepath.Join(second, "initial.txt")); err != nil || string(b) != "worker one" {
		t.Fatalf("second checkout %q, %v", b, err)
	}
	if b, err := exec.Command("git", "-C", lead, "update-ref", "refs/heads/"+tm.branch, commits[0]).CombinedOutput(); err != nil {
		t.Fatalf("private branch: %v %s", err, b)
	}
	if head, err := revParse(t.Context(), repo, "refs/heads/"+tm.branch); err != nil || head != base {
		t.Fatalf("source branch changed: %q %v", head, err)
	}
}
