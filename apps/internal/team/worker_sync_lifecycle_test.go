package team

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The done path captures against the checkout's true baseline (#691): a
// synced member delivers head ^syncedBase, an unsynced member keeps the
// delegation's round base, so no existing delivery behaviour changes.
func TestCaptureBasePrefersSyncedBaseline(t *testing.T) {
	t.Parallel()
	round, synced := "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	if got := captureBaseLocked(&member{}, round); got != round {
		t.Fatalf("unsynced member: got %s, want round base %s", got, round)
	}
	if got := captureBaseLocked(&member{syncedBase: synced}, round); got != synced {
		t.Fatalf("synced member: got %s, want synced baseline %s", got, synced)
	}
	// An empty round base must not fall through to an empty capture base.
	if got := captureBaseLocked(&member{}, ""); got != "" {
		t.Fatalf("empty round base: got %q", got)
	}
}

// A worker that synced the Lead's integration and then delivered keeps its
// pre-sync local commits, carries the merged baseline, and integrates as one
// fast-forwardable candidate — the delivery contract the done path's
// syncedBase feeding must satisfy once cv_sync writes m.syncedBase.
func TestSyncedBaselineDeliveryKeepsPreSyncCommits(t *testing.T) {
	t.Parallel()
	repo := initRepoIn(t, t.TempDir())
	base := headSHA(t, repo)
	tm := &team{repo: repo, dir: t.TempDir(), branch: "clickvibe/synced", base: base}
	defer tm.cleanup(context.Background())
	ctx := t.Context()

	// The in-flight worker stands on the old baseline and commits locally.
	wt, err := tm.worktree(ctx, base, "w")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "worker.txt"), []byte("before sync"), 0600); err != nil {
		t.Fatal(err)
	}
	preSync, err := captureCommits(ctx, repo, wt, base, "w")
	if err != nil || len(preSync) != 1 {
		t.Fatalf("pre-sync capture: %v %v", preSync, err)
	}

	// The Lead integrates a teammate and advances t.base.
	other, err := tm.worktree(ctx, base, "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "teammate.txt"), []byte("teammate"), 0600); err != nil {
		t.Fatal(err)
	}
	teammate, err := captureCommits(ctx, repo, other, base, "a")
	if err != nil || len(teammate) != 1 {
		t.Fatalf("teammate capture: %v %v", teammate, err)
	}
	newBase, err := integrate(ctx, repo, tm.dir, base, teammate)
	if err != nil {
		t.Fatalf("lead integrate: %v", err)
	}

	// cv_sync (one-way trusted-repo → private-clone import, then a sandboxed
	// merge) brings the new baseline into the worker's clone. The fixture
	// mirrors the product's import so this test does not depend on the
	// sync wave's stub body.
	importBaselineFixture(t, repo, wt, base, newBase)
	if out, err := exec.Command("git", "-C", wt, "-c", "user.name=clickvibe", "-c", "user.email=clickvibe@local", "merge", "--no-edit", newBase).CombinedOutput(); err != nil {
		t.Fatalf("worker merge: %v %s", err, out)
	}
	member := &member{id: "w", wt: wt, start: base, syncedBase: newBase}

	// The worker edits again and delivers: the done path captures against
	// the synced baseline, packing pre-sync and post-sync work without the
	// already-integrated teammate history.
	if err := os.WriteFile(filepath.Join(wt, "worker.txt"), []byte("after sync"), 0600); err != nil {
		t.Fatal(err)
	}
	effective := captureBaseLocked(member, base)
	if effective != newBase {
		t.Fatalf("capture base %s, want synced baseline %s", effective, newBase)
	}
	commits, err := captureCommits(ctx, repo, wt, effective, "w")
	if err != nil || len(commits) != 1 {
		t.Fatalf("done capture: %v %v", commits, err)
	}
	head := commits[len(commits)-1]
	if ok, err := gitIsAncestor(ctx, repo, newBase, head); err != nil || !ok {
		t.Fatalf("synced baseline ancestry: %v %v", ok, err)
	}
	for name, want := range map[string]string{
		"worker.txt":   "after sync",
		"teammate.txt": "teammate",
	} {
		out, err := exec.Command("git", "-C", repo, "show", head+":"+name).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != want {
			t.Fatalf("delivered %s: %q %v, want %q", name, out, err, want)
		}
	}
	if st, err := exec.Command("git", "-C", wt, "status", "--porcelain").CombinedOutput(); err != nil || strings.TrimSpace(string(st)) != "" {
		t.Fatalf("dirty worktree after delivery: %q %v", st, err)
	}

	// The Lead integrates the delivery over the synced baseline as one
	// fast-forward, with no re-merge of the teammate's contribution.
	cand, err := integrate(ctx, repo, tm.dir, newBase, commits)
	if err != nil {
		t.Fatalf("integrate delivery: %v", err)
	}
	if ok, err := gitIsAncestor(ctx, repo, newBase, cand); err != nil || !ok {
		t.Fatalf("candidate ancestry: %v %v", ok, err)
	}
	out, err := exec.Command("git", "-C", repo, "show", cand+":worker.txt").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "after sync" {
		t.Fatalf("integrated worker file: %q %v", out, err)
	}
}

// importBaselineFixture streams from..into one-way from the trusted project
// repository into the private clone — the mirror image of
// importPrivateCommits, as the sync wave's importBaselineCommits will do.
func importBaselineFixture(t *testing.T, repo, wt, from, into string) {
	t.Helper()
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	pack := exec.Command("git", "-C", repo, "pack-objects", "--stdout", "--revs")
	pack.Stdin = strings.NewReader(into + "\n^" + from + "\n")
	pack.Stdout = pw
	var packErr, indexErr strings.Builder
	pack.Stderr = &packErr
	index := exec.Command("git", "-C", wt, "index-pack", "--stdin", "--strict")
	index.Stdin = pr
	index.Stderr = &indexErr
	if err := pack.Start(); err != nil {
		t.Fatal(err)
	}
	if err := index.Start(); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	_ = pr.Close()
	if err := pack.Wait(); err != nil {
		t.Fatalf("pack-objects: %v %s", err, packErr.String())
	}
	if err := index.Wait(); err != nil {
		t.Fatalf("index-pack: %v %s", err, indexErr.String())
	}
}
