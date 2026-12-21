package connector

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

// AC4: a killed server between tempwrite.Create and Rename leaves a
// marked .tmpwrite-* directory in the data directory. The restart
// reclaims such residue after 24 hours; a legacy connector-state.json.tmp
// carries no ownership evidence and is never touched, and neither are
// fresh, locked, foreign or linked entries.

func oldStamp() time.Time { return time.Now().Add(-25 * time.Hour) }

func leakStoreResidue(t *testing.T, dir string, payload bool) string {
	t.Helper()
	lock, tmp, err := tempwrite.Create(dir, tempwrite.DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if payload {
		f, err := os.OpenFile(filepath.Join(tmp, tempwrite.PayloadName), os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString("partial")
		f.Close()
	}
	tempwrite.Unlock(lock)
	if err := os.Chtimes(tmp, oldStamp(), oldStamp()); err != nil {
		t.Fatal(err)
	}
	return tmp
}

func TestStoreReclaimsMarkedResidue(t *testing.T) {
	dir := t.TempDir()
	tmp := leakStoreResidue(t, dir, true)
	s, err := newStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Fatalf("stale marked residue survived startup: %v", err)
	}
	// The next save still works after the reclaim, and the marked
	// mechanism leaves no legacy .tmp file behind.
	s.mu.Lock()
	s.save()
	s.mu.Unlock()
	if _, err := os.Lstat(filepath.Join(dir, "connector-state.json")); err != nil {
		t.Fatalf("save after reclaim: %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("data dir must hold only the state file after save: %v %v", entries, err)
	}
}

func TestStoreKeepsLegacyLockedFreshAndLinkedEntries(t *testing.T) {
	dir := t.TempDir()
	// Legacy .tmp residue, even stale, has no ownership evidence: it stays.
	legacy := filepath.Join(dir, "connector-state.json.tmp")
	if err := os.WriteFile(legacy, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(legacy, oldStamp(), oldStamp()); err != nil {
		t.Fatal(err)
	}
	// Locked over-age residue: the writer still holds the marker lock.
	held, locked, err := tempwrite.Create(dir, tempwrite.DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer tempwrite.Unlock(held)
	if err := os.Chtimes(locked, oldStamp(), oldStamp()); err != nil {
		t.Fatal(err)
	}
	// Same-named unmarked foreigner, built by hand.
	foreign := filepath.Join(dir, tempwrite.DirPrefix+"opaque")
	if err := os.Mkdir(foreign, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(foreign, oldStamp(), oldStamp()); err != nil {
		t.Fatal(err)
	}
	// Fresh residue of a writer that has not crashed yet, and a symlinked
	// name, must never be followed.
	freshLock, fresh, err := tempwrite.Create(dir, tempwrite.DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	tempwrite.Unlock(freshLock)
	victim := filepath.Join(dir, "elsewhere")
	if err := os.WriteFile(victim, []byte("business data"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, tempwrite.DirPrefix+"link")
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	s, err := newStore(dir)
	if err != nil {
		t.Fatalf("newStore: %v", err)
	}
	if n := s.sweepTemp(); n != 0 {
		t.Fatalf("reclaimed %d, want 0", n)
	}
	for _, kept := range []string{legacy, locked, foreign, fresh, victim, link} {
		if _, err := os.Lstat(kept); err != nil {
			t.Fatalf("kept entry %s disappeared: %v", kept, err)
		}
	}
	raw, _ := os.ReadFile(victim)
	if string(raw) != "business data" {
		t.Fatalf("link target was modified: %q", raw)
	}
}

func TestStoreSaveLeavesLegacyTmpAlone(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "connector-state.json.tmp")
	if err := os.WriteFile(legacy, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := newStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.save()
	s.mu.Unlock()
	if raw, err := os.ReadFile(legacy); err != nil || string(raw) != "stale" {
		t.Fatalf("save must never touch the legacy .tmp file: %q %v", raw, err)
	}
}

// Failure keeps the residue for a later retry and reports phase and cause
// in one bounded line, without blocking startup.
func TestStoreReclaimFailureKeepsResidueAndReports(t *testing.T) {
	dir := t.TempDir()
	tmp := leakStoreResidue(t, dir, true)
	var notes []string
	if n := tempwrite.ReclaimWith(dir, tempwrite.DirPrefix, tempwrite.InteriorKnown, func(*os.Root, string) error {
		return os.ErrPermission
	}, time.Now(), func(note string) {
		notes = append(notes, "store "+note)
	}); n != 0 {
		t.Fatalf("reclaimed %d, want 0", n)
	}
	if _, err := os.Lstat(tmp); err != nil {
		t.Fatalf("undeletable residue must stay for retry: %v", err)
	}
	if len(notes) == 0 {
		t.Fatalf("failure must produce a note")
	}
	for _, note := range notes {
		if !strings.Contains(note, "store") || strings.ContainsAny(note, "\n") || len(note) > 500 {
			t.Fatalf("note must carry the phase on one bounded line: %q", note)
		}
	}
}
