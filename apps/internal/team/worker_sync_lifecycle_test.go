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

// A follow-up round after adoption must replace a stale synced baseline with
// the current round base (#691): otherwise the next delivery packs adopted
// commits again and cv_sync has no trusted host commit to import from.
func TestResumedFollowupReplacesStaleSyncedBaseline(t *testing.T) {
	parallelSyncTest(t)
	repo, bin, dir := serialFixture(t)
	base0 := headSHA(t, repo)
	ctx := t.Context()
	tm := &team{
		repo: repo, dir: dir, branch: "clickvibe/sync-resume",
		base: base0, job: baseJob(repo),
		sink:    &memSink{repo: repo},
		members: map[string]*member{}, res: map[string]*workResult{},
		inbox: map[string][]msg{}, busy: map[string]bool{},
	}
	tm.job.Base, tm.job.Branch = base0, tm.branch
	defer tm.cleanup(context.Background())

	// The worker's first round commits on base0 and the Lead adopts it.
	wt, err := tm.worktree(ctx, base0, "w")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "worker.txt"), []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := captureCommits(ctx, repo, wt, base0, "w")
	if err != nil || len(first) != 1 {
		t.Fatalf("first capture: %v %v", first, err)
	}
	adopted, err := integrate(ctx, repo, dir, base0, first)
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	// The Lead later integrates a teammate, advancing t.base beyond the
	// adopted worker head.
	tw, err := tm.worktree(ctx, adopted, "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tw, "teammate.txt"), []byte("teammate"), 0o600); err != nil {
		t.Fatal(err)
	}
	teammate, err := captureCommits(ctx, repo, tw, adopted, "a")
	if err != nil || len(teammate) != 1 {
		t.Fatalf("teammate capture: %v %v", teammate, err)
	}
	roundBase, err := integrate(ctx, repo, dir, adopted, teammate)
	if err != nil {
		t.Fatalf("teammate integrate: %v", err)
	}

	// The member's previous round synced an old baseline; adoption did not
	// clear it, so the successful resume must replace it.
	m := &member{
		id: "w", role: "worker", wt: wt, start: base0, syncedBase: base0, deleg: 1,
		argv: fakeModelIn(t, bin, "worker", `echo after > after.txt`, []string{
			`{"name":"cv_done","arguments":{"summary":"follow-up"}}`,
		}),
	}
	tm.members[m.id] = m
	tm.res[m.id] = &workResult{id: "w", base: base0, head: first[0], deleg: 1, summary: "first", commits: first, adopted: true}
	tm.base = roundBase

	res := tm.workerTurn(ctx, m, roundBase, nil)
	if res.err != nil {
		t.Fatalf("follow-up: %v", res.err)
	}
	if res.base != roundBase || m.syncedBase != roundBase {
		t.Fatalf("baseline after resume: result %s, syncedBase %s, want round base %s", res.base, m.syncedBase, roundBase)
	}
	if m.start != roundBase {
		t.Fatalf("resumed checkout start %s, want round base %s", m.start, roundBase)
	}
	if len(res.commits) != 1 {
		t.Fatalf("follow-up commits: %v", res.commits)
	}
	head := res.commits[0]
	if ok, err := gitIsAncestor(ctx, repo, roundBase, head); err != nil || !ok {
		t.Fatalf("delivery ancestry against round base: %v %v", ok, err)
	}
	for name, want := range map[string]string{
		"worker.txt":   "first",
		"teammate.txt": "teammate",
		"after.txt":    "after",
	} {
		out, err := exec.Command("git", "-C", repo, "show", head+":"+name).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != want {
			t.Fatalf("delivered %s: %q %v, want %q", name, out, err, want)
		}
	}
	if st, err := exec.Command("git", "-C", wt, "status", "--porcelain").CombinedOutput(); err != nil || strings.TrimSpace(string(st)) != "" {
		t.Fatalf("dirty worktree after delivery: %q %v", st, err)
	}
}
