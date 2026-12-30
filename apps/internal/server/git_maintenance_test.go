package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// gitReport reads the maintenance report the server wrote for the named
// project and fails when the report is missing or unreadable.
func gitReport(t *testing.T, root, name string) gitMaintenanceReport {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "storage", "git.json"))
	if err != nil {
		t.Fatalf("read git.json: %v", err)
	}
	var all map[string]gitMaintenanceReport
	if err := json.Unmarshal(data, &all); err != nil {
		t.Fatalf("decode git.json: %v", err)
	}
	rep, ok := all[name]
	if !ok {
		t.Fatalf("git.json has no entry for %q: %s", name, data)
	}
	return rep
}

// deliverMerged runs a real claim/finish cycle so the decision ref carries
// an actually merged delivery on the claimed branch, fast-forwards the
// baseline to the delivered commit exactly as the real merge flow does,
// then returns the branch name and the exact tip that was delivered.
func deliverMerged(t *testing.T, s *Server, f *fixture) (string, string) {
	t.Helper()
	j, r := ready(t, s)
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if !f.pr.Merged {
		t.Fatal("fixture did not record the merge")
	}
	// The delivery is only real once the commit is reachable from the
	// baseline; simulate the confirmed merge on main.
	gitTest(t, j.Project.Path, "update-ref", "refs/heads/"+j.Project.Base, r.Head)
	return j.Branch, r.Head
}

// TestGitMaintenanceDeletesConfirmedDeliveredBranch proves the one safe
// removal: a merged delivery record whose branch tip still matches
// exactly, whose commit the baseline really carries, is CAS-deleted while
// the decision ref and every other ref stay untouched.
func TestGitMaintenanceDeletesConfirmedDeliveredBranch(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	branchName, head := deliverMerged(t, s, f)

	s.maintainGitRound(ctx)

	out, err := git(ctx, proj.Path, nil, "for-each-ref", "refs/heads/"+branchName)
	if err != nil {
		t.Fatal(err)
	}
	if out != "" {
		t.Fatalf("confirmed delivered branch %q still exists", branchName)
	}
	// The decision evidence itself must survive the cleanup.
	d, err := readDecision(ctx, proj, "opaque")
	if err != nil || d.revision == "" {
		t.Fatalf("decision ref lost: %+v %v", d, err)
	}
	// The delivered commit stays reachable from the advanced baseline.
	if _, err := git(ctx, proj.Path, nil, "merge-base", "--is-ancestor", head, "refs/heads/main"); err != nil {
		t.Fatalf("delivered commit unreachable from baseline: %v", err)
	}
	// The base branch and its history stay intact.
	base, err := git(ctx, proj.Path, nil, "rev-parse", "refs/heads/main")
	if err != nil || base == "" {
		t.Fatalf("base branch lost: %q %v", base, err)
	}

	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 0 {
		t.Fatalf("unexpected failures: %+v", rep)
	}
	// A reference removal frees nothing measurable; the field must exist
	// in the JSON contract and be exactly null — never absent, never zero.
	var raw map[string]json.RawMessage
	data, err := os.ReadFile(filepath.Join(root, "storage", "git.json"))
	if err != nil {
		t.Fatal(err)
	}
	if json.Unmarshal(data, &raw) != nil || raw["demo"] == nil {
		t.Fatalf("report missing: %s", data)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw["demo"], &fields) != nil {
		t.Fatalf("report entry unreadable: %s", raw["demo"])
	}
	fb, ok := fields["freed_bytes"]
	if !ok {
		t.Fatalf("freed_bytes key missing: %s", raw["demo"])
	}
	if strings.TrimSpace(string(fb)) != "null" {
		t.Fatalf("freed_bytes must be null for a reference-only round: %s", fb)
	}
	if rep.ReclaimableBytes != nil {
		// No reclaimable estimate was measured; the contract is null.
		t.Fatalf("reclaimable_bytes must stay unknown: %+v", *rep.ReclaimableBytes)
	}
	if rep.Reason == "" {
		t.Fatal("reason must always be reported")
	}
	if rep.At.IsZero() || time.Since(rep.At) > time.Minute {
		t.Fatalf("report timestamp not recent: %+v", rep)
	}
}

// TestGitMaintenanceBudgetBounded proves the per-project operation window
// can never exceed the 90-second maintenance TTL.
func TestGitMaintenanceBudgetBounded(t *testing.T) {
	t.Parallel()
	if gitProjectBudget > 90*time.Second {
		t.Fatalf("project budget %v exceeds the 90s TTL", gitProjectBudget)
	}
}

// TestGitMaintenanceKeepsHeldBranchReferences proves any other decision
// record that still references a branch — a spec branch binding, a partial
// marker, a merge-lane slot, a backoff wait or a pending stage — keeps the
// branch even though a delivered record with the same tip exists.
func TestGitMaintenanceKeepsHeldBranchReferences(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	branchName, head := deliverMerged(t, s, f)

	// A second, still-open record binds the same branch through d.Branch.
	held := decision{Hold: "open", Branch: branchName}
	if err := held.save(ctx, proj, "held"); err != nil {
		t.Fatal(err)
	}
	// A lane slot on another issue names the same branch for the queue.
	laned := decision{Hold: "closed", Lane: &laneSlot{Stage: "verify", Issue: "lane-issue", Branch: branchName, Head: head}}
	if err := laned.save(ctx, proj, "lane-issue"); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(ctx)

	out, err := git(ctx, proj.Path, nil, "for-each-ref", "refs/heads/"+branchName)
	if err != nil || out == "" {
		t.Fatalf("branch referenced by live records deleted: %q %v", out, err)
	}
	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 0 {
		t.Fatalf("keeping a held branch is not a failure: %+v", rep)
	}
	if !strings.Contains(rep.Reason, branchName) {
		t.Fatalf("reason must name the kept branch: %q", rep.Reason)
	}
}

// TestGitMaintenanceBaseMustBeDeliveredSHA proves the recorded PR.Base is
// a baseline commit SHA, not a branch name: a record whose base is a
// branch name, or a SHA outside the repository, proves nothing and the
// branch is kept.
func TestGitMaintenanceBaseMustBeDeliveredSHA(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	_, head := deliverMerged(t, s, f)

	for _, tc := range []struct{ name, base string }{
		{"branch name base", "main"},
		{"foreign sha base", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
	} {
		br := branch("basecase-" + tc.name)
		tip := gitTest(t, proj.Path, "commit-tree", "HEAD^{tree}", "-p", head, "-m", tc.name)
		gitTest(t, proj.Path, "update-ref", "refs/heads/"+br, tip)
		d := decision{Hold: "closed", Delivery: &delivery{Issue: "basecase-" + tc.name, PR: p.PR{Branch: br, Head: tip, Base: tc.base, Merged: true}}}
		if err := d.save(ctx, proj, "basecase-"+tc.name); err != nil {
			t.Fatal(err)
		}
	}

	s.maintainGitRound(ctx)

	for _, id := range []string{"basecase-branch name base", "basecase-foreign sha base"} {
		ref := "refs/heads/" + branch(id)
		out, err := git(ctx, proj.Path, nil, "for-each-ref", ref)
		if err != nil || out == "" {
			t.Fatalf("branch with unverifiable base deleted (%s): %q %v", id, out, err)
		}
	}
	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 0 {
		t.Fatalf("uncertainty is not a failure: %+v", rep)
	}
	_ = f
}

// TestGitMaintenanceGithubBaselineFromOrigin proves a hosted project's
// protected baseline is the existing remote-tracking ref
// refs/remotes/origin/<base>, read without fetching: a delivered branch
// merged into it is removed while the local base ref stays untouched.
func TestGitMaintenanceGithubBaselineFromOrigin(t *testing.T) {
	t.Parallel()
	repo := testRepo(t)
	proj := p.Project{Name: "demo", Kind: "github", Path: repo, Base: "main"}
	root := t.TempDir()
	f := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: seed.base}
	s, err := New(root, []p.Project{proj}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if !f.pr.Merged {
		t.Fatal("fixture did not record the merge")
	}
	// The merge landed on the hosted baseline: the remote-tracking ref
	// carries it; the local base branch stays behind and must not move.
	gitTest(t, repo, "update-ref", "refs/remotes/origin/main", r.Head)
	localBefore := gitTest(t, repo, "rev-parse", "refs/heads/main")

	s.maintainGitRound(ctx)

	out, err := git(ctx, repo, nil, "for-each-ref", "refs/heads/"+j.Branch)
	if err != nil || out != "" {
		t.Fatalf("delivered branch kept against the origin baseline: %q %v", out, err)
	}
	if got := gitTest(t, repo, "rev-parse", "refs/heads/main"); got != localBefore {
		t.Fatalf("maintenance moved the local base ref: %s -> %s", localBefore, got)
	}
	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 0 {
		t.Fatalf("unexpected failures: %+v", rep)
	}
}

// TestGitMaintenanceKeepsSymbolicRefTargets proves a branch that a
// symbolic branch ref resolves to is never deleted, and the symbolic ref
// itself survives untouched.
func TestGitMaintenanceKeepsSymbolicRefTargets(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	branchName, _ := deliverMerged(t, s, f)

	gitTest(t, proj.Path, "symbolic-ref", "refs/heads/alias", "refs/heads/"+branchName)

	s.maintainGitRound(ctx)

	if got := gitTest(t, proj.Path, "symbolic-ref", "refs/heads/alias"); got != "refs/heads/"+branchName {
		t.Fatalf("symbolic ref damaged: %q", got)
	}
	out, err := git(ctx, proj.Path, nil, "for-each-ref", "refs/heads/"+branchName)
	if err != nil || out == "" {
		t.Fatalf("symbolic-ref target deleted: %q %v", out, err)
	}
	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 0 {
		t.Fatalf("protection is not a failure: %+v", rep)
	}
}

// TestGitMaintenanceLockFilesStopTheRound proves a real Git lock file —
// index.lock or packed-refs.lock — stops every mutation for the round and
// counts a failure with a redacted reason.
func TestGitMaintenanceLockFilesStopTheRound(t *testing.T) {
	t.Parallel()
	for _, lock := range []string{"index.lock", "packed-refs.lock"} {
		s, f, proj, root := setup(t, false)
		ctx := t.Context()
		branchName, _ := deliverMerged(t, s, f)
		gitDir, err := git(ctx, proj.Path, nil, "rev-parse", "--absolute-git-dir")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gitDir, lock), []byte("pid\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		s.maintainGitRound(ctx)

		out, err := git(ctx, proj.Path, nil, "for-each-ref", "refs/heads/"+branchName)
		if err != nil || out == "" {
			t.Fatalf("branch touched under %s: %q %v", lock, out, err)
		}
		rep := gitReport(t, root, "demo")
		if rep.ConsecutiveFailures != 1 {
			t.Fatalf("%s: lock round not counted as a failure: %+v", lock, rep)
		}
		if strings.Contains(rep.Reason, proj.Path) {
			t.Fatalf("reason leaks paths: %q", rep.Reason)
		}
	}
}

// TestGitMaintenanceActiveLeaseSkipsCommitGraph proves an active lease
// skips every mutation including the commit-graph build: no commit-graph
// file appears while the lease is live.
func TestGitMaintenanceActiveLeaseSkipsCommitGraph(t *testing.T) {
	t.Parallel()
	s, f, proj, _ := setup(t, false)
	ctx := t.Context()
	deliverMerged(t, s, f)
	s.leases.Lock()
	s.active["lease"] = &lease{Job: p.Job{Project: p.Project{Name: proj.Name}, Claim: "lease"}, Until: s.now().Add(time.Hour)}
	s.leases.Unlock()

	s.maintainGitRound(ctx)

	gitDir, err := git(ctx, proj.Path, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		t.Fatal(err)
	}
	for _, cg := range []string{"objects/info/commit-graph", "objects/info/commit-graphs"} {
		if _, err := os.Stat(filepath.Join(gitDir, cg)); err == nil {
			t.Fatalf("commit-graph built while a lease was active: %s", cg)
		}
	}
}

// TestGitMaintenanceKeepsProtectedBranches proves the critical edge: every
// branch without exact delivered evidence survives — an advanced tip, a
// user branch, a record naming another issue's branch, a record with a
// foreign base, and a record stored under the wrong decision ref.
func TestGitMaintenanceKeepsProtectedBranches(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	branchName, head := deliverMerged(t, s, f)

	// Advance the branch past its delivered tip: the evidence no longer
	// matches and the branch must be kept.
	moved := gitTest(t, proj.Path, "commit-tree", "HEAD^{tree}", "-p", head, "-m", "moved on")
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+branchName, moved)

	// A user branch and the base are never candidates, and their names
	// must never appear in the report.
	gitTest(t, proj.Path, "update-ref", "refs/heads/feature", head)

	// A record whose branch is not the one its issue derives to proves
	// nothing. The commit is merged into main, so only the broken record
	// keeps this branch alive — exactly the uncertainty to keep.
	misBound := branch("misbound")
	tip2 := gitTest(t, proj.Path, "commit-tree", "HEAD^{tree}", "-p", head, "-m", "misbound")
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+misBound, tip2)
	d := decision{Hold: "closed", Delivery: &delivery{Issue: "misbound", PR: p.PR{Branch: branchName, Head: tip2, Base: "main", Merged: true}}}
	if err := d.save(ctx, proj, "misbound"); err != nil {
		t.Fatal(err)
	}

	// A record with a base that is not this project's baseline proves
	// nothing either.
	other := branch("otherbase")
	tip3 := gitTest(t, proj.Path, "commit-tree", "HEAD^{tree}", "-p", head, "-m", "otherbase")
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+other, tip3)
	d2 := decision{Hold: "closed", Delivery: &delivery{Issue: "otherbase", PR: p.PR{Branch: other, Head: tip3, Base: "elsewhere", Merged: true}}}
	if err := d2.save(ctx, proj, "otherbase"); err != nil {
		t.Fatal(err)
	}

	// A record stored under a ref its own issue does not name is forged
	// evidence: the recorded issue's derived branch must not be deleted.
	orphan := branch("orphan")
	tip4 := gitTest(t, proj.Path, "commit-tree", "HEAD^{tree}", "-p", head, "-m", "orphan")
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+orphan, tip4)
	d3 := decision{Hold: "closed", Delivery: &delivery{Issue: "elsewhere", PR: p.PR{Branch: orphan, Head: tip4, Base: "main", Merged: true}}}
	if err := d3.save(ctx, proj, "orphan"); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(ctx)

	for _, ref := range []string{"refs/heads/" + branchName, "refs/heads/feature", "refs/heads/main", "refs/heads/" + misBound, "refs/heads/" + other, "refs/heads/" + orphan} {
		out, err := git(ctx, proj.Path, nil, "for-each-ref", ref)
		if err != nil || out == "" {
			t.Fatalf("protected ref %s lost: %q %v", ref, out, err)
		}
	}
	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 0 {
		t.Fatalf("protection is not a failure: %+v", rep)
	}
	if !strings.Contains(rep.Reason, branchName) {
		t.Fatalf("reason must name the derived kept branch: %q", rep.Reason)
	}
	if strings.Contains(rep.Reason, "feature") {
		t.Fatalf("reason leaks private branch names: %q", rep.Reason)
	}
}

// TestGitMaintenanceKeepsUnmergedTip proves a delivered-looking record
// whose commit never reached the baseline — the merge never landed, the
// baseline was reset, or the branch advanced — keeps the branch.
func TestGitMaintenanceKeepsUnmergedTip(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	branchName, head := deliverMerged(t, s, f)

	// The merge was recorded but the baseline later reset below the
	// delivered commit: the merge is no longer confirmed anywhere.
	gitTest(t, proj.Path, "update-ref", "refs/heads/main", seed.base)

	s.maintainGitRound(ctx)

	out, err := git(ctx, proj.Path, nil, "for-each-ref", "refs/heads/"+branchName)
	if err != nil || out == "" {
		t.Fatalf("unmerged delivered branch deleted: %q %v", out, err)
	}
	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 0 {
		t.Fatalf("uncertainty is not a failure: %+v", rep)
	}
	if !strings.Contains(rep.Reason, "baseline") {
		t.Fatalf("reason must give the category: %q", rep.Reason)
	}
	_ = head
}

// TestGitMaintenanceKeepsPendingDelivery proves an unmerged delivery on a
// branch — still waiting for publish, approval, review or merge — keeps
// the branch alive even though its tip matches the record.
func TestGitMaintenanceKeepsPendingDelivery(t *testing.T) {
	t.Parallel()
	s, _, proj, root := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	d, err := readDecision(ctx, proj, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	d.Delivery = &delivery{Issue: j.Issue.ID, Policy: policy(proj),
		PR: p.PR{Branch: j.Branch, Head: r.Head, Base: j.Base}, Pending: "publish"}
	if err := d.save(ctx, proj, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	// Expire the claim's lease so the round is not short-circuited by the
	// active-lease deferral: only then does this test actually verify the
	// pending delivery holds the branch, not an active lease that would
	// keep everything anyway.
	s.leases.Lock()
	for _, l := range s.active {
		l.Until = s.now().Add(-time.Minute)
	}
	s.leases.Unlock()

	s.maintainGitRound(ctx)

	out, err := git(ctx, proj.Path, nil, "for-each-ref", "refs/heads/"+j.Branch)
	if err != nil || out == "" {
		t.Fatalf("pending-delivery branch deleted: %q %v", out, err)
	}
	rep := gitReport(t, root, "demo")
	if !strings.Contains(rep.Reason, j.Branch) {
		t.Fatalf("reason must name the kept branch: %q", rep.Reason)
	}
}

// TestGitMaintenanceKeepsCheckedOutBranch proves a branch checked out in
// any worktree is never deleted even with perfect delivered evidence.
func TestGitMaintenanceKeepsCheckedOutBranch(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	branchName, _ := deliverMerged(t, s, f)

	wt := filepath.Join(t.TempDir(), "live-wt")
	gitTest(t, proj.Path, "worktree", "add", wt, branchName)

	s.maintainGitRound(ctx)

	out, err := git(ctx, proj.Path, nil, "for-each-ref", "refs/heads/"+branchName)
	if err != nil || out == "" {
		t.Fatalf("checked-out delivered branch deleted: %q %v", out, err)
	}
	rep := gitReport(t, root, "demo")
	if !strings.Contains(rep.Reason, branchName) {
		t.Fatalf("reason must name the kept branch: %q", rep.Reason)
	}
}

// TestGitMaintenanceActiveLeaseDefersMutations proves a live lease on the
// project's own issue shields that issue's stale integrate registration
// and its own branch, while the round still reads and reports, and the
// deferred round is marked for a short-backoff re-run rather than a spent
// weekly cycle (#1127).
func TestGitMaintenanceActiveLeaseDefersMutations(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	branchName, head := deliverMerged(t, s, f)

	runtime := t.TempDir()
	claim := claimHex(t, "lease")
	stale := registerIntegrateWorktree(t, proj.Path, runtime, claim, head)
	writeOrigin(t, s, claim, proj.Name, "opaque")
	if err := os.RemoveAll(stale); err != nil {
		t.Fatal(err)
	}
	// A live lease exists for the delivered issue itself: the vanished
	// worktree could belong to it, so its registration and its own branch
	// must defer while the round still reports the deferral.
	s.leases.Lock()
	s.active["manual-lease"] = &lease{Job: p.Job{Project: p.Project{Name: proj.Name}, Issue: p.Issue{ID: "opaque"}, Branch: branchName, Claim: "manual-lease"}, Until: s.now().Add(time.Hour)}
	s.leases.Unlock()

	s.maintainGitRound(ctx)

	out, err := git(ctx, proj.Path, nil, "for-each-ref", "refs/heads/"+branchName)
	if err != nil || out == "" {
		t.Fatalf("delivered branch deleted while its own lease is active: %q %v", out, err)
	}
	wts, err := git(ctx, proj.Path, nil, "worktree", "list", "--porcelain")
	if err != nil || !strings.Contains(wts, claim) {
		t.Fatalf("stale registration removed while its issue's lease is active:\n%s %v", wts, err)
	}
	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 0 {
		t.Fatalf("deferral is not a failure: %+v", rep)
	}
	if !strings.Contains(rep.Reason, "active lease") {
		t.Fatalf("reason must report the deferral: %q", rep.Reason)
	}
	if !rep.Deferred {
		t.Fatalf("a lease-deferred round must be marked for a short re-run: %+v", rep)
	}
}

// TestGitMaintenanceActiveLeaseKeepsOtherBranchesReclaiming proves an
// active lease on one issue never shields unrelated delivered history:
// the round still removes a delivered branch no live lease names, keeps
// the branch the lease is working on, defers the project-wide
// commit-graph build, and marks the round deferred for a short re-run.
func TestGitMaintenanceActiveLeaseKeepsOtherBranchesReclaiming(t *testing.T) {
	t.Parallel()
	s, _, proj, root := setup(t, false)
	ctx := t.Context()
	// An unrelated delivered branch: a closed, fully delivered record
	// on another issue whose tip sits on the protected baseline.
	other := branch("older")
	s.mkBranch(t, proj, other)
	delivered := decision{Hold: "closed", Delivery: &delivery{Issue: "older", Policy: policy(proj),
		PR: p.PR{Branch: other, Head: seed.base, Base: seed.base, BaseBranch: proj.Base, Merged: true}}}
	if err := delivered.save(ctx, proj, "older"); err != nil {
		t.Fatal(err)
	}
	// The live lease's own issue and branch.
	live := branch("live")
	s.mkBranch(t, proj, live)
	liveDecision := decision{Hold: "closed", Delivery: &delivery{Issue: "live", Policy: policy(proj),
		PR: p.PR{Branch: live, Head: seed.base, Base: seed.base, BaseBranch: proj.Base, Merged: true}}}
	if err := liveDecision.save(ctx, proj, "live"); err != nil {
		t.Fatal(err)
	}
	s.leases.Lock()
	s.active["lease-live"] = &lease{Job: p.Job{Project: proj, Issue: p.Issue{ID: "live"}, Branch: live, Claim: "lease-live"}, Until: s.now().Add(time.Hour)}
	s.leases.Unlock()

	s.maintainGitRound(ctx)

	if out, err := git(ctx, proj.Path, nil, "for-each-ref", "refs/heads/"+other); err != nil || out != "" {
		t.Fatalf("unrelated delivered branch kept while another issue's lease is live: %q %v", out, err)
	}
	// Assert the leased branch was kept for the lease reason, not for a
	// prior protection that happens to come earlier in the note order.
	if out, err := git(ctx, proj.Path, nil, "for-each-ref", "refs/heads/"+live); err != nil || out == "" {
		t.Fatalf("the active lease's own branch was removed: %q %v", out, err)
	}
	rep := gitReport(t, root, "demo")
	if !strings.Contains(rep.Reason, "kept "+live+": active lease") {
		t.Fatalf("lease branch must be kept with the lease reason: %q", rep.Reason)
	}
	if rep.ConsecutiveFailures != 0 {
		t.Fatalf("protection and deferral are not failures: %+v", rep)
	}
	if !rep.Deferred {
		t.Fatalf("round with a live lease must be marked deferred even after reclaiming other branches: %+v", rep)
	}
	gitDir, err := git(ctx, proj.Path, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		t.Fatal(err)
	}
	for _, cg := range []string{"objects/info/commit-graph", "objects/info/commit-graphs"} {
		if _, err := os.Stat(filepath.Join(gitDir, cg)); err == nil {
			t.Fatalf("commit-graph built while a lease was active: %s", cg)
		}
	}
}

// mkBranch creates a local task branch at the protected baseline tip so a
// delivered record for it is both at its recorded head and on the baseline.
func (s *Server) mkBranch(t *testing.T, proj p.Project, name string) {
	t.Helper()
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+name, seed.base)
}

// TestGitMaintenanceDeferredRoundRerunsAfterShortBackoff proves a round
// a live lease deferred is re-run after the short gitDeferredRetry
// backoff instead of waiting the weekly interval, and once the project is
// idle the deferred commit-graph step completes and the report is fresh.
func TestGitMaintenanceDeferredRoundRerunsAfterShortBackoff(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	branchName, _ := deliverMerged(t, s, f)
	s.leases.Lock()
	s.active["manual-lease"] = &lease{Job: p.Job{Project: proj, Issue: p.Issue{ID: "opaque"}, Claim: "manual-lease"}, Until: s.now().Add(time.Hour)}
	s.leases.Unlock()
	s.maintainGitRound(ctx)
	if rep := gitReport(t, root, "demo"); !rep.Deferred {
		t.Fatalf("deferred round not marked: %+v", rep)
	}
	// While the deferred report is fresh the scheduler waits the short
	// backoff, not a week.
	origNow := s.now
	now := time.Now()
	s.now = func() time.Time { return now }
	t.Cleanup(func() { s.now = origNow })
	if d := s.gitRoundDelay(nil); d <= 0 || d > gitDeferredRetry+time.Second {
		t.Fatalf("deferred round delay %v is not the short backoff", d)
	}
	// Past the backoff the deferred round is due again even though the
	// weekly interval has not elapsed.
	late := now.Add(gitDeferredRetry + time.Second)
	s.now = func() time.Time { return late }
	due := s.gitRoundDelay(nil)
	if due != 0 {
		t.Fatalf("deferred round not due after the short backoff: %v", due)
	}
	// Lease gone: the re-run completes the deferred commit-graph step.
	s.leases.Lock()
	delete(s.active, "manual-lease")
	s.leases.Unlock()
	s.now = origNow
	s.maintainGitRound(t.Context())
	rep := gitReport(t, root, "demo")
	if rep.Deferred {
		t.Fatalf("idle re-run still deferred: %+v", rep)
	}
	if rep.ConsecutiveFailures != 0 {
		t.Fatalf("idle re-run failed: %+v", rep)
	}
	gitDir, err := git(t.Context(), proj.Path, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(gitDir, "objects", "info", "commit-graph")); err != nil {
		if _, err2 := os.Stat(filepath.Join(gitDir, "objects", "info", "commit-graphs")); err2 != nil {
			t.Fatalf("deferred commit-graph never completed on the idle re-run: %v / %v", err, err2)
		}
	}
	_ = branchName
}

// TestGitMaintenanceDeferredProjectNotMaskedByLaterReport proves the
// schedule is per project: a deferred project stays due after the short
// backoff even when another project's completed report carries a later
// timestamp, and the short retry runs only the deferred project — the
// unrelated project keeps its previous report and is not re-run early.
func TestGitMaintenanceDeferredProjectNotMaskedByLaterReport(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	one := p.Project{Name: "one", Kind: "local", Path: testRepo(t), Base: "main"}
	two := p.Project{Name: "two", Kind: "local", Path: testRepo(t), Base: "main"}
	s, err := New(root, []p.Project{one, two}, map[string]p.Host{
		"one": &fixture{issues: []p.Issue{{ID: "a", Title: "work", Body: "goal"}}, base: seed.base},
		"two": &fixture{issues: []p.Issue{{ID: "b", Title: "work", Body: "goal"}}, base: seed.base},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "storage"), 0o700); err != nil {
		t.Fatal(err)
	}
	origNow := s.now
	now := time.Now()
	s.now = func() time.Time { return now }
	t.Cleanup(func() { s.now = origNow })
	// one: deferred just before now; two: completed at a later timestamp.
	seedReports := map[string]gitMaintenanceReport{
		"one": {At: now.Add(-time.Minute), Deferred: true, Reason: "active lease: commit-graph deferred"},
		"two": {At: now.Add(4 * time.Minute), Reason: "kept"},
	}
	if err := s.atomicWrite(filepath.Join(root, "storage", "git.json"), seedReports); err != nil {
		t.Fatal(err)
	}
	// Before the short backoff the deferred project is not due, and the
	// later completed report must not push it to the weekly interval.
	if d := s.gitRoundDelay(nil); d <= 0 || d > gitDeferredRetry {
		t.Fatalf("deferred project masked by a later report: delay %v", d)
	}
	// Past the short backoff it is due even though the other project's
	// report is newer.
	late := now.Add(gitDeferredRetry + time.Second)
	s.now = func() time.Time { return late }
	if d := s.gitRoundDelay(nil); d != 0 {
		t.Fatalf("deferred project not due after the short backoff: %v", d)
	}
	// The short retry runs only the due project; the unrelated project's
	// report is carried forward untouched (no expensive idle steps).
	ran, written := s.maintainGitDue(t.Context(), nil)
	if !written || len(ran) != 1 || ran[0] != "one" {
		t.Fatalf("short retry ran %v (written=%v), want only the deferred project", ran, written)
	}
	data, err := os.ReadFile(filepath.Join(root, "storage", "git.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]gitMaintenanceReport
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if !got["two"].At.Equal(seedReports["two"].At) || got["two"].Reason != seedReports["two"].Reason {
		t.Fatalf("unrelated project was re-run by the short retry: %+v", got["two"])
	}
	if got["one"].Deferred {
		t.Fatalf("deferred project still deferred on its retry: %+v", got["one"])
	}
}

// TestGitMaintenanceActiveLeaseDefersRegistrationIdleOnly proves stale
// integrate registration removal stays project-idle-only: any live lease
// on the project keeps every registration, and the deferred round's
// short backoff re-runs the removal once the project is idle (#1127).
func TestGitMaintenanceActiveLeaseDefersRegistrationIdleOnly(t *testing.T) {
	t.Parallel()
	s, _, proj, root := setup(t, false)
	ctx := t.Context()
	claim := claimHex(t, "unrelated")
	other := branch("older")
	s.mkBranch(t, proj, other)
	delivered := decision{Hold: "closed", Delivery: &delivery{Issue: "older", Policy: policy(proj),
		PR: p.PR{Branch: other, Head: seed.base, Base: seed.base, BaseBranch: proj.Base, Merged: true}}}
	if err := delivered.save(ctx, proj, "older"); err != nil {
		t.Fatal(err)
	}
	runtime := t.TempDir()
	stale := registerIntegrateWorktree(t, proj.Path, runtime, claim, seed.base)
	writeOrigin(t, s, claim, proj.Name, "older")
	if err := os.RemoveAll(stale); err != nil {
		t.Fatal(err)
	}
	s.leases.Lock()
	s.active["lease-other"] = &lease{Job: p.Job{Project: proj, Issue: p.Issue{ID: "busy"}, Branch: branch("busy"), Claim: "lease-other"}, Until: s.now().Add(time.Hour)}
	s.leases.Unlock()

	s.maintainGitRound(ctx)

	wts, err := git(ctx, proj.Path, nil, "worktree", "list", "--porcelain")
	if err != nil || !strings.Contains(wts, claim) {
		t.Fatalf("stale registration removed while the project holds a live lease:\n%s %v", wts, err)
	}
	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 0 || !rep.Deferred {
		t.Fatalf("deferred round must be marked for a short idle re-run, not a failure: %+v", rep)
	}

	// The idle follow-up: the lease is gone, the short-backoff re-run
	// completes the deferred registration removal.
	s.leases.Lock()
	delete(s.active, "lease-other")
	s.leases.Unlock()
	rep.At = rep.At.Add(-gitDeferredRetry - time.Minute)
	if err := s.atomicWrite(filepath.Join(root, "storage", "git.json"), map[string]gitMaintenanceReport{"demo": rep}); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(ctx)

	wts, err = git(ctx, proj.Path, nil, "worktree", "list", "--porcelain")
	if err != nil || strings.Contains(wts, claim) {
		t.Fatalf("idle follow-up did not remove the stale registration:\n%s %v", wts, err)
	}
	rep = gitReport(t, root, "demo")
	if rep.Deferred || rep.ConsecutiveFailures != 0 {
		t.Fatalf("idle follow-up must complete the round cleanly: %+v", rep)
	}
}

// TestGitMaintenanceCommitGraphNoPrune proves the only object work is a
// commit-graph build with gc.auto disabled: an unreferenced object
// survives, a shared clone still reads the repository, and a fresh Server
// on the same root restores approvals and the queue from the decision
// refs the round preserved.
func TestGitMaintenanceCommitGraphNoPrune(t *testing.T) {
	t.Parallel()
	repo := testRepo(t)
	proj := p.Project{Name: "demo", Kind: "local", Path: repo, Base: "main"}
	// The queued issue exists before the round, so a restart can really
	// re-claim it from the surviving lane record.
	f := &fixture{issues: []p.Issue{
		{ID: "opaque", Title: "work", Body: "goal"},
		{ID: "queued", Title: "queue work", Body: "queued goal"},
	}, base: seed.base}
	root := t.TempDir()
	s, err := New(root, []p.Project{proj}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	branchName, _ := deliverMerged(t, s, f)

	// An unreferenced object must survive any maintenance.
	loose := gitTest(t, proj.Path, "hash-object", "-w", "--stdin")

	// The parked merge-queue record exists before the round, so the
	// round must preserve it and the restart can really Claim from it.
	laneTip := gitTest(t, proj.Path, "commit-tree", "HEAD^{tree}", "-p", seed.base, "-m", "queued")
	laneBranch := branch("queued")
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+laneBranch, laneTip)
	ld := decision{Hold: "parked", Lane: &laneSlot{Stage: "verify", Issue: "queued", Branch: laneBranch, Head: laneTip}}
	if err := ld.save(ctx, proj, "queued"); err != nil {
		t.Fatal(err)
	}
	// A shared clone created before the round still reads the full
	// delivered history afterwards.
	shared := filepath.Join(t.TempDir(), "shared")
	gitTest(t, "", "clone", "--shared", "--local", proj.Path, shared)

	s.maintainGitRound(ctx)

	// The delivered branch is gone, but every object is intact.
	if _, err := git(ctx, proj.Path, nil, "cat-file", "-e", loose); err != nil {
		t.Fatalf("unreferenced object pruned: %v", err)
	}
	gitDir, err := git(ctx, proj.Path, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		t.Fatal(err)
	}
	// The commit-graph lives under objects/info/commit-graph or the
	// commit-graphs chain directory, depending on the Git version.
	cg := filepath.Join(gitDir, "objects", "info", "commit-graph")
	if _, err := os.Stat(cg); err != nil {
		if _, err2 := os.Stat(filepath.Join(gitDir, "objects", "info", "commit-graphs")); err2 != nil {
			t.Fatalf("commit-graph task did not run: %v / %v", err, err2)
		}
	}
	if out := gitTest(t, shared, "log", "--oneline", "main"); out == "" {
		t.Fatal("shared clone lost history")
	}
	// A restarted Server restores the real approval and merge-queue records
	// from the surviving decision refs alone — not just claim eligibility.
	restarted, err := New(root, []p.Project{proj}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	rp := restarted.projects[proj.Name]
	d, err := readDecision(ctx, rp, "opaque")
	if err != nil || d.revision == "" {
		t.Fatalf("restart lost the decision record: %+v %v", d, err)
	}
	if d.Delivery == nil || !d.Delivery.PR.Merged || d.Delivery.Review.Decision != "approve" {
		t.Fatalf("restart lost the approval record: %+v", d.Delivery)
	}
	// The queue record survives the round and the restart reads the exact
	// parked candidate back.
	d2, err := readDecision(ctx, rp, "queued")
	if err != nil || d2.Lane == nil || d2.Lane.Branch != laneBranch || d2.Lane.Head != laneTip {
		t.Fatalf("restart lost the merge-queue record: %+v %v", d2.Lane, err)
	}
	if _, err := restarted.Claim(ctx); err != nil {
		t.Fatalf("restart lost claim eligibility: %v", err)
	}
	_ = branchName
}

// TestGitMaintenanceFailureThenRecovery proves the failure contract: an
// unreadable repository raises consecutive_failures with a redacted
// reason, the report is still written, and a later healthy round resets
// the count and does the deferred work.
func TestGitMaintenanceFailureThenRecovery(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	broken := t.TempDir()
	proj := p.Project{Name: "demo", Kind: "local", Path: broken, Base: "main"}
	s, err := New(root, []p.Project{proj}, map[string]p.Host{"demo": &fixture{}}, true)
	if err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(t.Context())

	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 1 {
		t.Fatalf("first failure not counted: %+v", rep)
	}
	if rep.Reason == "" {
		t.Fatal("failure reason missing")
	}
	if strings.Contains(rep.Reason, broken) {
		t.Fatalf("reason leaks paths: %q", rep.Reason)
	}

	// Recover: turn the directory into a real repository carrying a
	// confirmed delivered branch merged into the baseline, then rerun.
	gitTest(t, broken, "init", "--template=", "-b", "main")
	gitTest(t, broken, "commit", "--allow-empty", "-m", "base")
	base := gitTest(t, broken, "rev-parse", "HEAD")
	head := gitTest(t, broken, "commit-tree", "HEAD^{tree}", "-p", base, "-m", "candidate")
	branchName := branch("opaque")
	gitTest(t, broken, "update-ref", "refs/heads/"+branchName, head)
	gitTest(t, broken, "update-ref", "refs/heads/main", head)
	d := decision{Hold: "closed", Delivery: &delivery{Issue: "opaque", PR: p.PR{Branch: branchName, Head: head, Base: base, Merged: true}}}
	if err := d.save(t.Context(), proj, "opaque"); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(t.Context())

	out, err := git(t.Context(), broken, nil, "for-each-ref", "refs/heads/"+branchName)
	if err != nil || out != "" {
		t.Fatalf("delivered branch kept after recovery: %q %v", out, err)
	}
	rep = gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 0 {
		t.Fatalf("failures not reset after recovery: %+v", rep)
	}
}

// TestGitMaintenanceBusyProjectReported proves a held project lock is a
// skip, not a hazard: the report records the busy reason, the consecutive
// failure count continues from the previous report, the project's refs
// stay untouched, and a later round on the unlocked project succeeds.
func TestGitMaintenanceBusyProjectReported(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	branchName, _ := deliverMerged(t, s, f)

	lk := s.pl(proj.Name)
	lk.Lock()
	s.maintainGitRound(ctx)
	lk.Unlock()

	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 1 {
		t.Fatalf("busy round not counted: %+v", rep)
	}
	out, err := git(ctx, proj.Path, nil, "for-each-ref", "refs/heads/"+branchName)
	if err != nil || out == "" {
		t.Fatalf("branch touched while locked: %q %v", out, err)
	}

	lk.Lock()
	s.maintainGitRound(ctx)
	lk.Unlock()

	rep = gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 2 {
		t.Fatalf("second busy round not accumulated: %+v", rep)
	}

	s.maintainGitRound(ctx)
	rep = gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 0 {
		t.Fatalf("failures not reset: %+v", rep)
	}
}

// TestGitMaintenanceFailureCountPersistsRestart proves the consecutive
// failure count is carried by the report file, not process memory: a
// restarted Server continues the count.
func TestGitMaintenanceFailureCountPersistsRestart(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	broken := t.TempDir()
	proj := p.Project{Name: "demo", Kind: "local", Path: broken, Base: "main"}
	s, err := New(root, []p.Project{proj}, map[string]p.Host{"demo": &fixture{}}, true)
	if err != nil {
		t.Fatal(err)
	}
	s.maintainGitRound(t.Context())
	if rep := gitReport(t, root, "demo"); rep.ConsecutiveFailures != 1 {
		t.Fatalf("first failure not counted: %+v", rep)
	}

	// A fresh process (new Server, same root) must continue the count.
	s2, err := New(root, []p.Project{proj}, map[string]p.Host{"demo": &fixture{}}, true)
	if err != nil {
		t.Fatal(err)
	}
	s2.maintainGitRound(t.Context())
	if rep := gitReport(t, root, "demo"); rep.ConsecutiveFailures != 2 {
		t.Fatalf("failure count did not persist the restart: %+v", rep)
	}
}

// TestGitMaintenanceWeeklyScheduleNoRestartRerun proves the report file is
// the schedule state: a report younger than the interval makes MaintainGit
// wait instead of running, so a restart never re-runs a recent round.
func TestGitMaintenanceWeeklyScheduleNoRestartRerun(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	branchName, head := deliverMerged(t, s, f)

	// A fresh report: the round ran moments ago.
	s.maintainGitRound(ctx)
	fresh, err := os.ReadFile(filepath.Join(root, "storage", "git.json"))
	if err != nil {
		t.Fatal(err)
	}

	// Within the week, the scheduler must not rerun.
	go s.MaintainGit(ctx)
	time.Sleep(300 * time.Millisecond)
	cancel()

	after, err := os.ReadFile(filepath.Join(root, "storage", "git.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(fresh) {
		t.Fatalf("scheduler reran a fresh round:\nbefore %s\nafter  %s", fresh, after)
	}
	out, err := git(context.Background(), proj.Path, nil, "for-each-ref", "refs/heads/"+branchName)
	if err != nil || out != "" {
		t.Fatalf("delivered branch resurrected or re-examined wrongly: %q %v", out, err)
	}
	_ = head
}

// TestGitMaintenanceOverdueReportRuns proves a stale or missing report
// makes the scheduler run promptly, so maintenance still happens after a
// quiet week or a lost file.
func TestGitMaintenanceOverdueReportRuns(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	branchName, _ := deliverMerged(t, s, f)

	// A week-old report: overdue.
	if err := os.MkdirAll(filepath.Join(root, "storage"), 0o700); err != nil {
		t.Fatal(err)
	}
	old := map[string]gitMaintenanceReport{"demo": {At: time.Now().Add(-8 * 24 * time.Hour)}}
	if err := s.atomicWrite(filepath.Join(root, "storage", "git.json"), old); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() { s.MaintainGit(ctx); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		out, err := git(t.Context(), proj.Path, nil, "for-each-ref", "refs/heads/"+branchName)
		if err == nil && out == "" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	cancel()
	<-done

	if out, err := git(t.Context(), proj.Path, nil, "for-each-ref", "refs/heads/"+branchName); err != nil || out != "" {
		t.Fatalf("overdue round never ran: %q %v", out, err)
	}
	rep := gitReport(t, root, "demo")
	if time.Since(rep.At) > time.Minute {
		t.Fatalf("overdue round did not refresh the report: %+v", rep)
	}
}

// TestGitMaintenanceCancelledContextStopsPromptly proves a cancelled
// round context stops maintenance within the Git call budget instead of
// running unbounded work under the project lock.
func TestGitMaintenanceCancelledContextStopsPromptly(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	branchName, _ := deliverMerged(t, s, f)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	start := time.Now()
	s.maintainGitRound(ctx)
	if elapsed := time.Since(start); elapsed > 25*time.Second {
		t.Fatalf("cancelled round ran for %v", elapsed)
	}
	if out, err := git(t.Context(), proj.Path, nil, "for-each-ref", "refs/heads/"+branchName); err != nil || out == "" {
		t.Fatalf("branch removed by a cancelled round: %q %v", out, err)
	}
	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 1 {
		t.Fatalf("cancelled round not counted as a failure: %+v", rep)
	}
}

// TestGitMaintenanceMultiProjectSingleWriter proves the report is one
// top-level object keyed by project name, written atomically by the
// single server writer, containing exactly the managed projects.
func TestGitMaintenanceMultiProjectSingleWriter(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	one := p.Project{Name: "one", Kind: "local", Path: testRepo(t), Base: "main"}
	two := p.Project{Name: "two", Kind: "local", Path: testRepo(t), Base: "main"}
	s, err := New(root, []p.Project{one, two}, map[string]p.Host{
		"one": &fixture{}, "two": &fixture{},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	s.maintainGitRound(t.Context())
	data, err := os.ReadFile(filepath.Join(root, "storage", "git.json"))
	if err != nil {
		t.Fatal(err)
	}
	var all map[string]gitMaintenanceReport
	if err := json.Unmarshal(data, &all); err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all["one"].At.IsZero() || all["two"].At.IsZero() {
		t.Fatalf("unexpected report: %s", data)
	}
	if all["one"].FreedBytes != nil || all["one"].ReclaimableBytes != nil {
		t.Fatalf("no-op round must not invent byte counts: %+v", all["one"])
	}
}

// floodKeptBranches creates n delivered-looking records whose branches all
// survive the round with a unique keep note each, flooding the reason.
func floodKeptBranches(t *testing.T, ctx context.Context, proj p.Project, head string, n int) []string {
	t.Helper()
	var names []string
	for i := 0; i < n; i++ {
		id := "flood-" + strconv.Itoa(i)
		br := branch(id)
		tip := gitTest(t, proj.Path, "commit-tree", "HEAD^{tree}", "-p", head, "-m", id)
		gitTest(t, proj.Path, "update-ref", "refs/heads/"+br, tip)
		d := decision{Hold: "closed", Delivery: &delivery{Issue: id, PR: p.PR{Branch: br, Head: head, Base: "main", Merged: true}}}
		if err := d.save(ctx, proj, id); err != nil {
			t.Fatal(err)
		}
		names = append(names, br)
	}
	return names
}

// TestGitMaintenanceReasonBoundedAndSingleLine proves the report reason is
// a bounded, single-line diagnostic: many kept branches with unique names
// can never push the reason past 400 bytes, and no path or claim leaks.
func TestGitMaintenanceReasonBoundedAndSingleLine(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	_, head := deliverMerged(t, s, f)
	runtime := t.TempDir()

	floodKeptBranches(t, ctx, proj, head, 60)
	// A stale-but-uncertain registration adds its own keep notes.
	liveClaim := claimHex(t, "flood-live")
	live := registerIntegrateWorktree(t, proj.Path, runtime, liveClaim, head)
	writeOrigin(t, s, liveClaim, proj.Name, "opaque")

	s.maintainGitRound(ctx)

	rep := gitReport(t, root, "demo")
	if rep.Reason == "" {
		t.Fatal("reason missing")
	}
	if strings.Contains(rep.Reason, "\n") {
		t.Fatalf("reason must be single-line: %q", rep.Reason)
	}
	if len(rep.Reason) > 400 {
		t.Fatalf("reason exceeds 400 bytes (%d): %q", len(rep.Reason), rep.Reason)
	}
	if strings.Contains(rep.Reason, runtime) || strings.Contains(rep.Reason, root) {
		t.Fatalf("reason leaks paths: %q", rep.Reason)
	}
	if !strings.Contains(rep.Reason, "kept worktree registration") {
		t.Fatalf("reason must keep the worktree notes under the cap: %q", rep.Reason)
	}
	for _, name := range []string{live, root} {
		if strings.Contains(rep.Reason, name) {
			t.Fatalf("reason leaks %q: %q", name, rep.Reason)
		}
	}
	_ = live
}

// TestGitMaintenanceRepoLayoutRejectsFIFOCommitGraph proves repoLayout
// itself rejects a FIFO at objects/info/commit-graph: the target file must
// be a regular file or provably absent, and a named pipe is untrusted.
func TestGitMaintenanceRepoLayoutRejectsFIFOCommitGraph(t *testing.T) {
	t.Parallel()
	s, f, proj, _ := setup(t, false)
	ctx := t.Context()
	deliverMerged(t, s, f)
	gitDir, err := git(ctx, proj.Path, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		t.Fatal(err)
	}
	cg := filepath.Join(gitDir, "objects", "info", "commit-graph")
	if err := os.MkdirAll(filepath.Dir(cg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := makeSpecialFile(cg, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := repoLayout(ctx, proj); err == nil {
		t.Fatal("repoLayout accepted a FIFO at objects/info/commit-graph")
	}
}

// TestGitMaintenanceCapReasonKeepsCriticalFirstSingleLine proves capReason directly:
// ordinary keep notes that arrive first never push a later branch-moved
// note or a refusal out of the bounded reason — the refusal comes first,
// the moved-tip note survives, and every embedded CR or LF is removed.
func TestGitMaintenanceCapReasonKeepsCriticalFirstSingleLine(t *testing.T) {
	t.Parallel()
	s := &Server{}
	notes := []string{
		"kept [unnamed branch]: no confirmed delivered record",
		"kept [unnamed branch]: no confirmed delivered record",
		"kept [unnamed branch]: protected branch",
		"kept [unnamed branch]: branch moved past the delivered tip",
		"kept [unnamed branch]: reference update refused",
		"line with\r\nnewline",
	}
	got := s.capReason(notes)
	if strings.ContainsAny(got, "\r\n") {
		t.Fatalf("reason not single-line: %q", got)
	}
	if !strings.Contains(got, "refused") {
		t.Fatalf("refusal lost from the bounded reason: %q", got)
	}
	if !strings.Contains(got, "branch moved past the delivered tip") {
		t.Fatalf("moved-tip note lost from the bounded reason: %q", got)
	}
	if !strings.Contains(got, "line with newline") {
		t.Fatalf("sanitized note lost: %q", got)
	}
	refusal := strings.Index(got, "refused")
	normal := strings.Index(got, "no confirmed delivered record")
	if refusal < 0 || normal < 0 || refusal > normal {
		t.Fatalf("refusal must precede ordinary notes: %q", got)
	}
	if len(got) > gitReasonLimit {
		t.Fatalf("reason exceeds the cap (%d): %q", len(got), got)
	}
	// A flood of ordinary notes alone still cannot exceed the cap.
	var flood []string
	for i := 0; i < 200; i++ {
		flood = append(flood, fmt.Sprintf("kept branch %03d: no confirmed delivered record", i))
	}
	if got := s.capReason(flood); len(got) > gitReasonLimit {
		t.Fatalf("flooded reason exceeds the cap (%d): %q", len(got), got)
	}
	// Even after a full flood, a later branch-moved protection note, the
	// three registration-lock keeps and a refusal must all stay visible,
	// with the refusal at the very front and the lock keeps before the
	// ordinary flood.
	flood = append(flood,
		"kept worktree registration: index.lock present",
		"kept worktree registration: HEAD.lock present",
		"kept worktree registration: registration locked",
		"kept [unnamed branch]: branch moved past the delivered tip",
		"kept [unnamed branch]: reference update refused")
	got = s.capReason(flood)
	for _, lock := range []string{
		"kept worktree registration: index.lock present",
		"kept worktree registration: HEAD.lock present",
		"kept worktree registration: registration locked",
	} {
		if !strings.Contains(got, lock) {
			t.Fatalf("lock keep note lost under flood: %q", lock)
		}
	}
	if !strings.Contains(got, "branch moved past the delivered tip") {
		t.Fatalf("branch-moved note lost under flood: %q", got)
	}
	if !strings.Contains(got, "reference update refused") {
		t.Fatalf("refusal lost under flood: %q", got)
	}
	if !strings.HasPrefix(got, "kept [unnamed branch]: reference update refused") {
		t.Fatalf("refusal must open the flooded reason: %q", got)
	}
	refusal = strings.Index(got, "refused")
	lockKeep := strings.Index(got, "kept worktree registration: index.lock present")
	moved := strings.Index(got, "branch moved past the delivered tip")
	ordinary := strings.Index(got, "kept branch 000:")
	if refusal < 0 || lockKeep < 0 || moved < 0 || ordinary < 0 ||
		refusal > lockKeep || lockKeep > moved || moved > ordinary {
		t.Fatalf("order must be refusal < lock keeps < branch moved < ordinary flood: %q", got)
	}
	if len(got) > gitReasonLimit {
		t.Fatalf("flooded reason with critical notes exceeds the cap (%d): %q", len(got), got)
	}
}

// TestGitMaintenanceReasonKeepsFailureUnderFlood proves a Git refusal —
// a counted failure — survives the reason cap even when many ordinary
// keep notes flood the round, and the round still counts the failure.
func TestGitMaintenanceReasonKeepsFailureUnderFlood(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	_, head := deliverMerged(t, s, f)
	runtime := t.TempDir()

	floodKeptBranches(t, ctx, proj, head, 60)

	// A registration whose pointer names a foreign path: git refuses the
	// removal, which is a critical note that must survive the cap.
	claim, admin := staleRegistration(t, s, proj, head, "flood-refused")
	other := filepath.Join(runtime, claim, "integrate-"+hash("moved")[:6])
	adminGitdir(t, admin, filepath.Join(other, ".git")+"\n")

	s.maintainGitRound(ctx)

	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 1 {
		t.Fatalf("refusal not counted: %+v", rep)
	}
	if len(rep.Reason) > 400 {
		t.Fatalf("reason exceeds 400 bytes (%d): %q", len(rep.Reason), rep.Reason)
	}
	if !strings.Contains(rep.Reason, "refused") {
		t.Fatalf("the operation failure must survive the cap: %q", rep.Reason)
	}
}

// TestGitMaintenanceKeepsAwaitingApprovalRecord proves a decision record
// in the real approval hold state — delivery.go's Hold="approval" for a
// PR that is still unmerged — keeps the branch.
func TestGitMaintenanceKeepsAwaitingApprovalRecord(t *testing.T) {
	t.Parallel()
	s, _, proj, root := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)

	// The real pre-approval state written by delivery.go: Hold="approval"
	// on an unmerged PR.
	approved := decision{Hold: "approval",
		Delivery: &delivery{Issue: j.Issue.ID, PR: p.PR{Branch: j.Branch, Head: r.Head, Base: j.Base, Merged: false}}}
	if err := approved.save(ctx, proj, "approval"); err != nil {
		t.Fatal(err)
	}
	// Expire the claim lease so the hold check itself is what protects.
	s.leases.Lock()
	for _, l := range s.active {
		l.Until = s.now().Add(-time.Minute)
	}
	s.leases.Unlock()

	s.maintainGitRound(ctx)

	out, err := git(ctx, proj.Path, nil, "for-each-ref", "refs/heads/"+j.Branch)
	if err != nil || out == "" {
		t.Fatalf("branch held by an awaiting-approval record deleted: %q %v", out, err)
	}
	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 0 {
		t.Fatalf("protection is not a failure: %+v", rep)
	}
}

// TestGitMaintenanceDeliveredRecordStillHoldsOwnBranch proves a delivered
// record that also binds a different branch through d.Branch keeps that
// branch: a delivered record releases only the delivery PR's own branch.
func TestGitMaintenanceDeliveredRecordStillHoldsOwnBranch(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	branchName, head := deliverMerged(t, s, f)

	// A second, merged branch bound through d.Branch of the delivered record.
	other := branch("spec-bound")
	tip := gitTest(t, proj.Path, "commit-tree", "HEAD^{tree}", "-p", head, "-m", "spec work")
	gitTest(t, proj.Path, "update-ref", "refs/heads/"+other, tip)
	d, err := readDecision(ctx, proj, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	d.Branch = other
	if err := d.save(ctx, proj, "opaque"); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(ctx)

	// The delivered PR's own branch is released and removed; the other
	// branch bound through d.Branch stays.
	if out, err := git(ctx, proj.Path, nil, "for-each-ref", "refs/heads/"+branchName); err != nil || out != "" {
		t.Fatalf("delivered PR branch should still be removed: %q %v", out, err)
	}
	if out, err := git(ctx, proj.Path, nil, "for-each-ref", "refs/heads/"+other); err != nil || out == "" {
		t.Fatalf("branch bound through d.Branch deleted: %q %v", out, err)
	}
	rep := gitReport(t, root, "demo")
	if !strings.Contains(rep.Reason, other) {
		t.Fatalf("reason must name the d.Branch-kept branch: %q", rep.Reason)
	}
}

// TestGitMaintenanceUntrustedObjectLayoutStopsRound proves the commit-graph
// write path trusts the real object-store layout: objects, objects/info,
// objects/info/commit-graphs and objects/info/commit-graph are checked with
// Lstat — a symlink (dangling included) or a wrong file type is untrusted,
// the round refuses the write and every later change, counts one failure
// with a redacted reason, and never touches the link target.
func TestGitMaintenanceUntrustedObjectLayoutStopsRound(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, gitDir, ext string) error
	}{
		{"dangling info symlink", func(t *testing.T, gitDir, ext string) error {
			// Older git init may already create objects/info; move the real
			// directory aside so the dangling symlink can take its place.
			if err := os.RemoveAll(filepath.Join(gitDir, "objects", "info")); err != nil {
				return err
			}
			return os.Symlink(filepath.Join(ext, "nowhere"), filepath.Join(gitDir, "objects", "info"))
		}},
		{"symlinked pack dir", func(t *testing.T, gitDir, ext string) error {
			if err := os.MkdirAll(filepath.Join(gitDir, "objects", "info"), 0o755); err != nil {
				return err
			}
			// Older git init already creates objects/pack; move it aside.
			if err := os.RemoveAll(filepath.Join(gitDir, "objects", "pack")); err != nil {
				return err
			}
			return os.Symlink(ext, filepath.Join(gitDir, "objects", "pack"))
		}},
		{"symlinked commit-graphs dir", func(t *testing.T, gitDir, ext string) error {
			if err := os.MkdirAll(filepath.Join(gitDir, "objects", "info"), 0o755); err != nil {
				return err
			}
			return os.Symlink(ext, filepath.Join(gitDir, "objects", "info", "commit-graphs"))
		}},
		{"symlinked commit-graph file", func(t *testing.T, gitDir, ext string) error {
			if err := os.MkdirAll(filepath.Join(gitDir, "objects", "info"), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(ext, "cg"), []byte("foreign\n"), 0o600); err != nil {
				return err
			}
			return os.Symlink(filepath.Join(ext, "cg"), filepath.Join(gitDir, "objects", "info", "commit-graph"))
		}},
		{"commit-graph is a directory", func(t *testing.T, gitDir, _ string) error {
			return os.MkdirAll(filepath.Join(gitDir, "objects", "info", "commit-graph"), 0o755)
		}},
	} {
		s, f, proj, root := setup(t, false)
		ctx := t.Context()
		branchName, head := deliverMerged(t, s, f)
		gitDir, err := git(ctx, proj.Path, nil, "rev-parse", "--absolute-git-dir")
		if err != nil {
			t.Fatal(err)
		}
		ext := t.TempDir()
		if err := tc.mutate(t, gitDir, ext); err != nil {
			t.Fatal(err)
		}
		extBefore := extTree(t, ext)

		s.maintainGitRound(ctx)

		rep := gitReport(t, root, "demo")
		if rep.ConsecutiveFailures != 1 {
			t.Fatalf("%s: untrusted layout not counted as a failure: %+v", tc.name, rep)
		}
		if strings.Contains(rep.Reason, proj.Path) || strings.Contains(rep.Reason, ext) {
			t.Fatalf("%s: reason leaks paths: %q", tc.name, rep.Reason)
		}
		// The write never happened and later changes never ran: no real
		// commit-graph file was created and the delivered branch survives.
		for _, cg := range []string{"objects/info/commit-graph", "objects/info/commit-graphs"} {
			if fi, err := os.Lstat(filepath.Join(gitDir, cg)); err == nil && fi.Mode().IsRegular() {
				t.Fatalf("%s: commit-graph written despite an untrusted layout: %s", tc.name, cg)
			}
		}
		if out, err := git(ctx, proj.Path, nil, "for-each-ref", "refs/heads/"+branchName); err != nil || out == "" {
			t.Fatalf("%s: branch touched under an untrusted layout: %q %v", tc.name, out, err)
		}
		// Disable the commit-graph so the independent check reads ancestry
		// straight from the commit objects instead of the deliberately
		// corrupted commit-graph under the untrusted layout.
		if _, err := git(ctx, proj.Path, nil, "-c", "core.commitGraph=false", "merge-base", "--is-ancestor", head, "refs/heads/main"); err != nil {
			t.Fatalf("%s: baseline damaged: %v", tc.name, err)
		}
		d, err := readDecision(ctx, proj, "opaque")
		if err != nil || d.revision == "" {
			t.Fatalf("%s: decision record lost: %+v %v", tc.name, d, err)
		}
		// The symlink target gained nothing and lost nothing.
		if extAfter := extTree(t, ext); extBefore != extAfter {
			t.Fatalf("%s: external symlink target changed:\nbefore %q\nafter  %q", tc.name, extBefore, extAfter)
		}
	}
}

// extTree snapshots a directory tree as a comparable string.
func extTree(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			b.WriteString(p + " err\n")
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			b.WriteString(p + " stat err\n")
			return nil
		}
		b.WriteString(p + " " + fi.Mode().String() + "\n")
		if fi.Mode().IsRegular() {
			if data, err := os.ReadFile(p); err == nil {
				b.WriteString(strconv.Quote(string(data)) + "\n")
			}
		}
		return nil
	})
	return b.String()
}

// TestGitMaintenanceKeepsWaitingRecord proves a waiting decision record —
// no pending stage, only Delivery.PR.Branch naming the delivered task
// branch — keeps the branch.
func TestGitMaintenanceKeepsWaitingRecord(t *testing.T) {
	t.Parallel()
	s, f, proj, root := setup(t, false)
	ctx := t.Context()
	branchName, head := deliverMerged(t, s, f)

	waiting := decision{Hold: "waiting",
		Delivery: &delivery{Issue: "opaque", PR: p.PR{Branch: branchName, Head: head, Base: "main", Merged: true}}}
	if err := waiting.save(ctx, proj, "waiting"); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(ctx)

	out, err := git(ctx, proj.Path, nil, "for-each-ref", "refs/heads/"+branchName)
	if err != nil || out == "" {
		t.Fatalf("branch held by a waiting record deleted: %q %v", out, err)
	}
	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 0 {
		t.Fatalf("protection is not a failure: %+v", rep)
	}
}

// TestGitMaintenanceReportReadRejectsUntrusted proves the single report
// read mechanism is bounded, non-blocking and never follows links: a
// symlinked report, a FIFO, a symlinked storage directory and an
// oversized or corrupted file are all no trusted state — the round runs
// and the writer replaces the file, without ever reading or writing
// through the link.
func TestGitMaintenanceReportReadRejectsUntrusted(t *testing.T) {
	t.Parallel()
	// wantExternal/extPath hold the valid JSON seeded onto a symlink
	// target: the round must leave the target byte-for-byte unchanged.
	var wantExternal, extPath string
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, root string)
		report bool // whether the round must still write a real report
	}{
		{"symlinked report", func(t *testing.T, root string) {
			ext := filepath.Join(t.TempDir(), "elsewhere.json")
			// A valid report on the link target: the reader must reject the
			// link itself, not be tempted by the target's validity, and the
			// target must stay byte-for-byte unchanged through the round.
			seed, err := json.Marshal(map[string]gitMaintenanceReport{"demo": {At: time.Now(), ConsecutiveFailures: 4}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(ext, seed, 0o600); err != nil {
				t.Fatal(err)
			}
			wantExternal = string(seed)
			extPath = ext
			if err := os.MkdirAll(filepath.Join(root, "storage"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(ext, filepath.Join(root, "storage", "git.json")); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Remove(ext) })
		}, true},
		{"fifo report", func(t *testing.T, root string) {
			if err := os.MkdirAll(filepath.Join(root, "storage"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := makeSpecialFile(filepath.Join(root, "storage", "git.json"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"symlinked storage dir", func(t *testing.T, root string) {
			ext := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, "storage"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(filepath.Join(root, "storage")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(ext, filepath.Join(root, "storage")); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"oversized report", func(t *testing.T, root string) {
			if err := os.MkdirAll(filepath.Join(root, "storage"), 0o700); err != nil {
				t.Fatal(err)
			}
			// Valid JSON padded with whitespace beyond the read cap: the
			// rejection must be the size, never a decode failure.
			pad := strings.Repeat(" ", 1<<21)
			if err := os.WriteFile(filepath.Join(root, "storage", "git.json"), []byte(pad+`{"demo":{"at":"2024-01-01T00:00:00Z"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"corrupted report", func(t *testing.T, root string) {
			if err := os.MkdirAll(filepath.Join(root, "storage"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "storage", "git.json"), []byte("{{{not json"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, true},
	} {
		s, _, proj, root := setup(t, false)
		tc.mutate(t, root)

		// The read itself must be bounded and non-blocking; the whole
		// test carries the -timeout, so a hang fails loudly.
		if all := s.readGitReports(); all != nil {
			t.Fatalf("%s: untrusted report read as state: %+v", tc.name, all)
		}

		// The round still runs without hanging; when the storage path is
		// trusted, the writer replaces the file with a real report.
		s.maintainGitRound(t.Context())
		if tc.report {
			rep := gitReport(t, root, "demo")
			if rep.At.IsZero() {
				t.Fatalf("%s: round did not write a report: %+v", tc.name, rep)
			}
		}
		if extPath != "" {
			got, err := os.ReadFile(extPath)
			if err != nil {
				t.Fatalf("%s: external symlink target touched or removed: %v", tc.name, err)
			}
			if string(got) != wantExternal {
				t.Fatalf("%s: external symlink target rewritten: %q", tc.name, got)
			}
		}
		extPath, wantExternal = "", ""
		_ = proj
	}
}

// TestGitMaintenanceSymlinkedStorageExternalUntouched proves a symlinked
// storage directory is never read or written through: the external
// target stays byte-for-byte unchanged after a full round.
func TestGitMaintenanceSymlinkedStorageExternalUntouched(t *testing.T) {
	t.Parallel()
	s, _, proj, root := setup(t, false)
	ext := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(ext, 0o700); err != nil {
		t.Fatal(err)
	}
	seed := []byte("do not touch\n")
	if err := os.WriteFile(filepath.Join(ext, "git.json"), seed, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "storage")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ext, filepath.Join(root, "storage")); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(t.Context())

	got, err := os.ReadFile(filepath.Join(ext, "git.json"))
	if err != nil {
		t.Fatalf("external report touched or removed: %v", err)
	}
	if string(got) != string(seed) {
		t.Fatalf("external report rewritten through the storage symlink: %q", got)
	}
	entries, err := os.ReadDir(ext)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("external directory gained files: %d entries", len(entries))
	}
	_ = proj
}

// TestGitMaintenanceMultiProjectRestartReadsReport proves one valid
// multi-project report read survives a restart: each project continues
// its own consecutive failure count from the shared file.
func TestGitMaintenanceMultiProjectRestartReadsReport(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	broken := t.TempDir()
	one := p.Project{Name: "one", Kind: "local", Path: broken, Base: "main"}
	two := p.Project{Name: "two", Kind: "local", Path: broken, Base: "main"}
	s, err := New(root, []p.Project{one, two}, map[string]p.Host{"one": &fixture{}, "two": &fixture{}}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "storage"), 0o700); err != nil {
		t.Fatal(err)
	}
	prev := map[string]gitMaintenanceReport{
		"one": {At: time.Now(), ConsecutiveFailures: 2},
		"two": {At: time.Now(), ConsecutiveFailures: 5},
	}
	if err := s.atomicWrite(filepath.Join(root, "storage", "git.json"), prev); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(t.Context())

	data, err := os.ReadFile(filepath.Join(root, "storage", "git.json"))
	if err != nil {
		t.Fatal(err)
	}
	var all map[string]gitMaintenanceReport
	if json.Unmarshal(data, &all) != nil {
		t.Fatalf("report unreadable: %s", data)
	}
	if all["one"].ConsecutiveFailures != 3 || all["two"].ConsecutiveFailures != 6 {
		t.Fatalf("restart did not continue both counts: %s", data)
	}
}

// TestGitMaintenanceDeferredRefusedDeleteStillCountsFailure proves the
// #1127 acceptance boundary: a live lease on one issue defers the
// project-wide mutations, but when Git itself refuses the reference
// deletion of an unrelated delivered branch — through a real
// reference-transaction hook — the deferred report must record
// before+1 consecutive failures with the refusal reason retained, and
// still select the short-backoff re-run, never a clean deferral.
func TestGitMaintenanceDeferredRefusedDeleteStillCountsFailure(t *testing.T) {
	t.Parallel()
	s, _, proj, root := setup(t, false)
	ctx := t.Context()
	// An unrelated delivered branch no lease names: the round tries to
	// reclaim it even while the project is busy.
	other := branch("older")
	s.mkBranch(t, proj, other)
	delivered := decision{Hold: "closed", Delivery: &delivery{Issue: "older", Policy: policy(proj),
		PR: p.PR{Branch: other, Head: seed.base, Base: seed.base, BaseBranch: proj.Base, Merged: true}}}
	if err := delivered.save(ctx, proj, "older"); err != nil {
		t.Fatal(err)
	}
	// A live lease on a different issue: the round is deferred.
	live := branch("lively")
	s.mkBranch(t, proj, live)
	liveDecision := decision{Hold: "closed", Delivery: &delivery{Issue: "lively", Policy: policy(proj),
		PR: p.PR{Branch: live, Head: seed.base, Base: seed.base, BaseBranch: proj.Base, Merged: true}}}
	if err := liveDecision.save(ctx, proj, "lively"); err != nil {
		t.Fatal(err)
	}
	s.leases.Lock()
	s.active["lease-live"] = &lease{Job: p.Job{Project: proj, Issue: p.Issue{ID: "lively"}, Branch: live, Claim: "lease-live"}, Until: s.now().Add(time.Hour)}
	s.leases.Unlock()
	// A reference-transaction hook that refuses every reference update:
	// the CAS delete of the unrelated delivered branch really fails.
	hooks := filepath.Join(proj.Path, ".git", "refuse-hooks")
	if err := os.MkdirAll(hooks, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "reference-transaction"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, proj.Path, "config", "core.hooksPath", hooks)
	t.Cleanup(func() {
		gitTest(t, proj.Path, "config", "--unset", "core.hooksPath")
		os.RemoveAll(hooks)
	})
	// A prior failure count seeds continuity: the refused deferred round
	// must continue it, not reset it.
	if err := os.MkdirAll(filepath.Join(root, "storage"), 0o700); err != nil {
		t.Fatal(err)
	}
	prev := map[string]gitMaintenanceReport{proj.Name: {At: s.now().Add(-gitDeferredRetry - time.Minute), ConsecutiveFailures: 2}}
	prevJSON, err := json.Marshal(prev)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "storage", "git.json"), prevJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	s.maintainGitRound(ctx)

	rep := gitReport(t, root, proj.Name)
	if !rep.Deferred {
		t.Fatalf("a live lease must still mark the round deferred for a short re-run: %+v", rep)
	}
	if rep.ConsecutiveFailures != 3 {
		t.Fatalf("a refused delete inside a deferred round must record before+1: %+v", rep)
	}
	if !strings.Contains(rep.Reason, "reference update refused") {
		t.Fatalf("refusal reason lost from the deferred report: %q", rep.Reason)
	}
	// The refused branch and the leased branch both survive.
	if out, err := git(ctx, proj.Path, nil, "for-each-ref", "refs/heads/"+other); err != nil || out == "" {
		t.Fatalf("refused delete must keep the branch: %q %v", out, err)
	}
	if out, err := git(ctx, proj.Path, nil, "for-each-ref", "refs/heads/"+live); err != nil || out == "" {
		t.Fatalf("the active lease's own branch was removed: %q %v", out, err)
	}
	// The Deferred flag selects the short backoff, never the weekly cycle.
	if d := s.gitRoundDelay(nil); d <= 0 || d > gitDeferredRetry {
		t.Fatalf("deferred refused round delay %v is not the short backoff", d)
	}
}
