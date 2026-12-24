package team

// #691 tests for team.syncBaseline driven directly against realistic
// private clones (tm.worktree, no origin, detached HEAD at m.start) whose
// integration baseline t.base has advanced via a Lead-side commit in the
// trusted project repository. The scenarios mirror the failure contract in
// worker_sync.go: dirty preservation, merge conflicts aborted cleanly,
// idempotent no-op leaving HEAD and index untouched, and a successful
// recovery re-run after a clean abort.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// parallelSyncTest runs a test in parallel unless a denied nested macOS
// sandbox requires the package-global sandbox stand-in, in which case the
// test stays serial. Callers build their own isolated fixture afterwards.
func parallelSyncTest(t *testing.T) {
	t.Helper()
	if !useSandboxStandinIfNestedDenied(t) {
		t.Parallel()
	}
}

// syncBaselineFixture builds a project repository, a realistic private
// worker clone at base, and a team whose baseline is still base. The
// returned member mirrors an in-flight worker: wt, start and syncedBase
// all pinned to base.
func syncBaselineFixture(t *testing.T) (*team, *member, string, string) {
	t.Helper()
	parallelSyncTest(t)
	repo := initRepoIn(t, t.TempDir())
	base := headSHA(t, repo)
	privateGitTestRun(t, repo, "config", "--local", "user.name", "Project User")
	privateGitTestRun(t, repo, "config", "--local", "user.email", "project@example.org")
	privateGitTestRun(t, repo, "branch", "clickvibe/task", base)

	tm := &team{repo: repo, dir: t.TempDir(), branch: "clickvibe/task", base: base, oldRef: base}
	wt, err := tm.worktree(t.Context(), base, "w")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tm.cleanup(context.Background()) })

	if out, err := runCmd(t.Context(), []string{"git", "-C", wt, "remote"}, wt, ""); err != nil || strings.TrimSpace(out) != "" {
		t.Fatalf("private clone must never hold a remote, got %q: %v", out, err)
	}
	// Mirror a real in-flight worker: worker role, running session, and
	// its effective baseline pinned to the start SHA it was cloned from.
	m := &member{id: "w", role: "worker", running: true, wt: wt, start: base, syncedBase: base}
	tm.members = map[string]*member{m.id: m}
	return tm, m, repo, base
}

// advanceBaseline commits a Lead-side integration commit in the trusted
// repository and moves tm.base to it, mirroring cv_integrate.
func advanceBaseline(t *testing.T, tm *team, repo, file, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	privateGitTestRun(t, repo, "add", file)
	privateGitTestRun(t, repo, "-c", "commit.gpgsign=false", "commit", "-qm", "integrate "+file)
	head := headSHA(t, repo)
	tm.base = head
	return head
}

func syncWorktreeHEAD(t *testing.T, wt string) string {
	t.Helper()
	head, err := revParse(t.Context(), wt, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return head
}

func syncWorktreeStatus(t *testing.T, wt string) string {
	t.Helper()
	return privateGitTestRun(t, wt, "status", "--porcelain")
}

// privateGitTestRunErr runs git unsandboxed like privateGitTestRun but
// returns the combined output and error, for calls expected to fail.
func privateGitTestRunErr(t *testing.T, dir string, args ...string) error {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	_, err := cmd.CombinedOutput()
	return err
}

// assertNoMergeState verifies a failed sync left no half-finished merge
// behind: no MERGE_HEAD/MERGE_MSG and a clean (or worker-owned-dirty)
// status.
func assertNoMergeState(t *testing.T, wt string) {
	t.Helper()
	for _, name := range []string{"MERGE_HEAD", "MERGE_MSG"} {
		if _, err := os.Stat(filepath.Join(wt, ".git", name)); err == nil {
			t.Fatalf("failed sync left residual merge state: %s", name)
		}
	}
}

func TestSyncBaselineMergesAdvancedBaseline(t *testing.T) {
	tm, m, repo, _ := syncBaselineFixture(t)

	// Lead integrates a new file into the baseline after the clone exists,
	// so the object genuinely needs the one-way import.
	integrated := advanceBaseline(t, tm, repo, "from_lead.txt", "from lead\n")

	// The worker also committed a divergent step after cloning, so the
	// sync must produce a genuine two-parent merge rather than a
	// fast-forward.
	privateGitTestRun(t, m.wt, "commit", "--allow-empty", "-qm", "worker step")
	workerHead := syncWorktreeHEAD(t, m.wt)

	// Snapshot the trusted repository refs so the sync can be shown to
	// leave them byte-identical, whatever they are called.
	trustedRefs := privateGitTestRefs(t, repo)

	got, err := tm.syncBaseline(t.Context(), m)
	if err != nil {
		t.Fatalf("syncBaseline: %v", err)
	}
	if !strings.Contains(got, integrated) {
		t.Fatalf("syncBaseline status %q does not name new baseline %s", got, integrated)
	}
	if m.syncedBase != integrated {
		t.Fatalf("member.syncedBase = %q, want %s", m.syncedBase, integrated)
	}
	// The integrated file is immediately readable in the private worktree
	// and the worker history is preserved as the first parent.
	if data, err := os.ReadFile(filepath.Join(m.wt, "from_lead.txt")); err != nil || string(data) != "from lead\n" {
		t.Fatalf("integrated file missing after sync: %q %v", data, err)
	}
	head := syncWorktreeHEAD(t, m.wt)
	if head == workerHead || head == integrated {
		t.Fatalf("worktree HEAD %q must be a fresh merge of %s and %s", head, workerHead, integrated)
	}
	parents := strings.Split(privateGitTestRun(t, m.wt, "rev-list", "--parents", "-n", "1", "HEAD"), " ")
	if len(parents) != 3 || parents[1] != workerHead || parents[2] != integrated {
		t.Fatalf("merge parents = %v, want [%s %s]", parents, workerHead, integrated)
	}
	if status := syncWorktreeStatus(t, m.wt); status != "" {
		t.Fatalf("clean sync left dirty status:\n%s", status)
	}
	assertNoMergeState(t, m.wt)
	// One-way flow: the trusted repository refs are exactly as they were
	// before the sync, no new worker refs and no moved branches.
	if refs := privateGitTestRefs(t, repo); refs != trustedRefs {
		t.Fatalf("sync moved trusted refs:\nbefore:\n%s\nafter:\n%s", trustedRefs, refs)
	}
}

func TestSyncBaselineIdempotentKeepsHEADAndIndex(t *testing.T) {
	tm, m, _, _ := syncBaselineFixture(t)

	// A local commit so HEAD differs from the baseline; the no-op must not
	// touch it nor the index.
	privateGitTestRun(t, m.wt, "commit", "--allow-empty", "-qm", "worker step")
	head := syncWorktreeHEAD(t, m.wt)
	tree := privateGitTestRun(t, m.wt, "write-tree")

	got, err := tm.syncBaseline(t.Context(), m)
	if err != nil {
		t.Fatalf("syncBaseline on unchanged baseline: %v", err)
	}
	if !strings.Contains(got, tm.base) || !strings.Contains(strings.ToLower(got), "up to date") {
		t.Fatalf("idempotent sync status %q must name baseline %s and say up to date", got, tm.base)
	}
	if now := syncWorktreeHEAD(t, m.wt); now != head {
		t.Fatalf("idempotent sync moved HEAD %s -> %s", head, now)
	}
	if now := privateGitTestRun(t, m.wt, "write-tree"); now != tree {
		t.Fatalf("idempotent sync rewrote index %s -> %s", tree, now)
	}
	if status := syncWorktreeStatus(t, m.wt); status != "" {
		t.Fatalf("idempotent sync dirtied the tree:\n%s", status)
	}
}

func TestSyncBaselineDirtyWorktreeAbortsAndPreservesChanges(t *testing.T) {
	tm, m, repo, _ := syncBaselineFixture(t)

	// Worker edits a file but does not commit, then the baseline advances.
	dirty := filepath.Join(m.wt, "base.txt")
	if err := os.WriteFile(dirty, []byte("worker uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := syncWorktreeStatus(t, m.wt)
	advanceBaseline(t, tm, repo, "from_lead.txt", "from lead\n")

	if _, err := tm.syncBaseline(t.Context(), m); err == nil {
		t.Fatal("syncBaseline succeeded despite a dirty worktree")
	} else if msg := err.Error(); !strings.Contains(msg, "base.txt") && !strings.Contains(msg, "dirty") {
		t.Fatalf("dirty-worktree diagnostic names neither the path nor the cause: %v", err)
	}

	// The uncommitted change survives byte for byte (the exact dirty status
	// is preserved; TrimSpace only drops porcelain's leading status column
	// space) and no merge state is left behind; the worker keeps its
	// pre-sync HEAD.
	if data, err := os.ReadFile(dirty); err != nil || string(data) != "worker uncommitted\n" {
		t.Fatalf("dirty change lost after aborted sync: %q %v", data, err)
	}
	if status := syncWorktreeStatus(t, m.wt); strings.TrimSpace(status) != strings.TrimSpace(before) {
		t.Fatalf("status after aborted sync:\nbefore: %q\nafter:  %q", before, status)
	}
	assertNoMergeState(t, m.wt)
	if now := syncWorktreeHEAD(t, m.wt); now != m.start {
		t.Fatalf("aborted sync moved HEAD %s -> %s", m.start, now)
	}

	// Successful recovery: once the worker commits its change, the same
	// call merges the advanced baseline cleanly.
	privateGitTestRun(t, m.wt, "add", "base.txt")
	privateGitTestRun(t, m.wt, "-c", "commit.gpgsign=false", "commit", "-qm", "worker base edit")
	got, err := tm.syncBaseline(t.Context(), m)
	if err != nil {
		t.Fatalf("recovery syncBaseline: %v", err)
	}
	if !strings.Contains(got, tm.base) || m.syncedBase != tm.base {
		t.Fatalf("recovery sync status %q syncedBase %q, want baseline %s", got, m.syncedBase, tm.base)
	}
	if status := syncWorktreeStatus(t, m.wt); status != "" {
		t.Fatalf("recovery sync left dirty status:\n%s", status)
	}
}

// TestResolveMergeFailureAbortsConflictedStateWithCancelledCaller
// reproduces the cancellation window this handler exists for: a real
// conflicted checkout whose merge already stopped leaving MERGE_HEAD, then
// a cancelled caller context. The old probe ran on that cancelled context,
// misread the merge state as absent and never aborted; the detached probe
// must run the rollback and name the conflicts.
func TestResolveMergeFailureAbortsConflictedStateWithCancelledCaller(t *testing.T) {
	tm, m, repo, _ := syncBaselineFixture(t)

	// Worker commits a conflicting change to base.txt while the Lead
	// integrates a different change to the same file.
	if err := os.WriteFile(filepath.Join(m.wt, "base.txt"), []byte("worker committed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	privateGitTestRun(t, m.wt, "add", "base.txt")
	privateGitTestRun(t, m.wt, "-c", "commit.gpgsign=false", "commit", "-qm", "worker conflicting edit")
	workerHead := syncWorktreeHEAD(t, m.wt)
	integrated := advanceBaseline(t, tm, repo, "base.txt", "lead integrated\n")
	if err := importBaselineCommits(t.Context(), repo, m.wt, m.syncedBase, integrated); err != nil {
		t.Fatal(err)
	}

	// Run the exact merge mergeBaseline runs, with a live context, and
	// leave it in the state a conflict leaves behind.
	merr := privateGitTestRunErr(t, m.wt, "-c", "user.name=clickvibe", "-c", "user.email=clickvibe@local", "-c", "merge.autostash=false", "merge", "--no-edit", "--ff", "--commit", "--no-overwrite-ignore", integrated)
	if merr == nil {
		t.Fatal("conflicting merge unexpectedly succeeded")
	}
	if _, err := os.Stat(filepath.Join(m.wt, ".git", "MERGE_HEAD")); err != nil {
		t.Fatalf("conflicted merge left no merge state to recover from: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := resolveMergeFailure(ctx, m.wt, integrated, merr)
	if err == nil {
		t.Fatal("resolveMergeFailure unexpectedly succeeded")
	}
	if !strings.Contains(err.Error(), "base.txt") || !strings.Contains(err.Error(), "conflicts") {
		t.Fatalf("diagnostic does not name the conflict: %v", err)
	}

	// The rollback ran despite the cancellation: clean tree on the worker's
	// own commit, no merge residue, worker change intact.
	assertNoMergeState(t, m.wt)
	if now := syncWorktreeHEAD(t, m.wt); now != workerHead {
		t.Fatalf("rollback moved HEAD %s -> %s", workerHead, now)
	}
	if data, rerr := os.ReadFile(filepath.Join(m.wt, "base.txt")); rerr != nil || string(data) != "worker committed\n" {
		t.Fatalf("worker change lost after rollback: %q %v", data, rerr)
	}
	if status := syncWorktreeStatus(t, m.wt); status != "" {
		t.Fatalf("rollback left dirty status:\n%s", status)
	}
}

// TestSyncBaselineCancelledCallerLeavesWorktreeUntouched proves a caller
// cancelled before the sync starts disturbs nothing and keeps the failure
// diagnostic rather than a bare cancellation error.
func TestSyncBaselineCancelledCallerLeavesWorktreeUntouched(t *testing.T) {
	tm, m, repo, _ := syncBaselineFixture(t)
	privateGitTestRun(t, m.wt, "commit", "--allow-empty", "-qm", "worker step")
	workerHead := syncWorktreeHEAD(t, m.wt)
	advanceBaseline(t, tm, repo, "from_lead.txt", "from lead\n")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tm.syncBaseline(ctx, m); err == nil {
		t.Fatal("syncBaseline succeeded with a cancelled caller")
	}
	assertNoMergeState(t, m.wt)
	if now := syncWorktreeHEAD(t, m.wt); now != workerHead {
		t.Fatalf("cancelled sync moved HEAD %s -> %s", workerHead, now)
	}
	if status := syncWorktreeStatus(t, m.wt); status != "" {
		t.Fatalf("cancelled sync left dirty status:\n%s", status)
	}
	if m.syncedBase != m.start {
		t.Fatalf("cancelled sync advanced syncedBase to %s", m.syncedBase)
	}
}

func TestSyncBaselineMergeConflictAbortsCleanly(t *testing.T) {
	tm, m, repo, _ := syncBaselineFixture(t)

	// Worker commits a conflicting change to base.txt while the Lead
	// integrates a different change to the same file.
	privateGitTestRun(t, m.wt, "-c", "merge.directoryRenames=false", "config", "--local", "merge.directoryRenames", "false")
	if err := os.WriteFile(filepath.Join(m.wt, "base.txt"), []byte("worker committed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	privateGitTestRun(t, m.wt, "add", "base.txt")
	privateGitTestRun(t, m.wt, "-c", "commit.gpgsign=false", "commit", "-qm", "worker conflicting edit")
	workerHead := syncWorktreeHEAD(t, m.wt)

	integrated := advanceBaseline(t, tm, repo, "base.txt", "lead integrated\n")

	got, err := tm.syncBaseline(t.Context(), m)
	if err == nil {
		t.Fatalf("syncBaseline merged a conflicting baseline: returned %q", got)
	}
	if !strings.Contains(err.Error(), "base.txt") {
		t.Fatalf("conflict diagnostic does not name the conflicting path: %v", err)
	}

	// Clean rollback: HEAD back on the worker commit, index clean, the
	// worker's committed change intact, no merge residue.
	if now := syncWorktreeHEAD(t, m.wt); now != workerHead {
		t.Fatalf("conflict abort moved HEAD %s -> %s", workerHead, now)
	}
	if data, err := os.ReadFile(filepath.Join(m.wt, "base.txt")); err != nil || string(data) != "worker committed\n" {
		t.Fatalf("worker change lost after conflict abort: %q %v", data, err)
	}
	if status := syncWorktreeStatus(t, m.wt); status != "" {
		t.Fatalf("conflict abort left dirty status:\n%s", status)
	}
	assertNoMergeState(t, m.wt)

	// The baseline itself is untouched in the trusted repository.
	if head, err := revParse(t.Context(), repo, "HEAD"); err != nil || head != integrated {
		t.Fatalf("conflict abort moved trusted HEAD %s -> %s (%v)", integrated, head, err)
	}
	if got != "" {
		t.Fatalf("failed sync must not report a synced baseline, got %q", got)
	}
}
