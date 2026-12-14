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
	ws, err := w.Prepare(context.Background(), testRepo("unused"), number, 1)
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
	ws2, err := w.Prepare(ctx, testRepo("unused"), 4, 1)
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

	if _, err := w.Prepare(ctx, repo, 5, 1); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	// Tamper with origin URL inside the cache to simulate a collision.
	owner, name := repoOwner(repo), repoName(repo)
	cache := w.cacheDir(filepath.Clean(w.Root), owner, name)
	gitT(t, cache, "remote", "set-url", "origin", "https://github.com/evil/other.git")
	if _, err := w.Prepare(ctx, repo, 5, 1); err == nil || !strings.Contains(err.Error(), "origin mismatch") {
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
			ws, err := w.Prepare(context.Background(), repo, number, 1)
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

func TestOpenInspectionCache(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	cache, err := w.OpenInspectionCache(ctx, "octo/demo", origin)
	if err != nil {
		t.Fatalf("OpenInspectionCache: %v", err)
	}
	// Same path on a second call; remote mismatch is rejected.
	again, err := w.OpenInspectionCache(ctx, "Octo/Demo", origin)
	if err != nil || again != cache {
		t.Fatalf("second open: %q, %v", again, err)
	}
	if _, err := w.OpenInspectionCache(ctx, "octo/demo", "https://github.com/evil/other.git"); err == nil ||
		!strings.Contains(err.Error(), "origin mismatch") {
		t.Fatalf("want origin mismatch rejection, got %v", err)
	}
	// Malformed repo names and remotes are rejected without touching disk.
	for _, tc := range []struct{ repo, remote string }{
		{"octo", origin},
		{"octo/deep/name", origin},
		{"octo/../escape", origin},
		{"octo/demo", ""},
		{"octo/demo", "-evil"},
		{"octo/demo", " remote"},
	} {
		if _, err := w.OpenInspectionCache(ctx, tc.repo, tc.remote); err == nil {
			t.Fatalf("want rejection for %q %q", tc.repo, tc.remote)
		}
	}
	// A non-bare folder at the cache path is never trusted.
	root, err := w.root()
	if err != nil {
		t.Fatal(err)
	}
	// A tampered cache (HEAD present, matching origin, but core.bare=false)
	// is never trusted as a proof input.
	tampered := filepath.Join(root, "octo__nonbare")
	if err := os.MkdirAll(tampered, 0o700); err != nil {
		t.Fatal(err)
	}
	gitT(t, tampered, "clone", "--bare", "--quiet", origin, "repo.git")
	gitT(t, filepath.Join(tampered, "repo.git"), "config", "core.bare", "false")
	if _, err := w.OpenInspectionCache(ctx, "octo/nonbare", origin); err == nil ||
		!strings.Contains(err.Error(), "bare, non-shallow repository") {
		t.Fatalf("want non-bare rejection, got %v", err)
	}
}

func TestPathTraversalRejected(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	bad := testRepoRepo("../../../etc")
	if _, err := w.Prepare(ctx, bad, 7, 1); err == nil {
		t.Fatal("want traversal rejection")
	}
	badNum := testRepo("unused")
	if _, err := w.Prepare(ctx, badNum, -1, 1); err == nil {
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

// TestGitExitFailureTypedDiagnostic pins the shared capture contract for the
// Git adapter: a real push exit failure surfaces as a typed
// github.Diagnostic that keeps the Git-vs-gh attribution, the single-shot
// invocation identity, a bounded redacted local Error text, and the intact
// pre-redaction stderr handed off only through the complete capture; the
// idempotent fetch keeps the read-mode identity on its typed failure.
func TestGitExitFailureTypedDiagnostic(t *testing.T) {
	origin := newOriginRepo(t)
	ctx := context.Background()
	w := newWorktrees(t, origin)
	w.Proxy = config.Proxy{URL: "socks5h://proxy-user:proxy-secret@proxy.example:1080"}
	ws := mustPrepare(t, w, 31)
	head, err := w.Head(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	state := installCountedGitShim(t)
	t.Setenv("CV_SHIM_PUSH_FAILS", "999")
	const stderr = "fatal: unable to access 'https://github.com/octo/demo.git/': Could not resolve host: github.com\n" +
		"* Could not resolve proxy using socks5h://proxy-user:proxy-secret@proxy.example:1080\n"
	writeShimMessage(t, state, 0, strings.TrimSuffix(stderr, "\n"))

	err = w.PushSHA(ctx, testRepo("unused"), ws, head)
	var d github.Diagnostic
	if err == nil || !errors.As(err, &d) {
		t.Fatalf("push failure is not a typed Diagnostic: %v", err)
	}
	if got := d.PersistLabel(); got != "git push attempt=1 exit=128 stderr=complete" {
		t.Errorf("git attribution label = %q", got)
	}
	if d.Mode() != github.ModeSingle || d.Attempt() != 1 {
		t.Errorf("push identity = %s/%d, want single-shot/1", d.Mode(), d.Attempt())
	}
	if code, exited := d.ExitCode(); !exited || code != 128 {
		t.Errorf("exit = (%d, %v), want (128, true)", code, exited)
	}
	if d.Cancelled() != nil {
		t.Error("exit failure must not carry a cancellation")
	}
	if got := d.StderrState(); got != github.SourceComplete {
		t.Errorf("capture state = %q, want %q", got, github.SourceComplete)
	}
	source, complete := d.Stderr()
	if !complete || source != stderr {
		t.Errorf("intact source = %q (complete=%v), want the exact pre-redaction capture", source, complete)
	}
	msg := err.Error()
	for _, want := range []string{"git push", "exit 128", "Could not resolve host: github.com"} {
		if !strings.Contains(msg, want) {
			t.Errorf("local error lost %q: %q", want, msg)
		}
	}
	for _, leaked := range []string{"proxy-secret", "proxy-user"} {
		if strings.Contains(msg, leaked) {
			t.Errorf("local error exposed %q: %q", leaked, msg)
		}
	}
	for verb, rendered := range map[string]string{
		"%v": fmt.Sprintf("%v", err), "%+v": fmt.Sprintf("%+v", err), "%q": fmt.Sprintf("%q", err),
	} {
		if strings.Contains(rendered, "proxy-secret") {
			t.Errorf("%s formatting leaked the intact source: %q", verb, rendered)
		}
	}
	if n := shimAttempts(t, state, "push"); n != 1 {
		t.Errorf("push attempts = %d, want exactly one (writes never retry)", n)
	}
	// Owning representations of the intact capture cannot leak it through
	// recursive formatting: gitResult carries the capture on an exported
	// field (unexported fields skip Formatters) and the error formats via a
	// value receiver even when dereferenced.
	var sink github.StderrCapture
	sink.ReadFrom(strings.NewReader("proxy-user:proxy-secret@example.internal\n"))
	res := gitResult{detail: "git push: exit 128: redacted", code: 128, Capture: sink.Capture(false)}
	for verb, rendered := range map[string]string{
		"gitResult %#v": fmt.Sprintf("%#v", res),
		"error %#v":     fmt.Sprintf("%#v", *err.(*gitExitError)),
		"capture %#v":   fmt.Sprintf("%#v", sink.Capture(false)),
	} {
		if strings.Contains(rendered, "proxy-secret") {
			t.Errorf("%s leaked the intact source: %q", verb, rendered)
		}
	}

	// The idempotent base fetch keeps the read-mode identity: a permanent
	// diagnostic fails on the first attempt without replaying, and the typed
	// failure still attributes itself to Git.
	w2 := newWorktrees(t, origin)
	useRetryDelays(w2, time.Millisecond, time.Millisecond)
	ws2 := mustPrepare(t, w2, 32)
	t.Setenv("CV_SHIM_FETCH_FAILS", "999")
	writeShimMessage(t, state, 0,
		"fatal: unable to access 'https://github.com/octo/demo.git/': Authentication failed for 'https://github.com/octo/demo.git/'")
	fetchesBefore := shimAttempts(t, state, "fetch")
	_, err = w2.FetchBase(ctx, testRepo("unused"), ws2)
	if err == nil || !errors.As(err, &d) {
		t.Fatalf("fetch failure is not a typed Diagnostic: %v", err)
	}
	if d.Mode() != github.ModeRead || d.Attempt() != 1 {
		t.Errorf("fetch identity = %s/%d, want read/1", d.Mode(), d.Attempt())
	}
	if got := d.PersistLabel(); got != "git fetch attempt=1 exit=128 stderr=complete" {
		t.Errorf("fetch attribution label = %q", got)
	}
	if n := shimAttempts(t, state, "fetch") - fetchesBefore; n != 1 {
		t.Errorf("fetch attempts = %d, want exactly one (permanent failures never retry)", n)
	}
}

func TestGitStagedDiffSignalWithholdsUnfinishedStderr(t *testing.T) {
	w := newWorktrees(t, newOriginRepo(t))
	ws := mustPrepare(t, w, 33)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("CV_TEST_REAL_GIT", realGit)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeScript(t, dir, "git", `#!/bin/sh
if [ "$7" = diff ]; then
    printf 'staged diff interrupted mid-record' >&2
    kill -TERM "$$"
fi
exec "$CV_TEST_REAL_GIT" "$@"
`)
	_, err = w.Commit(t.Context(), ws)
	var diagnostic github.Diagnostic
	if !errors.As(err, &diagnostic) || !strings.Contains(err.Error(), "staged diff interrupted") {
		t.Fatalf("interrupted diff lost its local error: %v", err)
	}
	if source, complete := diagnostic.Stderr(); complete || source != "" || diagnostic.StderrState() != github.SourceTruncated {
		t.Fatalf("interrupted diff handed off partial stderr: state=%s source=%q", diagnostic.StderrState(), source)
	}
}

// A partial delivery never publishes a commit whose message would close the
// source Issue, so the candidate's commits are read over the workspace base:
// oldest first, only for this very Issue, and without the base itself.
func TestLeadClosingCommits(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	ws := mustPrepare(t, w, 211)
	var shas []string
	for i, message := range []string{
		"feat: a plain commit",
		"fix: another issue, closes #2",
		"fix: this issue, Fixes #1\n\nResolves #1 again in the body",
		"docs: refer to it as Refs #1",
		"chore: tidy up\n\nResolves #1 in the body only",
	} {
		file := fmt.Sprintf("file%d.txt", i)
		if err := os.WriteFile(filepath.Join(ws.Dir, file), []byte(message+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitT(t, ws.Dir, "add", file)
		gitT(t, ws.Dir, "commit", "-m", message)
		shas = append(shas, gitT(t, ws.Dir, "log", "-1", "--format=%h"))
	}
	closing, err := w.LeadClosingCommits(ctx, ws, ws.BaseSHA, 1)
	if err != nil || len(closing) != 2 || closing[0] != shas[2] || closing[1] != shas[4] {
		t.Fatalf("commits closing #1 = %v, want exactly %s and %s (%v)", closing, shas[2], shas[4], err)
	}
	// Only the source Issue counts: the same history closes nothing else.
	if closing, err = w.LeadClosingCommits(ctx, ws, ws.BaseSHA, 2); err != nil || len(closing) != 1 || closing[0] != shas[1] {
		t.Fatalf("commits closing #2 = %v, want exactly %s (%v)", closing, shas[1], err)
	}
	if closing, err = w.LeadClosingCommits(ctx, ws, ws.BaseSHA, 3); err != nil || len(closing) != 0 {
		t.Fatalf("commits closing #3 = %v, want none (%v)", closing, err)
	}
	// Several closing commits are listed oldest first.
	gitT(t, ws.Dir, "commit", "--allow-empty", "-m", "chore: closed #1 for real")
	if closing, err = w.LeadClosingCommits(ctx, ws, ws.BaseSHA, 1); err != nil || len(closing) != 3 ||
		closing[0] != shas[2] || closing[1] != shas[4] || closing[2] != gitT(t, ws.Dir, "log", "-1", "--format=%h") {
		t.Fatalf("commits closing #1 = %v, want the third, the fifth and the last (%v)", closing, err)
	}
	// The range starts above the base: a base commit is not part of the
	// candidate, whatever its message says.
	if closing, err = w.LeadClosingCommits(ctx, ws, shas[4], 1); err != nil || len(closing) != 1 || closing[0] == shas[4] {
		t.Fatalf("commits over the fifth commit = %v, want only the last (%v)", closing, err)
	}
	if _, err = w.LeadClosingCommits(ctx, ws, "", 1); err == nil {
		t.Fatal("a candidate without its base commit was read")
	}
	if _, err = w.LeadClosingCommits(ctx, ws, strings.Repeat("0", 40), 1); err == nil {
		t.Fatal("an unknown base commit was accepted")
	}
	if _, err = w.LeadClosingCommits(ctx, Workspace{Dir: filepath.Join(ws.Dir, "missing"), BaseSHA: ws.BaseSHA}, ws.BaseSHA, 1); err == nil {
		t.Fatal("a missing workspace was read")
	}
}

// TestTaskDeliveryRoundFollowsTheHistory pins the round a task runs in: the
// finished partial rounds plus one, so a continued task names its branches,
// worktrees and scratch directories after its own round.
func TestTaskDeliveryRoundFollowsTheHistory(t *testing.T) {
	if got := taskDeliveryRound(nil); got != 1 {
		t.Fatalf("taskDeliveryRound(nil) = %d, want 1", got)
	}
	first := &store.Task{ID: "t"}
	if got := taskDeliveryRound(first); got != 1 {
		t.Fatalf("a task without history is in round %d, want 1", got)
	}
	continued := &store.Task{ID: "t", DeliveryHistory: []store.TaskDeliveryRound{{Round: 1}, {Round: 2}}}
	if got := taskDeliveryRound(continued); got != 3 {
		t.Fatalf("a task with two finished rounds is in round %d, want 3", got)
	}
	if got := taskBranchName(7, taskDeliveryRound(continued)); got != "clickvibe/issue-7-r3" {
		t.Fatalf("the continued task's branch = %q, want %q", got, "clickvibe/issue-7-r3")
	}
}

// TestTaskRoundNames pins the per-round task names: round 1 stays
// byte-identical to the historical names, a later round suffixes the round,
// and only real continued-round leaves parse back to their issue.
func TestTaskRoundNames(t *testing.T) {
	for _, tc := range []struct {
		number, round int
		branch, leaf  string
	}{
		{7, 1, "clickvibe/issue-7", "issue-7"},
		{7, 2, "clickvibe/issue-7-r2", "issue-7-r2"},
		{70, 10, "clickvibe/issue-70-r10", "issue-70-r10"},
	} {
		if got := taskBranchName(tc.number, tc.round); got != tc.branch {
			t.Errorf("taskBranchName(%d, %d) = %q, want %q", tc.number, tc.round, got, tc.branch)
		}
		if got := taskWorktreeLeaf(tc.number, tc.round); got != tc.leaf {
			t.Errorf("taskWorktreeLeaf(%d, %d) = %q, want %q", tc.number, tc.round, got, tc.leaf)
		}
		number, round, ok := parseTaskWorktreeLeaf(tc.leaf)
		if !ok || number != tc.number || round != tc.round {
			t.Errorf("parseTaskWorktreeLeaf(%q) = (%d, %d, %v), want (%d, %d, true)", tc.leaf, number, round, ok, tc.number, tc.round)
		}
	}
	for _, leaf := range []string{
		"issue-7-r1", "issue-7-r0", "issue-7-r01", "issue-7-rx", "issue-7-r2-x",
		"issue-7-r2-sub-w", "issue-0", "issue-007", "issue-", "issue-99999999999999999999999",
	} {
		if _, _, ok := parseTaskWorktreeLeaf(leaf); ok {
			t.Errorf("parseTaskWorktreeLeaf(%q) unexpectedly parsed", leaf)
		}
	}
	for branch, want := range map[string]string{
		"clickvibe/issue-7":    "7",
		"clickvibe/issue-7-r2": "7",
		"clickvibe/issue-70":   "70",
	} {
		if got := issueNumber(branch); got != want {
			t.Errorf("issueNumber(%q) = %q, want %q", branch, got, want)
		}
	}
}

// TestPrepareContinuedRoundStartsAFreshWorktree proves a continued round
// owns its own branch and leaf, is created from the fetched base tip, and
// leaves the merged round's retained worktree and branch untouched, with
// sub-worktrees still keyed by the issue number.
func TestPrepareContinuedRoundStartsAFreshWorktree(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()

	round1 := mustPrepare(t, w, 7)
	if round1.Branch != "clickvibe/issue-7" || !strings.HasSuffix(filepath.Clean(round1.Dir), filepath.Join("worktrees", "issue-7")) {
		t.Fatalf("round 1 workspace = %+v", round1)
	}
	// The partial delivery lands, and origin's base advances past the round.
	if err := os.WriteFile(filepath.Join(round1.Dir, "partial.txt"), []byte("partial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	head, err := w.Commit(ctx, round1)
	if err != nil {
		t.Fatal(err)
	}
	if pushed, err := w.Push(ctx, testRepo("unused"), round1); err != nil || pushed != head {
		t.Fatalf("Push round 1 = %s (%v), want %s", pushed, err, head)
	}
	gitT(t, round1.Dir, "push", origin, "HEAD:refs/heads/main")

	round2, err := w.Prepare(ctx, testRepo("unused"), 7, 2)
	if err != nil {
		t.Fatalf("Prepare round 2: %v", err)
	}
	if round2.Branch != "clickvibe/issue-7-r2" || !strings.HasSuffix(filepath.Clean(round2.Dir), filepath.Join("worktrees", "issue-7-r2")) {
		t.Fatalf("round 2 workspace = %+v", round2)
	}
	if got := gitT(t, round2.Dir, "rev-parse", "HEAD"); got != head {
		t.Fatalf("round 2 HEAD = %s, want the fetched base tip %s", got, head)
	}
	if round2.BaseSHA != head {
		t.Fatalf("round 2 base = %s, want %s", round2.BaseSHA, head)
	}
	// The merged round's worktree and branch are neither reused nor reset.
	if got, err := w.Head(ctx, round1); err != nil || got != head {
		t.Fatalf("round 1 worktree HEAD = %s (%v), want %s", got, err, head)
	}
	if got := gitT(t, round1.Dir, "rev-parse", "--abbrev-ref", "HEAD"); got != "clickvibe/issue-7" {
		t.Fatalf("round 1 branch = %q", got)
	}
	if got := gitT(t, origin, "rev-parse", "refs/heads/clickvibe/issue-7"); got != head {
		t.Fatalf("round 1 branch on origin = %s, want %s", got, head)
	}
	// Sub-worktrees stay keyed by the issue number across rounds.
	sub, err := w.CreateSubtask(ctx, round2, "w-round")
	if err != nil {
		t.Fatal(err)
	}
	if base := filepath.Base(sub.Dir); base != "7-sub-w-round" {
		t.Fatalf("round 2 sub-worktree leaf = %q, want issue-keyed 7-sub-w-round", base)
	}
	// A delivery round below one is refused.
	if _, err := w.Prepare(ctx, testRepo("unused"), 7, 0); err == nil {
		t.Fatal("Prepare accepted a delivery round below one")
	}
}
