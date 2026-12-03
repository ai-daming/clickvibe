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
	"time"
)

// originTip returns the current tip SHA of origin's base branch.
func originTip(t *testing.T, origin string) string {
	t.Helper()
	return gitT(t, origin, "rev-parse", "refs/heads/main")
}

// pushOriginCommitE appends a commit to origin's base branch via the seed
// work repo and returns the new tip SHA. It returns errors instead of using
// t.Fatal so it is safe to call from non-test goroutines.
func pushOriginCommitE(origin, file string) (string, error) {
	seed := filepath.Join(filepath.Dir(origin), "seed")
	if err := os.WriteFile(filepath.Join(seed, file), []byte(file+"\n"), 0o644); err != nil {
		return "", err
	}
	run := func(args ...string) error {
		cmd := exec.Command("git", args...)
		cmd.Dir = seed
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return nil
	}
	if err := run("add", "-A"); err != nil {
		return "", err
	}
	if err := run("commit", "-q", "-m", "advance "+file); err != nil {
		return "", err
	}
	if err := run("push", "-q", origin, "HEAD:refs/heads/main"); err != nil {
		return "", err
	}
	cmd := exec.Command("git", "rev-parse", "refs/heads/main")
	cmd.Dir = origin
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// forceOriginMain replaces origin's base branch with an unrelated history and
// returns the new tip SHA.
func forceOriginMain(t *testing.T, origin string) string {
	t.Helper()
	dir := t.TempDir()
	gitT(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "rebased.md"), []byte("rebased base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-q", "-m", "rebased base")
	gitT(t, dir, "push", "-q", "--force", origin, "HEAD:refs/heads/main")
	return originTip(t, origin)
}

func TestFetchBaseTracksLatestOrigin(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	repo := testRepo("unused")
	ws := mustPrepare(t, w, 11)

	first, err := w.FetchBase(ctx, repo, ws)
	if err != nil {
		t.Fatalf("FetchBase: %v", err)
	}
	if first != originTip(t, origin) {
		t.Fatalf("FetchBase = %s, want origin tip %s", first, originTip(t, origin))
	}

	pushed, err := pushOriginCommitE(origin, "late.txt")
	if err != nil {
		t.Fatalf("advance origin: %v", err)
	}
	second, err := w.FetchBase(ctx, repo, ws)
	if err != nil {
		t.Fatalf("FetchBase after advance: %v", err)
	}
	if second != pushed || second == first {
		t.Fatalf("FetchBase = %s, want latest fetched SHA %s", second, pushed)
	}
}

func TestFetchBaseSurvivesForcedOriginUpdate(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	repo := testRepo("unused")
	ws := mustPrepare(t, w, 12)

	rebased := forceOriginMain(t, origin)
	got, err := w.FetchBase(ctx, repo, ws)
	if err != nil {
		t.Fatalf("FetchBase after force push: %v", err)
	}
	if got != rebased {
		t.Fatalf("FetchBase = %s, want force-pushed tip %s", got, rebased)
	}
	// The stale task branch can no longer contain the new base.
	contains, err := w.ContainsBase(ctx, ws, got)
	if err != nil {
		t.Fatalf("ContainsBase: %v", err)
	}
	if contains {
		t.Fatal("stale workspace reported as containing the rebased base")
	}
}

func TestFetchBaseRejectsForeignAndInvalidWorkspaces(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	other := newWorktrees(t, origin) // separate managed root, same origin
	ctx := context.Background()
	repo := testRepo("unused")

	foreign := mustPrepare(t, other, 13)
	if _, err := w.FetchBase(ctx, repo, foreign); err == nil || !strings.Contains(err.Error(), "outside managed worktrees") {
		t.Fatalf("want ownership rejection, got %v", err)
	}
	if _, err := w.FetchBase(ctx, repo, Workspace{}); err == nil {
		t.Fatal("want empty workspace rejection")
	}
}

func TestFetchBaseFailsOnMissingBaseBranch(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	ws := mustPrepare(t, w, 14)
	missing := testRepo("unused")
	missing.BaseBranch = "ghost"
	if _, err := w.FetchBase(ctx, missing, ws); err == nil || !strings.Contains(err.Error(), "fetch base branch") {
		t.Fatalf("want fetch failure for missing branch, got %v", err)
	}
}

func TestContainsBaseDistinguishesAncestorMismatchFromFailure(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	ws := mustPrepare(t, w, 15)

	frozen := originTip(t, origin)
	ok, err := w.ContainsBase(ctx, ws, frozen)
	if err != nil || !ok {
		t.Fatalf("ContainsBase(fresh) = %v, %v; want true, nil", ok, err)
	}

	// merge-base --is-ancestor exit 1 must surface as (false, nil), not an error.
	latest, err := pushOriginCommitE(origin, "newer.txt")
	if err != nil {
		t.Fatalf("advance origin: %v", err)
	}
	fetched, err := w.FetchBase(ctx, testRepo("unused"), ws)
	if err != nil {
		t.Fatalf("FetchBase after advance: %v", err)
	}
	if fetched != latest {
		t.Fatalf("FetchBase = %s, want pushed tip %s", fetched, latest)
	}
	ok, err = w.ContainsBase(ctx, ws, fetched)
	if err != nil {
		t.Fatalf("ContainsBase returned an error for merge-base exit 1: %v", err)
	}
	if ok {
		t.Fatal("ContainsBase reported stale HEAD as containing the new base")
	}

	// Exact HEAD is its own ancestor.
	head, err := w.Head(ctx, ws)
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	ok, err = w.ContainsBase(ctx, ws, head)
	if err != nil || !ok {
		t.Fatalf("ContainsBase(HEAD) = %v, %v; want true, nil", ok, err)
	}

	// Mutable refs, short SHAs and unknown objects are rejected, not followed.
	for _, bad := range []string{"main", "refs/heads/main", "origin/main", frozen[:10], strings.Repeat("beef", 10), ""} {
		ok, err := w.ContainsBase(ctx, ws, bad)
		if err == nil {
			t.Fatalf("ContainsBase(%q) accepted a non-frozen base", bad)
		}
		if ok {
			t.Fatalf("ContainsBase(%q) = true alongside an error", bad)
		}
	}
}

func TestContainsBaseRejectsNonWorkspace(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	if _, err := w.ContainsBase(ctx, Workspace{}, "0000000000000000000000000000000000000000"); err == nil {
		t.Fatal("want empty workspace rejection")
	}
}

func TestFetchBaseConcurrentReturnsExactFetchedSHA(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	repo := testRepo("unused")
	ws := mustPrepare(t, w, 16)

	var (
		mu     sync.Mutex
		wg     sync.WaitGroup
		tips   = map[string]bool{originTip(t, origin): true}
		seen   = map[string]bool{}
		errs   []error
		pushCh = make(chan error, 1)
	)
	// Producer advances origin while consumers fetch, so a returned SHA that
	// was never an origin tip would prove fetch and resolution interleaved.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 4; i++ {
			sha, err := pushOriginCommitE(origin, fmt.Sprintf("race%d.txt", i))
			if err != nil {
				pushCh <- err
				return
			}
			mu.Lock()
			tips[sha] = true
			mu.Unlock()
			time.Sleep(time.Millisecond)
		}
		pushCh <- nil
	}()
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				sha, err := w.FetchBase(ctx, repo, ws)
				mu.Lock()
				if err != nil {
					errs = append(errs, err)
				} else {
					seen[sha] = true
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if err := <-pushCh; err != nil {
		t.Fatalf("advance origin: %v", err)
	}
	if len(errs) > 0 {
		t.Fatalf("concurrent FetchBase errors: %v", errs)
	}
	for sha := range seen {
		if !tips[sha] {
			t.Fatalf("FetchBase returned %s which was never an origin tip", sha)
		}
	}
	if len(seen) < 2 {
		t.Fatalf("concurrent fetches observed only %d distinct tips; interleaving never happened", len(seen))
	}
}

// pushOriginSideBranch commits a file on a side branch of origin and returns
// the side branch tip, which must differ from the base branch tip.
func pushOriginSideBranch(t *testing.T, origin, file string) string {
	t.Helper()
	seed := filepath.Join(filepath.Dir(origin), "seed")
	gitT(t, seed, "checkout", "-q", "-B", "side")
	if err := os.WriteFile(filepath.Join(seed, file), []byte(file+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, seed, "add", "-A")
	gitT(t, seed, "commit", "-q", "-m", "side "+file)
	gitT(t, seed, "push", "-q", origin, "side:refs/heads/side")
	gitT(t, seed, "checkout", "-q", "main")
	return gitT(t, origin, "rev-parse", "refs/heads/side")
}

// TestFetchBaseSnapshotIgnoresSharedTrackingRef proves the returned SHA comes
// from the bare cache's own FETCH_HEAD, not from the shared
// refs/remotes/origin/<base> tracking ref, and that a plain fetch from a
// linked worktree rewrites the shared tracking ref while leaving the cache's
// FETCH_HEAD snapshot untouched.
func TestFetchBaseSnapshotIgnoresSharedTrackingRef(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	repo := testRepo("unused")
	ws := mustPrepare(t, w, 17)

	fetched, err := w.FetchBase(ctx, repo, ws)
	if err != nil {
		t.Fatalf("FetchBase: %v", err)
	}
	if fetched != originTip(t, origin) {
		t.Fatalf("FetchBase = %s, want origin tip", fetched)
	}

	root, err := w.root()
	if err != nil {
		t.Fatal(err)
	}
	cache := w.cacheDir(root, "octo", "demo")
	if filepath.Clean(cache) == filepath.Clean(ws.Dir) || !strings.HasSuffix(cache, "repo.git") {
		t.Fatalf("unexpected cache path %s", cache)
	}

	// Linked worktrees keep their own FETCH_HEAD: rev-parse there must not
	// resolve the cache's fetch snapshot.
	link := filepath.Join(t.TempDir(), "linked-wt")
	gitT(t, cache, "worktree", "add", "--detach", link, fetched)
	if _, lerr := w.git(ctx, &repo, link, "rev-parse", "--verify", "--quiet", "FETCH_HEAD^{commit}"); lerr == nil {
		t.Fatal("linked worktree unexpectedly resolved the cache's FETCH_HEAD; it is not per-worktree")
	}

	// A plain fetch from the linked worktree rewrites the SHARED tracking ref
	// (no cache.lock involved) to a side-branch tip.
	side := pushOriginSideBranch(t, origin, "side.txt")
	if side == fetched {
		t.Fatal("side tip must differ from the base fetch snapshot")
	}
	gitT(t, link, "fetch", "--no-tags", origin, "+refs/heads/side:refs/remotes/origin/main")
	if got := gitT(t, cache, "rev-parse", "refs/remotes/origin/main"); got != side {
		t.Fatalf("shared tracking ref = %s, want foreign side tip %s", got, side)
	}

	// The snapshot resolution must still report this cache's own fetched tip,
	// deliberately disagreeing with the poisoned shared tracking state.
	rp := repo
	snap, err := w.resolveFetchSnapshot(ctx, &rp, cache)
	if err != nil {
		t.Fatalf("resolveFetchSnapshot: %v", err)
	}
	if snap != fetched {
		t.Fatalf("fetch snapshot = %s, want own fetched tip %s, not shared tracking %s", snap, fetched, side)
	}
}

// TestValidateWorkspaceRejectsWrongCommonDir puts a real Git worktree of a
// foreign repository at a valid managed pathname and requires FetchBase to
// reject it via the common-dir identity check.
func TestValidateWorkspaceRejectsWrongCommonDir(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	repo := testRepo("unused")
	ws := mustPrepare(t, w, 18)

	root, err := w.root()
	if err != nil {
		t.Fatal(err)
	}
	cache := w.cacheDir(root, "octo", "demo")
	managed := filepath.Join(worktreesDir(cache), "issue-99")
	foreign := filepath.Join(t.TempDir(), "foreign")
	gitT(t, filepath.Dir(origin), "clone", "--quiet", origin, foreign)
	gitT(t, foreign, "worktree", "add", "-b", "clickvibe/issue-99", managed, "HEAD")

	rogue := Workspace{Dir: managed, Branch: "clickvibe/issue-99"}
	if _, err := w.FetchBase(ctx, repo, rogue); err == nil || !strings.Contains(err.Error(), "does not belong to cache") {
		t.Fatalf("want common-dir rejection, got %v", err)
	}
	// The legitimate workspace must still pass after the rogue rejection.
	if ok, err := w.ContainsBase(ctx, ws, ws.BaseSHA); err != nil || !ok {
		t.Fatalf("ContainsBase(legitimate) = %v, %v; want true, nil", ok, err)
	}
}

// TestFetchBaseAndContainsBasePreserveCancelledContext requires cancellation
// to surface as context errors instead of generic invalid-SHA/branch wording.
func TestFetchBaseAndContainsBasePreserveCancelledContext(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ws := mustPrepare(t, w, 19)
	frozen := originTip(t, origin)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	defer cancel()
	if _, err := w.FetchBase(ctx, testRepo("unused"), ws); !errors.Is(err, context.Canceled) {
		t.Fatalf("FetchBase(cancelled) = %v, want context.Canceled", err)
	}
	ok, err := w.ContainsBase(ctx, ws, frozen)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ContainsBase(cancelled) = %v, want context.Canceled", err)
	}
	if ok {
		t.Fatal("ContainsBase(cancelled) reported true alongside an error")
	}
}
