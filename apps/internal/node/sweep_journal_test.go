package node

import (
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
