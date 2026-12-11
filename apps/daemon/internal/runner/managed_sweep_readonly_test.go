package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// plantReadOnlyLeftovers builds the temp layout a coding agent leaves behind
// in a finished issue's managed temp: directories without the owner write bit
// holding read-only files, a dangling link, and a link pointing outside the
// managed entry. The read-only bits are restored on cleanup so a failing run
// can still remove its temporary directory.
func plantReadOnlyLeftovers(t *testing.T, issue, outside string) {
	t.Helper()
	web := filepath.Join(issue, taskTempName, "fixture", "web")
	presets := filepath.Join(web, "presets")
	if err := os.MkdirAll(presets, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(presets, "preset.bin"), []byte("preset"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(web, "asset.bin"), []byte("asset"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("gone", filepath.Join(presets, "dangling")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(web, "escape")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{
		presets, web,
		filepath.Join(issue, taskTempName, "fixture"), filepath.Join(issue, taskTempName),
	} {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	}
}

func assertUntouchedOutsideFile(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o400 {
		t.Fatalf("outside file was touched or made writable: %v %v", info, err)
	}
	if content, err := os.ReadFile(path); err != nil || string(content) != "sentinel" {
		t.Fatalf("outside file content changed: %q %v", content, err)
	}
}

// TestCleanupRemovesReadOnlyAgentTemp proves the terminal cleanup removes an
// issue temp full of read-only agent leftovers, including a dangling link and
// a link that points outside the managed entry, without reporting an error,
// without touching anything outside the entry, and with the stale sweep
// reporting the same entry as removed.
func TestCleanupRemovesReadOnlyAgentTemp(t *testing.T) {
	state := t.TempDir()
	w := Worktrees{StateDir: state, Root: filepath.Join(state, "worktrees")}
	outside := filepath.Join(t.TempDir(), "sentinel.bin")
	if err := os.WriteFile(outside, []byte("sentinel"), 0o400); err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(state, agentTempRoot, "octo__demo")
	closed := filepath.Join(repoDir, "issue-608")
	stale := filepath.Join(repoDir, "issue-609")
	plantReadOnlyLeftovers(t, closed, outside)
	plantReadOnlyLeftovers(t, stale, outside)

	if err := w.Cleanup(t.Context(), testRepo(""), 608); err != nil {
		t.Fatalf("cleanup with read-only leftovers: %v", err)
	}
	assertUntouchedOutsideFile(t, outside)
	if _, err := os.Lstat(closed); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only issue temp survived: %v", err)
	}
	if info, err := os.Lstat(repoDir); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("managed repository directory left the entry scope: %v %v", info, err)
	}

	// The stale sweep shares the same removal helper and must report the
	// entry itself as removed.
	if err := os.Chtimes(stale, time.Now().Add(-time.Hour), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	removed, err := w.CleanupStaleIssueTemp(t.Context(), testRepo(""), 609,
		time.Now(), func(context.Context) (bool, error) { return true, nil })
	if err != nil || !removed {
		t.Fatalf("stale sweep did not remove read-only leftovers: removed=%v err=%v", removed, err)
	}
	assertUntouchedOutsideFile(t, outside)
	if _, err := os.Lstat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only stale temp survived: %v", err)
	}
}

// TestRemoveManagedEntryKeepsGenuineObstacle proves a removal that the
// writable walk cannot fix still fails with the phase-named, bounded cause
// and never reports success. The obstacle sits outside the removed entry:
// the managed repository directory itself lost its write bit, so the final
// unlink of the entry fails no matter what the walk fixes inside the entry.
func TestRemoveManagedEntryKeepsGenuineObstacle(t *testing.T) {
	state := t.TempDir()
	w := Worktrees{StateDir: state, Root: filepath.Join(state, "worktrees")}
	repoDir := filepath.Join(state, agentTempRoot, "octo__demo")
	issue := filepath.Join(repoDir, "issue-7")
	if err := os.MkdirAll(filepath.Join(issue, taskTempName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(issue, taskTempName, "log.txt"), []byte("log"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(issue, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(repoDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(repoDir, 0o700) })

	removed, err := w.CleanupStaleIssueTemp(t.Context(), testRepo(""), 7,
		time.Now(), func(context.Context) (bool, error) { return true, nil })
	if removed || err == nil {
		t.Fatalf("obstructed removal reported success: removed=%v err=%v", removed, err)
	}
	got := err.Error()
	if !strings.Contains(got, "remove managed agent temp") || !strings.Contains(got, "permission denied") {
		t.Fatalf("obstacle lost its phase or cause: %q", got)
	}
	if strings.ContainsAny(got, "\r\n") || len(got) > 600 {
		t.Fatalf("unbounded or multiline removal diagnostic: %q", got)
	}
	if info, statErr := os.Lstat(repoDir); statErr != nil || info.Mode().Perm() != 0o500 {
		t.Fatalf("writable walk changed the read-only parent outside the entry: %v %v", info, statErr)
	}
	if _, statErr := os.Lstat(issue); errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("obstructed removal deleted the entry anyway")
	}
	// Restoring the parent bit lets the same entry go away on the next sweep,
	// so the obstacle really was the only thing left blocking removal.
	if err := os.Chmod(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	removed, err = w.CleanupStaleIssueTemp(t.Context(), testRepo(""), 7,
		time.Now(), func(context.Context) (bool, error) { return true, nil })
	if err != nil || !removed {
		t.Fatalf("sweep after restoring the parent bit: removed=%v err=%v", removed, err)
	}
}

// TestSweepAgentTempReportsReadOnlyRemoval keeps the hourly sweep's per-entry
// reporting intact when a read-only entry is now removed instead of failing.
func TestSweepAgentTempReportsReadOnlyRemoval(t *testing.T) {
	state := t.TempDir()
	w := Worktrees{StateDir: state}
	outside := filepath.Join(t.TempDir(), "sentinel.bin")
	if err := os.WriteFile(outside, []byte("sentinel"), 0o400); err != nil {
		t.Fatal(err)
	}
	issue := filepath.Join(state, agentTempRoot, "octo__demo", "issue-5")
	plantReadOnlyLeftovers(t, issue, outside)
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(issue, old, old); err != nil {
		t.Fatal(err)
	}
	var reports []error
	w.SweepAgentStorage(t.Context(), time.Now().Add(-24*time.Hour), time.Now(),
		func(context.Context, string, int) (bool, error) { return true, nil },
		func(err error) { reports = append(reports, err) })
	if len(reports) != 0 {
		t.Fatalf("read-only sweep leftovers reported failures: %v", reports)
	}
	assertUntouchedOutsideFile(t, outside)
	if _, err := os.Lstat(issue); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only swept temp survived: %v", err)
	}
	if info, err := os.Lstat(filepath.Join(state, agentTempRoot, "octo__demo")); err != nil ||
		!info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("managed repository directory left the entry scope: %v %v", info, err)
	}
}
