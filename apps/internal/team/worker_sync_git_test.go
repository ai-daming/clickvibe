package team

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Focused failure-contract tests for the #691 cv_sync helpers in
// worker_sync.go, limited to the cases the rollback wave's tests do not
// already cover (no-op, baseline advance, dirty refusal and conflict
// abort live there). The end-to-end journey and tool exposure belong to
// their own waves.

func syncTestRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		"GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// syncTestWorkspace builds the trusted repository and a private worker
// clone detached at the named baseline, the way tm.worktree does in
// production, without starting any session.
func syncTestWorkspace(t *testing.T) (repo, wt, base string) {
	t.Helper()
	repo = initRepoIn(t, t.TempDir())
	base = headSHA(t, repo)
	wt = filepath.Join(t.TempDir(), "wt")
	syncTestRun(t, "", "clone", "--shared", "--no-checkout", "--", repo, wt)
	// Mirror preparePrivateRepo: the private clone keeps no remote.
	syncTestRun(t, wt, "remote", "remove", "origin")
	syncTestRun(t, wt, "checkout", "--detach", base)
	t.Cleanup(func() { _ = os.RemoveAll(wt) })
	return repo, wt, base
}

func syncTestWorktreeClean(t *testing.T, wt string) {
	t.Helper()
	if st := syncTestRun(t, wt, "status", "--porcelain"); st != "" {
		t.Fatalf("worktree not clean after sync failure:\n%s", st)
	}
	for _, f := range []string{"MERGE_HEAD", "MERGE_MSG", "MERGE_MODE"} {
		if _, err := syncTestRunE(t, wt, "rev-parse", "-q", "--verify", f); err == nil {
			t.Fatalf("residual merge state %s survived the rollback", f)
		}
	}
}

func syncTestRunE(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func TestSyncBaselineRefusesOverwritingLocalIgnoredFiles(t *testing.T) {
	t.Parallel()
	repo, wt, base := syncTestWorkspace(t)
	// A git-ignored scratch directory the worker keeps locally; the
	// incoming baseline tracks a file nested inside it, which a plain
	// merge would silently replace.
	os.WriteFile(filepath.Join(wt, ".gitignore"), []byte("out/\n"), 0o644)
	syncTestRun(t, wt, "add", ".gitignore")
	syncTestRun(t, wt, "-c", "user.name=w", "-c", "user.email=w@w", "commit", "-qm", "ignore out/")
	scratch := filepath.Join(wt, "out", "x")
	if err := os.MkdirAll(filepath.Dir(scratch), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(scratch, []byte("worker scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("out/\n"), 0o644)
	os.MkdirAll(filepath.Join(repo, "out"), 0o755)
	os.WriteFile(filepath.Join(repo, "out", "x"), []byte("baseline tracked\n"), 0o644)
	syncTestRun(t, repo, "add", ".gitignore")
	syncTestRun(t, repo, "add", "-f", "out/x")
	syncTestRun(t, repo, "commit", "-qm", "baseline tracks out/x")
	next := headSHA(t, repo)

	tm := &team{repo: repo, base: next}
	m := &member{wt: wt, start: base}
	_, err := tm.syncBaseline(t.Context(), m)
	if err == nil {
		t.Fatal("sync unexpectedly overwrote a local ignored file")
	}
	if !strings.Contains(err.Error(), "ignored files") || !strings.Contains(err.Error(), "out/x") {
		t.Fatalf("diagnostic does not name the ignored path: %v", err)
	}
	if body, rerr := os.ReadFile(scratch); rerr != nil || string(body) != "worker scratch\n" {
		t.Fatalf("worker's ignored file disturbed: %v %q", rerr, body)
	}
	if m.syncedBase != "" {
		t.Fatalf("failed sync advanced syncedBase to %s", m.syncedBase)
	}
}

// Nested ignored path with non-ASCII bytes: the worktree keeps a Chinese
// filename inside an ignored directory while the incoming baseline tracks
// exactly that nested path; sync must refuse by name and leave the bytes
// intact. (git merge --no-overwrite-ignore alone silently overwrites it on
// a divergent merge.)
func TestSyncBaselineRefusesNestedIgnoredChineseFile(t *testing.T) {
	t.Parallel()
	repo, wt, base := syncTestWorkspace(t)
	os.WriteFile(filepath.Join(wt, ".gitignore"), []byte("scratch/\n"), 0o644)
	syncTestRun(t, wt, "add", ".gitignore")
	syncTestRun(t, wt, "-c", "user.name=w", "-c", "user.email=w@w", "commit", "-qm", "ignore scratch/")
	nested := filepath.Join(wt, "scratch", "缓存")
	if err := os.MkdirAll(filepath.Dir(nested), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nested, []byte("worker cache\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("scratch/\n"), 0o644)
	os.MkdirAll(filepath.Join(repo, "scratch"), 0o755)
	os.WriteFile(filepath.Join(repo, "scratch", "缓存"), []byte("baseline cache\n"), 0o644)
	syncTestRun(t, repo, "add", ".gitignore")
	syncTestRun(t, repo, "add", "-f", "scratch/缓存")
	syncTestRun(t, repo, "commit", "-qm", "baseline tracks nested cache")
	next := headSHA(t, repo)

	tm := &team{repo: repo, base: next}
	m := &member{wt: wt, start: base}
	_, err := tm.syncBaseline(t.Context(), m)
	if err == nil {
		t.Fatal("sync unexpectedly overwrote a nested ignored file")
	}
	if !strings.Contains(err.Error(), "ignored files") || !strings.Contains(err.Error(), "缓存") {
		t.Fatalf("diagnostic does not name the ignored path: %v", err)
	}
	if body, rerr := os.ReadFile(nested); rerr != nil || string(body) != "worker cache\n" {
		t.Fatalf("worker's nested ignored file disturbed: %v %q", rerr, body)
	}
	if m.syncedBase != "" {
		t.Fatalf("failed sync advanced syncedBase to %s", m.syncedBase)
	}
}

func TestSyncBaselineRefusesPreExistingMergeState(t *testing.T) {
	t.Parallel()
	repo, wt, base := syncTestWorkspace(t)
	syncTestRun(t, repo, "commit", "--allow-empty", "-qm", "advanced baseline")
	next := headSHA(t, repo)
	// A merge state left behind by an earlier crashed operation belongs to
	// the worker: sync must refuse, not clobber or roll it back silently.
	gitDir := syncTestRun(t, wt, "rev-parse", "--git-dir")
	os.WriteFile(filepath.Join(wt, gitDir, "MERGE_HEAD"), []byte(next+"\n"), 0o644)

	tm := &team{repo: repo, base: next}
	m := &member{wt: wt, start: base}
	_, err := tm.syncBaseline(t.Context(), m)
	if err == nil {
		t.Fatal("sync unexpectedly proceeded over a pre-existing merge state")
	}
	if !strings.Contains(err.Error(), "still in progress") {
		t.Fatalf("diagnostic does not name the in-progress merge: %v", err)
	}
	if body, rerr := os.ReadFile(filepath.Join(wt, gitDir, "MERGE_HEAD")); rerr != nil || strings.TrimSpace(string(body)) != next {
		t.Fatalf("pre-existing merge state disturbed: %v %q", rerr, body)
	}
	if m.syncedBase != "" {
		t.Fatalf("failed sync advanced syncedBase to %s", m.syncedBase)
	}
}

func TestImportBaselineCommitsRepositsBaselineHistory(t *testing.T) {
	t.Parallel()
	repo, wt, base := syncTestWorkspace(t)
	syncTestRun(t, repo, "commit", "--allow-empty", "-qm", "advanced baseline")
	next := headSHA(t, repo)

	if err := importBaselineCommits(t.Context(), repo, wt, base, next); err != nil {
		t.Fatal(err)
	}
	if got := syncTestRun(t, wt, "rev-parse", next); got != next {
		t.Fatalf("imported baseline object missing in private clone: %s", got)
	}
	// The worker's clone still holds no remote: the import is one-way.
	if out, err := exec.Command("git", "-C", wt, "remote").Output(); err != nil || strings.TrimSpace(string(out)) != "" {
		t.Fatalf("private clone grew a remote after import: %q %v", out, err)
	}
}

func TestImportBaselineCommitsRejectsInvalidSHAs(t *testing.T) {
	t.Parallel()
	repo, wt, base := syncTestWorkspace(t)
	if err := importBaselineCommits(t.Context(), repo, wt, "not-a-sha", base); err == nil {
		t.Fatal("invalid from SHA unexpectedly accepted")
	}
	if err := importBaselineCommits(t.Context(), repo, wt, base, ""); err == nil {
		t.Fatal("empty into SHA unexpectedly accepted")
	}
}

// TestResolveMergeFailureRefusalKeepsGitCauseOnCancelledCaller covers the
// refusal branch of the failure handler with no merge in progress: the
// simulated merge error's original git cause must reach the worker even
// though the caller context is already cancelled.
func TestResolveMergeFailureRefusalKeepsGitCauseOnCancelledCaller(t *testing.T) {
	t.Parallel()
	_, m, _, _ := syncBaselineFixture(t)
	// No merge is in progress: the handler must refuse and never run a
	// reset --hard over arbitrary worktree state.
	os.WriteFile(filepath.Join(m.wt, "wip.txt"), []byte("worker work\n"), 0o644)
	cause := errors.New("git merge: fatal: untracked working tree files would be overwritten")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := resolveMergeFailure(ctx, m.wt, strings.Repeat("a", 40), cause)
	if err == nil {
		t.Fatal("resolveMergeFailure unexpectedly succeeded")
	}
	if msg := err.Error(); !strings.Contains(msg, cause.Error()) {
		t.Fatalf("refusal diagnostic lost git's original cause: %v", err)
	}
	if body, rerr := os.ReadFile(filepath.Join(m.wt, "wip.txt")); rerr != nil || string(body) != "worker work\n" {
		t.Fatalf("worker's uncommitted change disturbed by refusal handling: %v %q", rerr, body)
	}
}

// TestResolveMergeFailureClearsResidualMergeStateOnCancelledCaller covers
// the rollback branch: a simulated crashed merge (MERGE_HEAD set and an
// index moved past HEAD) is rolled back even with a cancelled caller, and
// the diagnostic names the conflict paths.
func TestResolveMergeFailureClearsResidualMergeStateOnCancelledCaller(t *testing.T) {
	t.Parallel()
	_, m, _, base := syncBaselineFixture(t)
	// Simulate the state a crashed merge can leave: MERGE_HEAD set and an
	// index moved past HEAD.
	gitDir := syncTestRun(t, m.wt, "rev-parse", "--git-dir")
	os.WriteFile(filepath.Join(m.wt, gitDir, "MERGE_HEAD"), []byte(base+"\n"), 0o644)
	os.WriteFile(filepath.Join(m.wt, gitDir, "MERGE_MSG"), []byte("merge\n"), 0o644)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := resolveMergeFailure(ctx, m.wt, base, errors.New("git merge: conflict simulated"))
	if err == nil {
		t.Fatal("resolveMergeFailure unexpectedly succeeded")
	}
	if msg := err.Error(); !strings.Contains(msg, "conflict simulated") {
		t.Fatalf("diagnostic lost the simulated merge cause: %v", err)
	}
	syncTestWorktreeClean(t, m.wt)
}
