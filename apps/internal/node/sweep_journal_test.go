package node

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A dead claim holding an unarchived per-launch journal keeps the whole
// claim: the native session evidence exists nowhere else, so the sweep
// never deletes it before the handoff is confirmed.
func TestSweepKeepsClaimWithUnarchivedJournal(t *testing.T) {
	c := Config{Runtime: t.TempDir()}
	dir := oldClaim(t, c.Runtime, makeClaimName(t), defSweepAfter*2)
	sp := filepath.Join(dir, p.JournalRoot, "api-d1-l1-a1")
	if err := os.MkdirAll(filepath.Join(sp, "bodies"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sp, "bodies", "stdout.raw"), []byte("native bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	var notes []string
	sweepRuntime(c, oldTime(0).Add(time.Hour), func(n string) { notes = append(notes, n) })
	if _, err := os.Stat(filepath.Join(sp, "bodies", "stdout.raw")); err != nil {
		t.Fatalf("unarchived journal must survive the sweep: %v", err)
	}

	// Once the handoff is confirmed (the archived marker exists), the same
	// sweep reclaims the claim and its finished journal with it.
	if err := os.WriteFile(filepath.Join(sp, p.JournalArchivedName), []byte(`{"mode":"store"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	notes = nil
	sweepRuntime(c, oldTime(0).Add(2*time.Hour), func(n string) { notes = append(notes, n) })
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("archived journal must not keep the claim: %v", err)
	}
}

// An unreadable journal root reads as "unarchived": the claim stays and
// the failure is a bounded, redacted note.
func TestSweepKeepsClaimOnJournalReadFailure(t *testing.T) {
	c := Config{Runtime: t.TempDir()}
	dir := oldClaim(t, c.Runtime, makeClaimName(t), defSweepAfter*2)
	// A file where the journal root should be: the listing fails.
	if err := os.WriteFile(filepath.Join(dir, p.JournalRoot), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var notes []string
	sweepRuntime(c, oldTime(0).Add(time.Hour), func(n string) { notes = append(notes, n) })
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("an unreadable journal must keep the claim: %v", err)
	}
	hit := false
	for _, n := range notes {
		if strings.Contains(n, "journal") && strings.Contains(n, "keeping") {
			hit = true
		}
	}
	if !hit {
		t.Fatalf("journal read failure must be reported, notes: %v", notes)
	}
}

// A journal-less dead claim is reclaimed exactly as before: the guard
// adds nothing to the baseline path.
func TestSweepReclaimsClaimWithoutJournal(t *testing.T) {
	c := Config{Runtime: t.TempDir()}
	dir := oldClaim(t, c.Runtime, makeClaimName(t), defSweepAfter*2)
	sweepRuntime(c, oldTime(0).Add(time.Hour), func(string) {})
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("journal-less claim must be reclaimed: %v", err)
	}
}

// makeClaimName mints a valid claim directory name for the sweep's format
// check without exposing a real credential.
func makeClaimName(t *testing.T) string {
	t.Helper()
	name := strings.Repeat("a", 48)
	if !validClaimName(name) {
		t.Fatal("test claim name must satisfy the claim format")
	}
	return name
}

// Issue #1126: a dead claim with only an unreadable journal listing and no
// pending event at all keeps the claim — the journal may still hold spools
// nobody could list — but the heavy execution-only scratch around it still
// releases: after every fence above (lock, reap, integrations, scene
// preservation) has run, tmp/, wt/ and home/ serve the archive in no case,
// while the cli-* generations an unverifiable journal listing can no
// longer be judged against stay under the existing keep-all behavior.
func TestSweepReleasesScratchWhenOnlyJournalIsUnreadable(t *testing.T) {
	runtime := t.TempDir()
	dir := oldClaim(t, runtime, makeClaimName(t), defSweepAfter*2)
	// A file where the journal root should be: the listing fails, so the
	// claim keeps its unverifiable evidence.
	if err := os.WriteFile(filepath.Join(dir, p.JournalRoot), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Heavy execution-only scratch: a read-only Go module cache this user
	// owns, private checkouts and a home tree, plus one cli-* generation.
	buildCache(t, filepath.Join(dir, "tmp", "lead", "go-mod"))
	writableAtCleanup(t, dir)
	// home/ and cli-gen-1/ hold scratch content. wt/ stays the bare
	// directory the fixture starts with: the scene-preservation fence
	// above the journal check salvages member worktree scenes into the
	// journal root, and a fixture with scene content would rightly fail
	// that capture closed against an unreadable journal root — this entry
	// isolates the journal-uncertainty decision, which runs after every
	// fence has passed.
	for _, sub := range []string{"home/lead/.claude", "cli-gen-1/state"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, sub, "state"), []byte("scratch"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// The claim directory's mtime moved while the fixture was built:
	// re-age it past the grace bound, as a real abandoned claim is.
	ageDir(t, dir, defSweepAfter*2)
	if err := os.Chtimes(filepath.Join(dir, "spool.lock"), oldTime(defSweepAfter*2), oldTime(defSweepAfter*2)); err != nil {
		t.Fatal(err)
	}

	var notes []string
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	sweepRuntime(c, time.Now(), func(n string) { notes = append(notes, n) })

	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("an unverifiable journal must keep the claim: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, p.JournalRoot)); err != nil {
		t.Fatalf("the unreadable journal root itself must stay: %v", err)
	}
	for _, sub := range []string{"tmp", "wt", "home"} {
		if _, err := os.Lstat(filepath.Join(dir, sub)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("sweep must release heavy execution dir %s despite the unreadable journal: %v", sub, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "cli-gen-1")); err != nil {
		t.Fatalf("an unverifiable journal keeps every cli-* generation: %v", err)
	}
	hit := false
	for _, n := range notes {
		if strings.Contains(n, "journal") && strings.Contains(n, "keeping") {
			hit = true
		}
	}
	if !hit {
		t.Fatalf("journal read failure must still be reported, notes: %v", notes)
	}
	kept := 0
	for _, n := range notes {
		if strings.Contains(n, "kept cli scratch generation") {
			kept++
		}
	}
	if kept == 0 {
		t.Fatalf("the kept cli generation must be reported, notes: %v", notes)
	}
}
