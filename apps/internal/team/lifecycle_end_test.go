package team

// #642: a normal worker end records the workspace while it is still alive —
// the actual cwd, HEAD and dirty state including untracked files, readable
// back after the run cleans the worktree. A worker needs neither project
// checks nor native tool calls for this snapshot.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestEndWorktreeSnapshotDirtyWithUntracked: a worktree with an untracked
// file records the cwd, the real HEAD and the dirty listing that names the
// untracked file; a clean tree says clean, and an unreadable worktree names
// the gap instead of guessing.
func TestEndWorktreeSnapshotDirtyWithUntracked(t *testing.T) {
	repo := initRepo(t)
	root := t.TempDir()
	tm := &team{dir: root}
	wt := filepath.Join(root, "wt", "w1-x")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut2(t, wt, "clone", "--shared", "--no-checkout", repo, ".")
	recordTrustedClone(repo, wt)
	t.Cleanup(func() { forgetClone(wt) })
	gitOut2(t, wt, "checkout", "--detach", "main")
	wantHead := gitOut2(t, repo, "rev-parse", "refs/heads/main")
	gone := filepath.Join(root, "missing")
	build := fixtureSnapshotGit(t, wt, gone)
	// An untracked file stays behind a normal end that commits nothing of
	// its own: exactly what the snapshot must name, untracked files included.
	if err := os.WriteFile(filepath.Join(wt, "scratch.txt"), []byte("left behind\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	bodies := tm.endWorktreeSnapshotWith(build, t.Context(), wt)

	// The cwd body is the claim-relative label: the raw path's directory
	// name is claim-scoped and never leaves, while the location stays exact.
	if got := bodies["bodies/cwd.txt"]; got != "wt/w1-x" {
		t.Fatalf("cwd body: %q", got)
	}
	if strings.Contains(bodies["bodies/cwd.txt"], root) || strings.Contains(bodies["bodies/dirty.txt"], root) {
		t.Fatalf("claim path must not leave via snapshot bodies: %+v", bodies)
	}
	if head := bodies["bodies/head.txt"]; len(head) != 40 || head != wantHead {
		t.Fatalf("head body must be the full SHA %s: got %q (gaps: %s)", wantHead, head, bodies["bodies/gaps.txt"])
	}
	if dirty := bodies["bodies/dirty.txt"]; !strings.Contains(dirty, "scratch.txt") {
		t.Fatalf("dirty body must name the untracked file: %q", dirty)
	}
	if _, ok := bodies["bodies/gaps.txt"]; ok {
		t.Fatalf("a readable worktree must not name gaps: %+v", bodies)
	}

	// The clean sibling says clean instead of carrying an empty body.
	if err := os.Remove(filepath.Join(wt, "scratch.txt")); err != nil {
		t.Fatal(err)
	}
	if bodies := tm.endWorktreeSnapshotWith(build, t.Context(), wt); bodies["bodies/dirty.txt"] != "clean" {
		t.Fatalf("clean worktree must say clean: %+v", bodies)
	}

	// A workspace that cannot be read names the gap, never a clean guess.
	if bodies := tm.endWorktreeSnapshotWith(build, t.Context(), gone); len(bodies["bodies/gaps.txt"]) == 0 || bodies["bodies/dirty.txt"] != "" {
		t.Fatalf("an unreadable worktree must name its gaps: %+v", bodies)
	}
}
