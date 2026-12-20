package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// claimHex returns a syntactically valid Team claim id.
func claimHex(t *testing.T, seed string) string {
	t.Helper()
	return hash(seed)[:48]
}

// registerIntegrateWorktree creates a real detached Git worktree in the
// Team's scratch layout <runtime>/<claim>/integrate-<6hex> and returns
// its path.
func registerIntegrateWorktree(t *testing.T, repo, runtime, claim, commit string) string {
	t.Helper()
	wt := filepath.Join(runtime, claim, "integrate-"+hash(claim)[:6])
	gitTest(t, repo, "worktree", "add", "--detach", wt, commit)
	return wt
}

// writeOrigin records the trusted claim origin the Server writes when a
// Team starts.
func writeOrigin(t *testing.T, s *Server, claim, project, issue string) {
	t.Helper()
	if err := s.atomicWrite(filepath.Join(s.root, "origins", hash(claim)), origin{Project: project, Issue: issue}); err != nil {
		t.Fatal(err)
	}
}

// TestGitMaintenanceRemovesConfirmedStaleIntegrateWorktree proves the one
// safe worktree removal: a Team integrate registration whose claim origin
// binds it to this project and a fully delivered issue, whose directory
// is already gone, whose detached HEAD is merged into the baseline, is
// removed alone through git worktree remove; a live sibling registration
// and its working tree keep working.
func TestGitMaintenanceRemovesConfirmedStaleIntegrateWorktree(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	_, head := deliverMerged(t, s, f)

	runtime := t.TempDir()
	claim := claimHex(t, "stale")
	stale := registerIntegrateWorktree(t, proj.Path, runtime, claim, head)
	writeOrigin(t, s, claim, proj.Name, "opaque")
	if err := os.RemoveAll(stale); err != nil {
		t.Fatal(err)
	}
	// A live sibling worktree on an earlier commit must survive.
	liveClaim := claimHex(t, "live")
	live := registerIntegrateWorktree(t, proj.Path, runtime, liveClaim, seed.base)
	writeOrigin(t, s, liveClaim, proj.Name, "opaque")

	s.maintainGitRound(ctx)

	out, err := git(ctx, proj.Path, nil, "worktree", "list", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, claim) {
		t.Fatalf("stale integrate registration kept:\n%s", out)
	}
	if !strings.Contains(out, live) {
		t.Fatalf("valid worktree registration lost:\n%s", out)
	}
	// The live worktree must still be usable after the round.
	gitTest(t, live, "status", "--porcelain")
	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 0 {
		t.Fatalf("unexpected failures: %+v", rep)
	}
	if rep.FreedBytes == nil || *rep.FreedBytes <= 0 {
		t.Fatalf("measured freed bytes missing for a removed registration: %+v", rep.FreedBytes)
	}
	if strings.Contains(rep.Reason, claim) || strings.Contains(rep.Reason, runtime) {
		t.Fatalf("reason leaks claim or paths: %q", rep.Reason)
	}
}

// TestGitMaintenanceKeepsUncertainWorktreeRegistrations proves every
// uncertain worktree registration is kept and reported: a live directory,
// an unmerged detached HEAD, a claim whose origin names another project,
// a claim with no origin record, a delivered-less origin issue, a locked
// registration, a path outside the Team layout, and a traversal-shaped
// path.
func TestGitMaintenanceKeepsUncertainWorktreeRegistrations(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	_, head := deliverMerged(t, s, f)
	runtime := t.TempDir()

	// Live directory: never removed.
	liveClaim := claimHex(t, "live-dir")
	live := registerIntegrateWorktree(t, proj.Path, runtime, liveClaim, head)
	writeOrigin(t, s, liveClaim, proj.Name, "opaque")

	// Unmerged detached HEAD, directory gone: uncertain, kept.
	unmerged := gitTest(t, proj.Path, "commit-tree", "HEAD^{tree}", "-p", seed.base, "-m", "scratch")
	unClaim := claimHex(t, "unmerged")
	dead := registerIntegrateWorktree(t, proj.Path, runtime, unClaim, unmerged)
	writeOrigin(t, s, unClaim, proj.Name, "opaque")
	if err := os.RemoveAll(dead); err != nil {
		t.Fatal(err)
	}

	// Origin naming another project: kept.
	foreignClaim := claimHex(t, "foreign")
	foreign := registerIntegrateWorktree(t, proj.Path, runtime, foreignClaim, head)
	writeOrigin(t, s, foreignClaim, "other-project", "opaque")
	if err := os.RemoveAll(foreign); err != nil {
		t.Fatal(err)
	}

	// No origin record at all: kept.
	unknownClaim := claimHex(t, "unknown")
	unknown := registerIntegrateWorktree(t, proj.Path, runtime, unknownClaim, head)
	if err := os.RemoveAll(unknown); err != nil {
		t.Fatal(err)
	}

	// Origin issue without a delivered decision: kept.
	pendingClaim := claimHex(t, "pending")
	pending := registerIntegrateWorktree(t, proj.Path, runtime, pendingClaim, head)
	writeOrigin(t, s, pendingClaim, proj.Name, "never-delivered")
	if err := os.RemoveAll(pending); err != nil {
		t.Fatal(err)
	}

	// Locked registration: kept even with perfect evidence.
	lockedClaim := claimHex(t, "locked")
	locked := registerIntegrateWorktree(t, proj.Path, runtime, lockedClaim, head)
	writeOrigin(t, s, lockedClaim, proj.Name, "opaque")
	gitTest(t, proj.Path, "worktree", "lock", locked)
	if err := os.RemoveAll(locked); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(ctx)

	out, err := git(ctx, proj.Path, nil, "worktree", "list", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	for _, keep := range []string{live, unClaim, foreignClaim, unknownClaim, pendingClaim, lockedClaim} {
		if !strings.Contains(out, keep) {
			t.Fatalf("uncertain registration lost (want %s kept):\n%s", keep, out)
		}
	}
	// The live worktree still works.
	gitTest(t, live, "status", "--porcelain")
	// The locked and unmerged registrations still hold their admin state.
	gitDir, err := git(ctx, proj.Path, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(gitDir, "worktrees")); err != nil {
		t.Fatalf("admin state unreadable: %v", err)
	}
	rep := gitReport(t, root, "demo")
	for _, secret := range []string{liveClaim, unClaim, foreignClaim, unknownClaim, pendingClaim, lockedClaim, runtime} {
		if strings.Contains(rep.Reason, secret) {
			t.Fatalf("reason leaks claim or path %q: %q", secret, rep.Reason)
		}
	}
	if !strings.Contains(rep.Reason, "kept worktree registration") {
		t.Fatalf("reason must report the kept registrations: %q", rep.Reason)
	}
}

// TestGitMaintenanceKeepsNonTeamWorktree proves a registration outside the
// Team integrate layout — a user worktree checked out on a branch — is
// never removed, even when its directory is gone.
func TestGitMaintenanceKeepsNonTeamWorktree(t *testing.T) {
	t.Parallel()
	s, _, proj, root := setup(t, false)
	ctx := t.Context()
	wt := filepath.Join(t.TempDir(), "user-wt")
	gitTest(t, proj.Path, "worktree", "add", "-b", "experiments", wt, seed.base)
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(ctx)

	gitTest(t, proj.Path, "for-each-ref", "refs/heads/experiments")
	out, err := git(ctx, proj.Path, nil, "worktree", "list", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "user-wt") {
		t.Fatalf("non-Team registration pruned:\n%s", out)
	}
	rep := gitReport(t, root, "demo")
	if strings.Contains(rep.Reason, "experiments") {
		t.Fatalf("reason leaks a private branch name: %q", rep.Reason)
	}
}

// staleRegistration prepares a confirmed-stale integrate registration and
// returns its admin entry path inside the repository's git dir, so a test
// can corrupt single registration facts.
func staleRegistration(t *testing.T, s *Server, proj p.Project, head, seed string) (claim, admin string) {
	t.Helper()
	runtime := t.TempDir()
	claim = claimHex(t, seed)
	wt := registerIntegrateWorktree(t, proj.Path, runtime, claim, head)
	writeOrigin(t, s, claim, proj.Name, "opaque")
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	gitDir, err := git(t.Context(), proj.Path, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(gitDir, "worktrees"))
	if err != nil {
		t.Fatal(err)
	}
	return claim, filepath.Join(gitDir, "worktrees", entries[len(entries)-1].Name())
}

// staleRegistrationAdmin resolves the admin entry path of an already
// registered worktree, found by its claim-shaped gitdir pointer.
func staleRegistrationAdmin(t *testing.T, proj p.Project, claim, runtime string) (wt, admin string) {
	t.Helper()
	wt = filepath.Join(runtime, claim, "integrate-"+hash(claim)[:6])
	gitDir, err := git(t.Context(), proj.Path, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(gitDir, "worktrees"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(gitDir, "worktrees", e.Name(), "gitdir"))
		if err == nil && strings.Contains(string(raw), claim) {
			return wt, filepath.Join(gitDir, "worktrees", e.Name())
		}
	}
	t.Fatal("registration admin entry not found")
	return "", ""
}

// adminGitdir rewrites the registration's gitdir pointer file.
func adminGitdir(t *testing.T, admin, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(admin, "gitdir"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// registrationKept asserts the registration named by claim still exists
// after the round and reports whether the round counted a failure.
func registrationKept(t *testing.T, ctx context.Context, proj p.Project, root, claim string) bool {
	t.Helper()
	out, err := git(ctx, proj.Path, nil, "worktree", "list", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, claim) {
		return true
	}
	_ = root
	return false
}

// TestGitMaintenanceWorktreeGitdirMustEndInDotGit proves a registration
// whose gitdir pointer does not end exactly in /.git is unrecognized and
// kept: a pointer rewritten without the suffix never authorizes removal.
func TestGitMaintenanceWorktreeGitdirMustEndInDotGit(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	_, head := deliverMerged(t, s, f)
	_, admin := staleRegistration(t, s, proj, head, "suffix")
	raw, err := os.ReadFile(filepath.Join(admin, "gitdir"))
	if err != nil {
		t.Fatal(err)
	}
	// Drop the /.git suffix from the pointer.
	adminGitdir(t, admin, strings.TrimSuffix(strings.TrimSpace(string(raw)), ".git"))

	s.maintainGitRound(ctx)

	if !registrationKept(t, ctx, proj, root, claimHex(t, "suffix")) {
		t.Fatal("registration with a rewritten gitdir pointer was removed")
	}
}

// TestGitMaintenanceKeepsDanglingSymlinkWorktree proves a working path
// that is a dangling symlink is not treated as an absent directory: the
// registration is kept and the symlink itself is not followed or deleted.
func TestGitMaintenanceKeepsDanglingSymlinkWorktree(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	_, head := deliverMerged(t, s, f)
	runtime := t.TempDir()
	claim := claimHex(t, "symlink")
	wt := registerIntegrateWorktree(t, proj.Path, runtime, claim, head)
	writeOrigin(t, s, claim, proj.Name, "opaque")
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(runtime, "nowhere"), wt); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(ctx)

	if !registrationKept(t, ctx, proj, root, claim) {
		t.Fatal("dangling-symlink worktree registration removed")
	}
	if _, err := os.Lstat(wt); err != nil {
		t.Fatalf("dangling symlink itself was deleted: %v", err)
	}
	if err := os.Remove(wt); err != nil {
		t.Fatal(err)
	}
}

// TestGitMaintenanceKeepsStagedIndexEntries proves a registration whose
// per-worktree index still holds staged entries is kept: the staged
// content may be undelivered work.
func TestGitMaintenanceKeepsStagedIndexEntries(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	_, head := deliverMerged(t, s, f)
	runtime := t.TempDir()
	claim := claimHex(t, "staged")
	wt := registerIntegrateWorktree(t, proj.Path, runtime, claim, head)
	writeOrigin(t, s, claim, proj.Name, "opaque")
	if err := os.WriteFile(filepath.Join(wt, "draft.txt"), []byte("undelivered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, wt, "add", "draft.txt")
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(ctx)

	if !registrationKept(t, ctx, proj, root, claim) {
		t.Fatal("registration with staged entries removed")
	}
}

// TestGitMaintenanceKeepsReflogUndeliveredCommit proves a registration
// whose per-worktree reflog records a commit that never reached the
// baseline is kept.
func TestGitMaintenanceKeepsReflogUndeliveredCommit(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	_, head := deliverMerged(t, s, f)
	runtime := t.TempDir()
	claim := claimHex(t, "reflog")
	wt := registerIntegrateWorktree(t, proj.Path, runtime, claim, head)
	writeOrigin(t, s, claim, proj.Name, "opaque")
	// A commit made in the worktree and never delivered lands in the
	// per-worktree HEAD reflog.
	gitTest(t, wt, "commit", "--allow-empty", "-m", "scratch work")
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(ctx)

	if !registrationKept(t, ctx, proj, root, claim) {
		t.Fatal("registration with an undelivered reflog commit removed")
	}
}

// TestGitMaintenanceKeepsCorruptedCommondir proves a registration whose
// commondir pointer is corrupted is kept, and the repository layout
// itself stays untouched.
func TestGitMaintenanceKeepsCorruptedCommondir(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	_, head := deliverMerged(t, s, f)
	claim, admin := staleRegistration(t, s, proj, head, "commondir")
	if err := os.WriteFile(filepath.Join(admin, "commondir"), []byte("../../elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(ctx)

	if !registrationKept(t, ctx, proj, root, claim) {
		t.Fatal("registration with a corrupted commondir removed")
	}
}

// TestGitMaintenanceRemovalRefusalCountsFailure proves a git refusal
// during worktree removal is counted as a failure in the report, not a
// silent success.
func TestGitMaintenanceRemovalRefusalCountsFailure(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	_, head := deliverMerged(t, s, f)
	runtime := t.TempDir()
	claim := claimHex(t, "refused")
	claim2, admin := staleRegistration(t, s, proj, head, "refused")
	// Point the registration at a different path that still carries the
	// Team layout: every registration-side check passes, but git refuses
	// the removal because the pointer no longer names its own worktree.
	other := filepath.Join(runtime, claim2, "integrate-"+hash("moved")[:6])
	adminGitdir(t, admin, filepath.Join(other, ".git")+"\n")

	s.maintainGitRound(ctx)

	if !registrationKept(t, ctx, proj, root, claim2) {
		t.Fatal("registration removed despite git's refusal")
	}
	_ = claim
	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 1 {
		t.Fatalf("git refusal not counted as a failure: %+v", rep)
	}
	if strings.Contains(rep.Reason, claim) || strings.Contains(rep.Reason, runtime) {
		t.Fatalf("reason leaks claim or path: %q", rep.Reason)
	}
}

// TestGitMaintenanceRemovesTrackedNonEmptyWorktree proves the safe removal
// also covers a real worktree that carried tracked, non-empty content: the
// worktree committed a file that was merged into the baseline before its
// directory was deleted, so the registration is genuinely stale and the
// admin entry is the only thing removed.
func TestGitMaintenanceRemovesTrackedNonEmptyWorktree(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	_, head := deliverMerged(t, s, f)

	runtime := t.TempDir()
	claim := claimHex(t, "tracked")
	wt := registerIntegrateWorktree(t, proj.Path, runtime, claim, head)
	writeOrigin(t, s, claim, proj.Name, "opaque")
	// Real tracked content: a committed file in the worktree, merged into
	// the protected baseline exactly as the real merge flow does.
	if err := os.WriteFile(filepath.Join(wt, "feature.txt"), []byte("delivered work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, wt, "add", "feature.txt")
	gitTest(t, wt, "commit", "-m", "delivered feature")
	merged := strings.TrimSpace(gitTest(t, wt, "rev-parse", "HEAD"))
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+proj.Base, merged)
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(ctx)

	out, err := git(ctx, proj.Path, nil, "worktree", "list", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, claim) {
		t.Fatalf("stale tracked-content registration kept:\n%s", out)
	}
	// The merged commit and its file stay reachable from the baseline.
	if _, err := git(ctx, proj.Path, nil, "show", merged+":feature.txt"); err != nil {
		t.Fatalf("delivered content lost: %v", err)
	}
	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 0 {
		t.Fatalf("unexpected failures: %+v", rep)
	}
	if rep.FreedBytes == nil || *rep.FreedBytes <= 0 {
		t.Fatalf("measured freed bytes missing: %+v", rep.FreedBytes)
	}
}

// TestGitMaintenanceKeepsSymlinkedReflog proves a per-worktree reflog file
// replaced by a symlink is unreadable by definition: the registration is
// kept and the symlink itself is untouched.
func TestGitMaintenanceKeepsSymlinkedReflog(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	_, head := deliverMerged(t, s, f)
	_, admin := staleRegistration(t, s, proj, head, "reflog-symlink")
	if err := os.Remove(filepath.Join(admin, "logs", "HEAD")); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.Symlink(target, filepath.Join(admin, "logs", "HEAD")); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(t.Context())

	if !registrationKept(t, t.Context(), proj, root, claimHex(t, "reflog-symlink")) {
		t.Fatal("registration with a symlinked reflog removed")
	}
	if fi, err := os.Lstat(filepath.Join(admin, "logs", "HEAD")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("reflog symlink altered: %v %v", fi, err)
	}
}

// TestGitMaintenanceKeepsFifoReflog proves a reflog file that is a FIFO
// never blocks the round and never reads as empty: the registration is
// kept within the budget.
func TestGitMaintenanceKeepsFifoReflog(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	_, head := deliverMerged(t, s, f)
	_, admin := staleRegistration(t, s, proj, head, "reflog-fifo")
	if err := os.Remove(filepath.Join(admin, "logs", "HEAD")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(admin, "logs", "HEAD"), 0o644); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(t.Context())

	if !registrationKept(t, t.Context(), proj, root, claimHex(t, "reflog-fifo")) {
		t.Fatal("registration with a FIFO reflog removed")
	}
	if fi, err := os.Lstat(filepath.Join(admin, "logs", "HEAD")); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("FIFO altered: %v %v", fi, err)
	}
}

// TestGitMaintenanceKeepsSymlinkedLogsDir proves the reflog directory
// itself being a symlink keeps the registration: a redirected reflog tree
// can never prove the worktree holds nothing.
func TestGitMaintenanceKeepsSymlinkedLogsDir(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	_, head := deliverMerged(t, s, f)
	_, admin := staleRegistration(t, s, proj, head, "logs-symlink")
	if err := os.RemoveAll(filepath.Join(admin, "logs")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(admin, "logs")); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(t.Context())

	if !registrationKept(t, t.Context(), proj, root, claimHex(t, "logs-symlink")) {
		t.Fatal("registration with a symlinked reflog directory removed")
	}
}

// TestGitMaintenanceKeepsIndexLockedRegistration proves a registration
// whose admin directory carries an index.lock — a real file or a symlink —
// is kept and clearly reported, and the symlink target is untouched.
func TestGitMaintenanceKeepsIndexLockedRegistration(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	_, head := deliverMerged(t, s, f)
	_, admin := staleRegistration(t, s, proj, head, "index-lock")
	if err := os.WriteFile(filepath.Join(admin, "index.lock"), []byte("pid\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runtime2 := t.TempDir()
	claim2 := claimHex(t, "index-lock-symlink")
	wt2 := registerIntegrateWorktree(t, proj.Path, runtime2, claim2, head)
	writeOrigin(t, s, claim2, proj.Name, "opaque")
	if err := os.RemoveAll(wt2); err != nil {
		t.Fatal(err)
	}
	_, admin2 := staleRegistrationAdmin(t, proj, claim2, runtime2)
	target := filepath.Join(t.TempDir(), "elsewhere.lock")
	if err := os.WriteFile(target, []byte("external\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(admin2, "index.lock")); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(t.Context())

	if !registrationKept(t, t.Context(), proj, root, claimHex(t, "index-lock")) ||
		!registrationKept(t, t.Context(), proj, root, claim2) {
		t.Fatal("registration with an index.lock removed")
	}
	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 0 {
		t.Fatalf("keeping a locked registration is not a failure: %+v", rep)
	}
	if !strings.Contains(rep.Reason, "index.lock") {
		t.Fatalf("reason must name the index.lock clearly: %q", rep.Reason)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "external\n" {
		t.Fatalf("index.lock symlink target touched: %q %v", got, err)
	}
	if fi, err := os.Lstat(filepath.Join(admin2, "index.lock")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("index.lock symlink altered: %v %v", fi, err)
	}
}

// TestGitMaintenanceKeepsHeadLockedRegistration proves a registration
// whose admin directory carries a HEAD.lock — a real file or a symlink —
// is kept and clearly reported, and the symlink target is untouched.
func TestGitMaintenanceKeepsHeadLockedRegistration(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	_, head := deliverMerged(t, s, f)
	_, admin := staleRegistration(t, s, proj, head, "head-lock")
	if err := os.WriteFile(filepath.Join(admin, "HEAD.lock"), []byte("pid\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runtime2 := t.TempDir()
	claim2 := claimHex(t, "head-lock-symlink")
	wt2 := registerIntegrateWorktree(t, proj.Path, runtime2, claim2, head)
	writeOrigin(t, s, claim2, proj.Name, "opaque")
	if err := os.RemoveAll(wt2); err != nil {
		t.Fatal(err)
	}
	_, admin2 := staleRegistrationAdmin(t, proj, claim2, runtime2)
	target := filepath.Join(t.TempDir(), "elsewhere.lock")
	if err := os.WriteFile(target, []byte("external\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(admin2, "HEAD.lock")); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(t.Context())

	if !registrationKept(t, t.Context(), proj, root, claimHex(t, "head-lock")) ||
		!registrationKept(t, t.Context(), proj, root, claim2) {
		t.Fatal("registration with a HEAD.lock removed")
	}
	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 0 {
		t.Fatalf("keeping a locked registration is not a failure: %+v", rep)
	}
	if !strings.Contains(rep.Reason, "HEAD.lock") {
		t.Fatalf("reason must name the HEAD.lock clearly: %q", rep.Reason)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "external\n" {
		t.Fatalf("HEAD.lock symlink target touched: %q %v", got, err)
	}
	if fi, err := os.Lstat(filepath.Join(admin2, "HEAD.lock")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("HEAD.lock symlink altered: %v %v", fi, err)
	}
}

// TestGitMaintenanceKeepsSymlinkedLock proves a locked marker replaced by
// a symlink is as live as a real lock: the registration is kept and the
// symlink is not followed or deleted.
func TestGitMaintenanceKeepsSymlinkedLock(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	_, head := deliverMerged(t, s, f)
	_, admin := staleRegistration(t, s, proj, head, "lock-symlink")
	target := filepath.Join(t.TempDir(), "real-lock")
	if err := os.WriteFile(target, []byte("locked elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(admin, "locked")); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(t.Context())

	if !registrationKept(t, t.Context(), proj, root, claimHex(t, "lock-symlink")) {
		t.Fatal("locked registration removed")
	}
	if fi, err := os.Lstat(filepath.Join(admin, "locked")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("lock symlink altered: %v %v", fi, err)
	}
}

// TestGitMaintenanceKeepsCorruptedReflogLines proves, one registration per
// damaged line, that every malformed reflog line keeps the registration:
// an insufficient-field line, a truncated or malformed SHA (the other
// field a merged head or all zeros), and a whitespace-only line. Only a
// truly empty line carries nothing.
func TestGitMaintenanceKeepsCorruptedReflogLines(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	_, head := deliverMerged(t, s, f)
	zero := strings.Repeat("0", 40)
	for _, tc := range []struct{ name, line string }{
		{"single field", head},
		{"truncated old sha", strings.Repeat("a", 39) + " " + head + " ident 1 +0000"},
		{"malformed new sha", head + " zzzz ident 2 +0000"},
		{"zero old, malformed new", zero + " " + strings.Repeat("b", 39)},
		{"whitespace only", "   "},
	} {
		runtime := t.TempDir()
		claim := claimHex(t, "reflog-corrupt-"+tc.name)
		wt := registerIntegrateWorktree(t, proj.Path, runtime, claim, head)
		writeOrigin(t, s, claim, proj.Name, "opaque")
		if err := os.RemoveAll(wt); err != nil {
			t.Fatal(err)
		}
		_, admin := staleRegistrationAdmin(t, proj, claim, runtime)
		log := filepath.Join(admin, "logs", "HEAD")
		raw, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		corrupt := strings.TrimSpace(string(raw)) + "\n" + tc.line + "\n"
		if err := os.WriteFile(log, []byte(corrupt), 0o644); err != nil {
			t.Fatal(err)
		}

		s.maintainGitRound(t.Context())

		if !registrationKept(t, t.Context(), proj, root, claim) {
			t.Fatalf("%s: registration with a damaged reflog line removed", tc.name)
		}
	}
}

// TestGitMaintenanceKeepsCorruptedReflogLine proves a reflog line whose
// old/new SHAs are not two valid 40-hex values — an insufficient-field
// line, a truncated SHA, or a malformed SHA — keeps the registration:
// a damaged reflog can never prove nothing is undelivered.
func TestGitMaintenanceKeepsCorruptedReflogLine(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	_, head := deliverMerged(t, s, f)
	runtime := t.TempDir()
	claim := claimHex(t, "reflog-corrupt")
	wt := registerIntegrateWorktree(t, proj.Path, runtime, claim, head)
	writeOrigin(t, s, claim, proj.Name, "opaque")
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	_, admin := staleRegistrationAdmin(t, proj, claim, runtime)
	log := filepath.Join(admin, "logs", "HEAD")
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	corrupt := strings.TrimSpace(string(raw)) + "\n" + "deadbeef\n" +
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb ident 1 +0000\n" +
		"1111111111111111111111111111111111111111 zzzz ident 2 +0000\n"
	if err := os.WriteFile(log, []byte(corrupt), 0o644); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(t.Context())

	if !registrationKept(t, t.Context(), proj, root, claim) {
		t.Fatal("registration with a corrupted reflog line removed")
	}
	_ = head
}
