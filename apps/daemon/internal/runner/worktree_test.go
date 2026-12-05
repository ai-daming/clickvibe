package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestWorktreeOperationEnvWithProxy(t *testing.T) {
	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	t.Setenv("http_proxy", "http://ambient.example")
	t.Setenv("NO_PROXY", ".ambient.example")
	t.Setenv("no_proxy", ".ambient.example")
	const proxyURL = "http://proxy.example:7890"
	proxy := config.Proxy{URL: proxyURL, NoProxy: []string{".corp.example"}}
	client := github.New(nil)
	client.Proxy = proxy
	w := Worktrees{Env: client.Environment, Proxy: proxy}
	repo := config.Repo{GHConfigDir: "/isolated/gh"}
	for _, tc := range []struct {
		name string
		repo *config.Repo
	}{{"repo", &repo}, {"no repo", nil}} {
		t.Run(tc.name, func(t *testing.T) {
			env := w.operationEnv(tc.repo)
			const bypass = "127.0.0.1,localhost,::1,.ambient.example,.corp.example"
			for _, entry := range []string{
				"HTTP_PROXY=" + proxyURL, "http_proxy=" + proxyURL, "NO_PROXY=" + bypass, "no_proxy=" + bypass,
				"GIT_TERMINAL_PROMPT=0",
			} {
				if !slices.Contains(env, entry) {
					t.Errorf("git environment missing %s", entry)
				}
			}
			if slices.Contains(env, "GH_CONFIG_DIR=/isolated/gh") != (tc.repo != nil) {
				t.Error("per-repo environment applied to the wrong Git invocation")
			}
			if slices.Contains(env, "GIT_TERMINAL_PROMPT=1") || slices.Contains(env, "http_proxy=http://ambient.example") {
				t.Error("git environment retained an overridden entry")
			}
		})
	}
}

func TestGitProxyFailureRedactsCredentials(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeScript(t, dir, "git", `#!/bin/sh
printf 'proxy %s\nconnection refused\n' "$HTTPS_PROXY" >&2
exit 1
`)
	w := Worktrees{Proxy: config.Proxy{URL: "socks5h://proxy-user:proxy-secret@proxy.example:1080"}}
	_, err := w.git(context.Background(), nil, dir, "fetch")
	if err == nil || !strings.Contains(err.Error(), "proxy.example:1080 connection refused") {
		t.Fatalf("missing Git proxy failure detail: %v", err)
	}
	if strings.Contains(err.Error(), "proxy-secret") || strings.Contains(err.Error(), "proxy-user") {
		t.Fatal("Git error exposed proxy credentials")
	}
}

func TestWorktreeSetupUsesProxyAndRedactsFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "daemon.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Setenv("NO_PROXY", ".ambient.example")
	t.Setenv("no_proxy", "")
	t.Setenv(config.ControlTokenEnv, "daemon-secret")
	const repoName = "testorg/project"
	now := time.Now()
	if _, err := db.GetOrStartCursor(ctx, repoName, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repoName, now, []store.Task{{
		IssueKey: repoName + "#1", Repo: repoName, IssueNumber: 1, Title: "Setup fixture", State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	task, claimed, err := db.Claim(ctx, 1, []string{repoName})
	if err != nil || !claimed {
		t.Fatalf("claim setup task: claimed=%v, err=%v", claimed, err)
	}
	proxy := config.Proxy{URL: "socks5h://proxy-user:proxy-secret@proxy.example:1080", NoProxy: []string{".corp.example"}}
	engine := Engine{Store: db, LogRoot: filepath.Join(dir, "logs"), Agent: &CLI{Proxy: proxy}}
	repo := config.Repo{Repo: repoName, WorktreeSetupCmd: `
if [ "${https_proxy##*@}" != "proxy.example:1080" ] || [ "$HTTPS_PROXY" != "$https_proxy" ] ||
   [ "$NO_PROXY" != "127.0.0.1,localhost,::1,.ambient.example,.corp.example" ] ||
   [ "${CLICKVIBE_DAEMON_TOKEN+x}" ]; then
  echo 'setup proxy environment did not match' >&2
  exit 2
fi
printf 'proxy %s connection refused\n' "$https_proxy" >&2
exit 1
`}
	if err := engine.setupWorktree(ctx, &task, repo, Workspace{Dir: dir}); err != nil {
		t.Fatal(err)
	}
	runs, err := db.Runs(ctx, task.ID, false)
	if err != nil || len(runs) != 1 || runs[0].Status != "failed" || task.State != store.NeedsInput {
		t.Fatalf("setup failure did not wait for input: runs=%d, state=%s, err=%v", len(runs), task.State, err)
	}
	log, err := os.ReadFile(runs[0].LogPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, detail := range []string{string(log), runs[0].Summary} {
		if strings.Contains(detail, "proxy-secret") || strings.Contains(detail, "proxy-user") {
			t.Fatal("setup failure exposed proxy credentials")
		}
		if !strings.Contains(detail, "proxy.example:1080 connection refused") {
			t.Fatalf("missing setup proxy failure detail from %q", detail)
		}
	}
}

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

func TestLeadWorkspaceClean(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	for _, tc := range []struct {
		num   int
		name  string
		edit  func(t *testing.T, ws Workspace)
		clean bool
	}{
		{201, "clean", func(*testing.T, Workspace) {}, true},
		{202, "untracked", func(t *testing.T, ws Workspace) {
			os.WriteFile(filepath.Join(ws.Dir, "stray.txt"), []byte("x\n"), 0o644)
		}, false},
		{203, "tracked-edit", func(t *testing.T, ws Workspace) {
			os.WriteFile(filepath.Join(ws.Dir, "README.md"), []byte("changed\n"), 0o644)
		}, false},
		{204, "staged", func(t *testing.T, ws Workspace) {
			os.WriteFile(filepath.Join(ws.Dir, "staged.txt"), []byte("x\n"), 0o644)
			gitT(t, ws.Dir, "add", "staged.txt")
		}, false},
		{205, "ignored-artifacts", func(t *testing.T, ws Workspace) {
			os.WriteFile(filepath.Join(ws.Dir, ".gitignore"), []byte("build/\n"), 0o644)
			gitT(t, ws.Dir, "add", ".gitignore")
			gitT(t, ws.Dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-m", "ignore")
			os.MkdirAll(filepath.Join(ws.Dir, "build"), 0o755)
			os.WriteFile(filepath.Join(ws.Dir, "build", "out.txt"), []byte("artifact\n"), 0o644)
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := mustPrepare(t, w, tc.num)
			tc.edit(t, ws)
			clean, err := w.LeadWorkspaceClean(ctx, ws)
			if err != nil {
				t.Fatalf("LeadWorkspaceClean: %v", err)
			}
			if clean != tc.clean {
				t.Fatalf("clean = %v, want %v", clean, tc.clean)
			}
		})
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

func TestManagedReviewCleanupKeepsConcurrentSiblings(t *testing.T) {
	w := newManagedWorktrees(t)
	lead := mustPrepare(t, w, 5)
	other := mustPrepare(t, w, 50)
	first := prepareManagedReview(t, w, lead)
	second := prepareManagedReview(t, w, lead)
	cli := CLI{StateDir: w.StateDir}
	prepare := func(ws Workspace) managedPaths {
		t.Helper()
		paths, _, err := cli.prepareManagedPaths(t.Context(), ws.Dir)
		if err != nil {
			t.Fatal(err)
		}
		return paths
	}
	leadPaths := prepare(lead)
	firstPaths := prepare(first)
	otherPaths := prepare(other)

	if err := os.Remove(firstPaths.tempDir); err != nil {
		t.Fatal(err)
	}
	// Cleanup must unlink the redirected review leaf without entering it.
	if err := os.Symlink(otherPaths.tempDir, firstPaths.tempDir); err != nil {
		t.Fatal(err)
	}
	if err := w.CleanupReview(t.Context(), other, first); err == nil {
		t.Fatal("cleanup accepted a review from a different issue")
	}
	done := make(chan error, 1)
	go func() { done <- w.CleanupReview(t.Context(), lead, first) }()
	secondPaths := prepare(second)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{first.Dir, firstPaths.tempDir} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("review path remains %s: %v", path, err)
		}
	}
	for _, path := range []string{second.Dir, secondPaths.tempDir, leadPaths.tempDir, otherPaths.tempDir} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("review cleanup affected %s: %v", path, err)
		}
	}
}

func TestManagedReviewCleanupRejectsRedirectedIssueAncestor(t *testing.T) {
	w := newManagedWorktrees(t)
	lead := mustPrepare(t, w, 6)
	review := prepareManagedReview(t, w, lead)
	repoTemp := filepath.Join(w.StateDir, "agent-tmp", "octo__demo")
	if err := os.MkdirAll(repoTemp, 0700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	target := filepath.Join(outside, filepath.Base(review.Dir))
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repoTemp, "issue-6")); err != nil {
		t.Fatal(err)
	}
	err := w.CleanupReview(t.Context(), lead, review)
	if err == nil || !strings.Contains(err.Error(), "reject symlink") {
		t.Fatalf("redirected issue ancestor: %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("review cleanup entered redirected issue: %v", err)
	}
}

// TestRemoveReviewManagedTempValidatesIdentity covers the scoped helper's
// refusals on real managed paths: a review leaf that passes the pathname
// shape check but violates the managed review identity, and a non-review
// checkout, must be refused exactly like CleanupReview before any managed
// state is touched. The removal scope, interrupted real Git removal,
// sibling/task survival and no-StateDir behavior are exercised at the
// committed recovery level.
func TestRemoveReviewManagedTempValidatesIdentity(t *testing.T) {
	w := newManagedWorktrees(t)
	lead := mustPrepare(t, w, 9)
	first := prepareManagedReview(t, w, lead)
	// A review leaf that passes the pathname shape check but violates the
	// managed review identity (no numeric suffix) must be refused.
	foreign := Workspace{Dir: filepath.Join(filepath.Dir(first.Dir), "issue-9-unmanaged")}
	err := w.removeReviewManagedTemp(t.Context(), lead, foreign)
	if err == nil || !strings.Contains(err.Error(), "invalid managed checkout identity") {
		t.Fatalf("accepted an unmanaged review checkout: %v", err)
	}
	if err := w.removeReviewManagedTemp(t.Context(), lead, lead); err == nil ||
		!strings.Contains(err.Error(), "non-review worktree") {
		t.Fatalf("accepted a non-review checkout: %v", err)
	}
}
