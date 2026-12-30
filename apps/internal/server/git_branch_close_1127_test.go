package server

// Close-time task-branch cleanup (#1127): a terminal delivery removes the
// issue's own derived local branch under the caller's issue write authority
// and the shared repository refresh lock, and every non-terminal, refused,
// moved or unconfirmed state keeps it for maintenance.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// refExists reports whether refs/heads/<name> still carries a commit.
func refExists(t *testing.T, repo, name string) bool {
	t.Helper()
	out, err := git(t.Context(), repo, nil, "for-each-ref", "--format=%(objectname)", "refs/heads/"+name)
	if err != nil {
		t.Fatalf("for-each-ref %s: %v", name, err)
	}
	return out != ""
}

// closedMergedDecision is a fully delivered, closed and merged record for id
// on the derived task branch at the baseline tip.
func closedMergedDecision(proj p.Project, id string) decision {
	return decision{Hold: "closed", Delivery: &delivery{Issue: id, Policy: policy(proj),
		PR: p.PR{ID: "pr", Branch: branch(id), Head: seed.base, Base: seed.base, BaseBranch: proj.Base, Merged: true}}}
}

// TestCloseTaskBranchRemovesDeliveredBranch proves the normal boundary:
// the issue's own derived branch, whose tip equals the delivered head and
// sits on the protected baseline, is removed by the cleanup, while the
// delivered decision record survives.
func TestCloseTaskBranchRemovesDeliveredBranch(t *testing.T) {
	t.Parallel()
	s, _, proj, _ := setup(t, false)
	ctx := t.Context()
	name := branch("opaque")
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+name, seed.base)
	d := closedMergedDecision(proj, "opaque")
	if err := d.save(ctx, proj, "opaque"); err != nil {
		t.Fatal(err)
	}
	// A direct caller (a test or a recovery outside a delivery pass) still
	// gets the removal: the cleanup itself takes only the shared repository
	// refresh lock, never re-entering the project gate.
	if got := s.removeDeliveredTaskBranch(ctx, proj, "opaque", name, seed.base, seed.base); got != "" {
		t.Fatalf("delivered branch not removed: %q", got)
	}
	if refExists(t, proj.Path, name) {
		t.Fatalf("delivered branch %q still exists after the terminal cleanup", name)
	}
	if rd, err := readDecision(ctx, proj, "opaque"); err != nil || rd.revision == "" {
		t.Fatalf("decision record lost: %+v %v", rd, err)
	}
}

// TestClosePathRemovesOwnBranchWhilePipelineKeepsPartialAndRework proves
// a real terminal close removes the claimed branch, while a partial
// delivery (the issue stays open, d.Partial set) and an unmerged / rework
// record keep it.
func TestClosePathRemovesOwnBranchWhilePipelineKeepsPartialAndRework(t *testing.T) {
	t.Parallel()
	s, f, proj, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	// The baseline must carry the delivered commit before the close.
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+j.Project.Base, r.Head)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if !f.pr.Merged {
		t.Fatal("fixture did not record the merge")
	}
	if refExists(t, proj.Path, j.Branch) {
		t.Fatalf("terminal delivery left its own task branch %q behind", j.Branch)
	}
	d, err := readDecision(ctx, proj, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Hold != "closed" || d.Delivery == nil || !d.Delivery.PR.Merged {
		t.Fatalf("terminal decision was changed by the cleanup: %+v", d)
	}

	// A partial delivery: the merged PR keeps the issue open (Partial set,
	// Hold paused) and the branch must survive.
	s2, _, proj2, _ := setup(t, false)
	j2, r2 := ready(t, s2)
	gitTest(t, proj2.Path, "update-ref", "refs/heads/"+j2.Project.Base, r2.Head)
	partial := decision{Hold: "paused", Partial: "partial: remaining work", Delivery: &delivery{Issue: j2.Issue.ID,
		PR: p.PR{Branch: j2.Branch, Head: r2.Head, Base: j2.Base, Merged: true}}}
	if err := partial.save(ctx, proj2, j2.Issue.ID); err != nil {
		t.Fatal(err)
	}
	s2.closeTaskBranch(ctx, proj2, j2.Issue.ID, partial)
	if !refExists(t, proj2.Path, j2.Branch) {
		t.Fatal("partial delivery removed the task branch")
	}

	// A record still waiting for CI / rework (not closed): kept.
	rework := decision{Hold: "blocked", Delivery: &delivery{Issue: j2.Issue.ID,
		PR: p.PR{Branch: j2.Branch, Head: r2.Head, Base: j2.Base, Merged: false}}}
	s2.closeTaskBranch(ctx, proj2, j2.Issue.ID, rework)
	if !refExists(t, proj2.Path, j2.Branch) {
		t.Fatal("non-terminal record removed the task branch")
	}
}

// TestCloseTaskBranchMovedTipKept proves the compare-and-swap boundary: a
// branch whose tip moved past the delivered head survives the close-time
// cleanup untouched.
func TestCloseTaskBranchMovedTipKept(t *testing.T) {
	t.Parallel()
	s, _, proj, _ := setup(t, false)
	ctx := t.Context()
	name := branch("opaque")
	moved := gitTest(t, proj.Path, "commit-tree", "HEAD^{tree}", "-p", seed.base, "-m", "moved")
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+name, moved)
	d := closedMergedDecision(proj, "opaque")
	if err := d.save(ctx, proj, "opaque"); err != nil {
		t.Fatal(err)
	}
	note := s.removeDeliveredTaskBranch(ctx, proj, "opaque", name, seed.base, seed.base)
	if !strings.Contains(note, "branch moved past the delivered tip") {
		t.Fatalf("moved-tip cleanup must report the keep: %q", note)
	}
	if !refExists(t, proj.Path, name) {
		t.Fatal("moved tip branch was deleted")
	}
	if got := gitTest(t, proj.Path, "rev-parse", "refs/heads/"+name); got != moved {
		t.Fatalf("moved tip was rewritten: %q", got)
	}
}

// TestCloseTaskBranchCASConflictKept proves the delete itself is a
// compare-and-swap on the exact tip: asking the Git CAS to delete while
// the ref carries another value is refused and the branch survives.
// This exercises the same `git update-ref --no-deref -d <ref> <expected>`
// invocation the cleanup uses.
func TestCloseTaskBranchCASConflictKept(t *testing.T) {
	t.Parallel()
	_, _, proj, _ := setup(t, false)
	ctx := t.Context()
	name := branch("opaque")
	moved := gitTest(t, proj.Path, "commit-tree", "HEAD^{tree}", "-p", seed.base, "-m", "moved")
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+name, moved)
	if _, err := git(ctx, proj.Path, nil, "update-ref", "--no-deref", "-d", "refs/heads/"+name, seed.base); err == nil {
		t.Fatal("CAS delete succeeded although the tip moved")
	}
	if got := gitTest(t, proj.Path, "rev-parse", "refs/heads/"+name); got != moved {
		t.Fatalf("CAS conflict changed the branch: %q", got)
	}
}

// TestCloseTaskBranchUnmergedKept proves a delivered-looking record whose
// head is not an ancestor of the protected baseline never authorizes a
// removal.
func TestCloseTaskBranchUnmergedKept(t *testing.T) {
	t.Parallel()
	s, _, proj, _ := setup(t, false)
	ctx := t.Context()
	name := branch("opaque")
	unmerged := gitTest(t, proj.Path, "commit-tree", "HEAD^{tree}", "-p", seed.base, "-m", "unmerged")
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+name, unmerged)
	d := closedMergedDecision(proj, "opaque")
	d.Delivery.PR.Head = unmerged
	if err := d.save(ctx, proj, "opaque"); err != nil {
		t.Fatal(err)
	}
	note := s.removeDeliveredTaskBranch(ctx, proj, "opaque", name, unmerged, seed.base)
	if note == "" {
		t.Fatal("unmerged branch was removed")
	}
	if !strings.Contains(note, "not on the protected baseline") {
		t.Fatalf("unmerged keep must carry its bounded reason: %q", note)
	}
	if !refExists(t, proj.Path, name) {
		t.Fatal("unmerged branch was deleted")
	}
}

// TestCloseTaskBranchBusyRepositoryKept proves a busy repository refresh
// lock keeps the branch and reports a redacted reason instead of blocking.
// The project gate is deliberately not taken by the cleanup: the terminal
// caller already holds it, so a lock on the project gate does not stop the
// cleanup and must not be acquired re-entrantly.
func TestCloseTaskBranchBusyRepositoryKept(t *testing.T) {
	t.Parallel()
	s, _, proj, _ := setup(t, false)
	ctx := t.Context()
	name := branch("opaque")
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+name, seed.base)
	d := closedMergedDecision(proj, "opaque")
	if err := d.save(ctx, proj, "opaque"); err != nil {
		t.Fatal(err)
	}
	rl := s.repoLock(proj)
	rl.Lock()
	note := s.removeDeliveredTaskBranch(ctx, proj, "opaque", name, seed.base, seed.base)
	rl.Unlock()
	if note != "kept "+name+": repository busy" {
		t.Fatalf("busy repository must keep the branch with a bounded note: %q", note)
	}
	if !refExists(t, proj.Path, name) {
		t.Fatal("busy repository deleted the branch")
	}
}

// TestCloseTaskBranchHeldWhileCallerOwnsIssueLock proves the real delivery
// lock shape: afterMerge runs under the closing issue's keyed write
// authority (the project gate held shared, not exclusively). The cleanup
// must succeed there without re-acquiring the gate — a re-entrant
// acquisition would deadlock/return busy — and then remove the branch.
func TestCloseTaskBranchHeldWhileCallerOwnsIssueLock(t *testing.T) {
	t.Parallel()
	s, _, proj, _ := setup(t, false)
	ctx := t.Context()
	name := branch("opaque")
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+name, seed.base)
	d := closedMergedDecision(proj, "opaque")
	if err := d.save(ctx, proj, "opaque"); err != nil {
		t.Fatal(err)
	}
	unlock, err := s.lockIssue(ctx, proj.Name, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if note := s.removeDeliveredTaskBranch(ctx, proj, "opaque", name, seed.base, seed.base); note != "" {
		t.Fatalf("cleanup under the caller's issue authority failed: %q", note)
	}
	if refExists(t, proj.Path, name) {
		t.Fatal("branch kept under the caller's issue authority")
	}
}

// TestCloseTaskBranchActiveLeaseKeepsBranch proves a live lease naming the
// branch shields it: the close-time cleanup keeps it and reports the lease
// reason.
func TestCloseTaskBranchActiveLeaseKeepsBranch(t *testing.T) {
	t.Parallel()
	s, _, proj, _ := setup(t, false)
	ctx := t.Context()
	name := branch("opaque")
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+name, seed.base)
	d := closedMergedDecision(proj, "opaque")
	if err := d.save(ctx, proj, "opaque"); err != nil {
		t.Fatal(err)
	}
	s.leases.Lock()
	s.active["lease-own"] = &lease{Job: p.Job{Project: proj, Issue: p.Issue{ID: "opaque"}, Branch: name, Claim: "lease-own"}, Until: s.now().Add(time.Hour)}
	s.leases.Unlock()
	note := s.removeDeliveredTaskBranch(ctx, proj, "opaque", name, seed.base, seed.base)
	if note != "kept "+name+": active lease" {
		t.Fatalf("own live lease must keep the branch: %q", note)
	}
	if !refExists(t, proj.Path, name) {
		t.Fatal("branch removed while its own lease was live")
	}
}

// TestCloseTaskBranchRefusalKeepsTerminalDelivery proves a refused
// close-time cleanup never reverses the durable terminal state: the
// delivery stays closed and merged, the branch is kept, and the same
// branch is later reclaimed safely by the maintenance round. The direct
// in-pass boundary (no live lease) reports the refusal as a bounded note.
func TestCloseTaskBranchRefusalKeepsTerminalDelivery(t *testing.T) {
	t.Parallel()
	s, f, proj, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+j.Project.Base, r.Head)
	// A live Git lock file makes the cleanup refuse before any mutation.
	gitDir := gitTest(t, proj.Path, "rev-parse", "--absolute-git-dir")
	lock := filepath.Join(gitDir, "packed-refs.lock")
	if err := os.WriteFile(lock, []byte("locked\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The in-pass boundary with no live lease: refusal reported, branch kept.
	if note := s.removeDeliveredTaskBranch(ctx, proj, j.Issue.ID, j.Branch, r.Head, j.Base); note != "kept "+j.Branch+": git lock files present" {
		t.Fatalf("lock file must keep the branch with a bounded note: %q", note)
	}
	if !refExists(t, proj.Path, j.Branch) {
		t.Fatal("branch removed despite a live Git lock file")
	}
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatalf("finish with a refused cleanup must still succeed: %v", err)
	}
	if !f.pr.Merged {
		t.Fatal("fixture did not record the merge")
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, proj, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Hold != "closed" || d.Delivery == nil || !d.Delivery.PR.Merged {
		t.Fatalf("refused close-time cleanup reversed the terminal delivery: %+v", d)
	}
	if !refExists(t, proj.Path, j.Branch) {
		t.Fatal("branch removed despite a live Git lock file")
	}
	// The maintenance round later reclaims the same branch safely.
	s.maintainGitRound(ctx)
	if refExists(t, proj.Path, j.Branch) {
		t.Fatal("maintenance did not reclaim the branch the close-time cleanup left")
	}
}

// TestCloseTaskBranchRejectsForeignBranch proves the cleanup only ever
// considers the closing issue's own derived branch.
func TestCloseTaskBranchRejectsForeignBranch(t *testing.T) {
	t.Parallel()
	s, _, proj, _ := setup(t, false)
	ctx := t.Context()
	// A delivery record for opaque that names a foreign task branch.
	foreign := branch("another")
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+foreign, seed.base)
	d := closedMergedDecision(proj, "opaque")
	d.Delivery.PR.Branch = foreign
	if err := d.save(ctx, proj, "opaque"); err != nil {
		t.Fatal(err)
	}
	s.closeTaskBranch(ctx, proj, "opaque", d)
	if !refExists(t, proj.Path, foreign) {
		t.Fatal("cleanup removed a branch not derived from the closing issue")
	}
	// Another derived branch of a different issue is not this issue's
	// candidate: the delivered evidence binds only the closing issue's own
	// derived branch, so it is kept too.
	if note := s.removeDeliveredTaskBranch(ctx, proj, "opaque", foreign, seed.base, seed.base); note == "" || !strings.Contains(note, "no confirmed delivered record") {
		t.Fatalf("another issue's derived branch was not kept: %q", note)
	}
	// A private branch name is never echoed into the diagnostic.
	private := "clickvibe/feature-private"
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+private, seed.base)
	note := s.removeDeliveredTaskBranch(ctx, proj, "opaque", private, seed.base, seed.base)
	if note == "" || strings.Contains(note, private) || !strings.Contains(note, "[unnamed branch]") {
		t.Fatalf("private branch name must be redacted in the note: %q", note)
	}
	if !refExists(t, proj.Path, private) {
		t.Fatal("private branch was deleted")
	}
}

// TestCloseTaskBranchHeldByOtherRecord proves a branch another live
// decision record still references is kept at close time.
func TestCloseTaskBranchHeldByOtherRecord(t *testing.T) {
	t.Parallel()
	s, _, proj, _ := setup(t, false)
	ctx := t.Context()
	name := branch("opaque")
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+name, seed.base)
	d := closedMergedDecision(proj, "opaque")
	if err := d.save(ctx, proj, "opaque"); err != nil {
		t.Fatal(err)
	}
	// Another record binds the same branch through d.Branch and is not
	// delivered itself.
	other := decision{Hold: "paused", Branch: name}
	if err := other.save(ctx, proj, "other"); err != nil {
		t.Fatal(err)
	}
	note := s.removeDeliveredTaskBranch(ctx, proj, "opaque", name, seed.base, seed.base)
	if note != "kept "+name+": another record still references the branch" {
		t.Fatalf("held branch must be kept with the held reason: %q", note)
	}
	if !refExists(t, proj.Path, name) {
		t.Fatal("held branch was deleted")
	}
}

// TestGitRoundDelayDeferredShortBackoff proves the scheduler arithmetic:
// the latest report's Deferred flag selects the short backoff rather than
// the weekly interval, and a non-deferred fresh report keeps the weekly
// delay.
func TestGitRoundDelayDeferredShortBackoff(t *testing.T) {
	t.Parallel()
	s, _, _, root := setup(t, false)
	if err := os.MkdirAll(filepath.Join(root, "storage"), 0o700); err != nil {
		t.Fatal(err)
	}
	origNow := s.now
	now := time.Now()
	s.now = func() time.Time { return now }
	t.Cleanup(func() { s.now = origNow })

	write := func(at time.Time, deferred bool) {
		b, err := json.Marshal(map[string]gitMaintenanceReport{"demo": {At: at, Deferred: deferred}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "storage", "git.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// A fresh non-deferred report keeps the weekly delay.
	write(now.Add(-time.Hour), false)
	if d := s.gitRoundDelay(nil); d < 6*24*time.Hour {
		t.Fatalf("fresh weekly report waited only %v", d)
	}
	// The same age marked deferred is due after the short backoff.
	write(now.Add(-time.Hour), true)
	if d := s.gitRoundDelay(nil); d != 0 {
		t.Fatalf("deferred report past the short backoff not due: %v", d)
	}
	// Freshly deferred: the remaining short backoff, never a week.
	write(now.Add(-time.Minute), true)
	if d := s.gitRoundDelay(nil); d <= 0 || d > gitDeferredRetry {
		t.Fatalf("fresh deferred report delay %v is not the short backoff", d)
	}
}
