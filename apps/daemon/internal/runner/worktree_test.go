package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// gitT runs a git command in dir for test setup; fails the test on error.
func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// newOriginRepo creates a local origin (working repo + bare mirror) and
// returns the bare path usable as a clone URL.
func newOriginRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	work := filepath.Join(dir, "seed")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, work, "init", "-b", "main")
	os.WriteFile(filepath.Join(work, "README.md"), []byte("seed\n"), 0o644)
	gitT(t, work, "add", "-A")
	gitT(t, work, "commit", "-m", "seed")
	bare := filepath.Join(dir, "origin.git")
	gitT(t, dir, "clone", "--bare", "--quiet", work, bare)
	return bare
}

func testRepo(_ string) config.Repo { return config.Repo{Repo: "octo/demo", BaseBranch: "main"} }

func newWorktrees(t *testing.T, origin string) *Worktrees {
	t.Helper()
	return &Worktrees{Root: t.TempDir(), resolveURL: func(config.Repo) string { return origin }}
}

func mustPrepare(t *testing.T, w *Worktrees, number int) Workspace {
	t.Helper()
	ws, err := w.Prepare(context.Background(), testRepo("unused"), number)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	return ws
}

func TestPrepareCommitPushHeadDiff(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()

	ws := mustPrepare(t, w, 1)
	if ws.Branch != "clickvibe/issue-1" {
		t.Fatalf("branch = %q", ws.Branch)
	}
	if !strings.HasSuffix(filepath.Clean(ws.Dir), filepath.Join("worktrees", "issue-1")) {
		t.Fatalf("dir = %q", ws.Dir)
	}
	head, err := w.Head(ctx, ws)
	if err != nil || head == "" {
		t.Fatalf("Head: %v %q", err, head)
	}

	if err := os.WriteFile(filepath.Join(ws.Dir, "fix.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha, err := w.Commit(ctx, ws)
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	diff, err := w.Diff(ctx, ws)
	if err != nil || !strings.Contains(diff, "fix.txt") {
		t.Fatalf("Diff: %v %q", err, diff)
	}
	again, err := w.Commit(ctx, ws)
	if err != nil || again != sha {
		t.Fatalf("Commit reuse: %v %q != %q", err, again, sha)
	}

	pushed, err := w.Push(ctx, testRepo("unused"), ws)
	if err != nil || pushed != sha {
		t.Fatalf("Push: %v %q != %q", err, pushed, sha)
	}
}

func TestCommitNoChanges(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	ws := mustPrepare(t, w, 2)
	if _, err := w.Commit(ctx, ws); !errors.Is(err, ErrNoChanges) {
		t.Fatalf("want ErrNoChanges, got %v", err)
	}
}

func TestSubtaskIntegrateRemove(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	target := mustPrepare(t, w, 3)
	sub, err := w.CreateSubtask(ctx, target, "fix")
	if err != nil {
		t.Fatalf("CreateSubtask: %v", err)
	}
	if sub.Branch != "" {
		t.Fatalf("subtask branch = %q, want empty", sub.Branch)
	}
	if err := os.WriteFile(filepath.Join(sub.Dir, "sub.txt"), []byte("sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	subSHA, err := w.Commit(ctx, sub)
	if err != nil {
		t.Fatalf("Commit(sub): %v", err)
	}

	if err := w.Integrate(ctx, target, sub); err != nil {
		t.Fatalf("Integrate: %v", err)
	}
	newHead, _ := w.Head(ctx, target)
	if newHead == target.BaseSHA {
		t.Fatal("target HEAD did not advance after integrate")
	}
	out := gitT(t, target.Dir, "show", "--stat", "--oneline", "HEAD")
	if !strings.Contains(out, "sub.txt") {
		t.Fatalf("integrated commit missing file: %s", out)
	}

	// No-op on second integrate.
	before, _ := w.Head(ctx, target)
	if err := w.Integrate(ctx, target, sub); err != nil {
		t.Fatalf("Integrate noop: %v", err)
	}
	after, _ := w.Head(ctx, target)
	if before != after {
		t.Fatal("second integrate changed HEAD")
	}

	_ = subSHA
	if err := w.RemoveSubtask(ctx, target, sub); err != nil {
		t.Fatalf("RemoveSubtask: %v", err)
	}
	if _, err := os.Stat(sub.Dir); !os.IsNotExist(err) {
		t.Fatalf("subtask dir still exists: %v", err)
	}
	// Target workspace must remain intact.
	if _, err := w.Head(ctx, target); err != nil {
		t.Fatalf("target after remove: %v", err)
	}
}

func TestPrepareRetainedBranchNotReset(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	ws := mustPrepare(t, w, 4)
	// Re-prepare a retained worktree without resetting its changes.
	if err := os.WriteFile(filepath.Join(ws.Dir, "keep.txt"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(ctx, ws); err != nil {
		t.Fatal(err)
	}
	ws2, err := w.Prepare(ctx, testRepo("unused"), 4)
	if err != nil {
		t.Fatalf("re-Prepare: %v", err)
	}
	head, _ := w.Head(ctx, ws2)
	if head == ws.BaseSHA {
		t.Fatal("retained worktree was reset")
	}
}

func TestPrepareCacheOriginMismatchFailsClosed(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	repo := testRepo("unused")

	if _, err := w.Prepare(ctx, repo, 5); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	// Tamper with origin URL inside the cache to simulate a collision.
	owner, name := repoOwner(repo), repoName(repo)
	cache := w.cacheDir(filepath.Clean(w.Root), owner, name)
	gitT(t, cache, "remote", "set-url", "origin", "https://github.com/evil/other.git")
	if _, err := w.Prepare(ctx, repo, 5); err == nil || !strings.Contains(err.Error(), "origin mismatch") {
		t.Fatalf("want origin mismatch error, got %v", err)
	}
}

func TestConcurrentPrepare(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		first  Workspace
		errs   []error
		repo   = testRepo("unused")
		number = 6
	)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ws, err := w.Prepare(context.Background(), repo, number)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			if first.Dir == "" {
				first = ws
			} else if ws.Dir != first.Dir || ws.Branch != first.Branch {
				errs = append(errs, fmt.Errorf("inconsistent workspace: %q vs %q", ws.Dir, first.Dir))
			}
		}()
	}
	wg.Wait()
	if len(errs) > 0 {
		t.Fatalf("concurrent Prepare errors: %v", errs)
	}
}

func TestPathTraversalRejected(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	bad := testRepoRepo("../../../etc")
	if _, err := w.Prepare(ctx, bad, 7); err == nil {
		t.Fatal("want traversal rejection")
	}
	badNum := testRepo("unused")
	if _, err := w.Prepare(ctx, badNum, -1); err == nil {
		t.Fatal("want negative number rejection")
	}
}

// testRepoRepo builds a config.Repo with a hostile owner for traversal tests.
func testRepoRepo(owner string) config.Repo {
	return config.Repo{Repo: owner + "/demo", BaseBranch: "main"}
}
