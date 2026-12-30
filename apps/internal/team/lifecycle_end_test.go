package team

// #642: a normal worker end records the workspace while it is still alive —
// the actual cwd, HEAD and dirty state including untracked files, readable
// back after the run cleans the worktree. A worker needs neither project
// checks nor native tool calls for this snapshot.

import (
	"context"
	"os"
	"os/exec"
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
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	run(wt, "clone", "--shared", "--no-checkout", repo, ".")
	recordTrustedClone(repo, wt)
	run(wt, "checkout", "--detach", "main")
	// An untracked file stays behind a normal end that commits nothing of
	// its own: exactly what the snapshot must name, untracked files included.
	if err := os.WriteFile(filepath.Join(wt, "scratch.txt"), []byte("left behind\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	bodies := tm.endWorktreeSnapshot(context.Background(), wt)

	// The cwd body is the claim-relative label: the raw path's directory
	// name is claim-scoped and never leaves, while the location stays exact.
	if got := bodies["bodies/cwd.txt"]; got != "wt/w1-x" {
		t.Fatalf("cwd body: %q", got)
	}
	if strings.Contains(bodies["bodies/cwd.txt"], root) || strings.Contains(bodies["bodies/dirty.txt"], root) {
		t.Fatalf("claim path must not leave via snapshot bodies: %+v", bodies)
	}
	if head := bodies["bodies/head.txt"]; len(head) != 40 {
		t.Fatalf("head body must be a full SHA: %q", head)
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
	if bodies := tm.endWorktreeSnapshot(context.Background(), wt); bodies["bodies/dirty.txt"] != "clean" {
		t.Fatalf("clean worktree must say clean: %+v", bodies)
	}

	// A workspace that cannot be read names the gap, never a clean guess.
	gone := filepath.Join(root, "missing")
	if bodies := tm.endWorktreeSnapshot(context.Background(), gone); len(bodies["bodies/gaps.txt"]) == 0 {
		t.Fatalf("an unreadable worktree must name its gaps: %+v", bodies)
	}
}
