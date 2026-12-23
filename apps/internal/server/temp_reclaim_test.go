package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

// AC4: an interrupted atomicWrite leaves a marked .tmpwrite-* directory in
// the server's dedicated temp root only when the process dies between
// Create and Rename. Every residue below is built through the production
// creation logic; legacy names carry no ownership evidence and are never
// touched.

func oldStamp() time.Time { return time.Now().Add(-25 * time.Hour) }

// leakResidue simulates a process that died between tempwrite.Create and
// the final cleanup and backdates the residue past the reclamation window.
func leakResidue(t *testing.T, root string, payload bool) string {
	t.Helper()
	lock, tmp, err := tempwrite.Create(filepath.Join(root, "tmp"), tempwrite.DirPrefix)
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
	at := oldStamp()
	if err := os.Chtimes(tmp, at, at); err != nil {
		t.Fatal(err)
	}
	return tmp
}

func TestServerStartupReclaimsOwnResidue(t *testing.T) {
	t.Parallel()
	_, f, project, root := setup(t, false)
	tmp := leakResidue(t, root, true)
	// A legacy .write-* file predates the marked mechanism and carries no
	// ownership evidence: it stays forever, including across restarts.
	legacy := filepath.Join(root, "leases", ".write-crash")
	if err := os.WriteFile(legacy, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(legacy, oldStamp(), oldStamp()); err != nil {
		t.Fatal(err)
	}
	// A restart over the same root is the real entry: the residue predates
	// the new process, so it cannot belong to a live writer here.
	if _, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, true); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Fatalf("stale marked residue survived restart: %v", err)
	}
	if _, err := os.Lstat(legacy); err != nil {
		t.Fatalf("legacy residue must never be touched: %v", err)
	}
}

func TestServerKeepsLockedFreshAndUnmarkedResidue(t *testing.T) {
	t.Parallel()
	_, f, project, root := setup(t, false)
	// Locked over-age residue: a writer (here the test itself) still holds
	// the marker lock, so even a 25-hour-old directory stays.
	held, locked, err := tempwrite.Create(filepath.Join(root, "tmp"), tempwrite.DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer tempwrite.Unlock(held)
	if err := os.Chtimes(locked, oldStamp(), oldStamp()); err != nil {
		t.Fatal(err)
	}
	// Same-named but unmarked foreigner, built by hand.
	foreign := filepath.Join(root, "tmp", tempwrite.DirPrefix+"opaque")
	if err := os.Mkdir(foreign, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(foreign, oldStamp(), oldStamp()); err != nil {
		t.Fatal(err)
	}
	// Fresh residue from a writer that has not crashed yet.
	fresh := leakResidue(t, root, false) // leakResidue backdates only the dir; undo that
	if err := os.Chtimes(fresh, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, true); err != nil {
		t.Fatalf("restart: %v", err)
	}
	for _, kept := range []string{locked, foreign, fresh} {
		if _, err := os.Lstat(kept); err != nil {
			t.Fatalf("kept entry %s disappeared: %v", kept, err)
		}
	}
}

func TestServerAtomicWriteSweepsResidueLater(t *testing.T) {
	t.Parallel()
	s, _, _, root := setup(t, false)
	fresh := leakResidue(t, root, false) // younger than 24h at startup, so kept
	if _, err := os.Lstat(fresh); err != nil {
		t.Fatalf("fresh residue must survive startup: %v", err)
	}
	// A long-running system that never restarts must still reclaim it once
	// it ages past the window; the next atomic write past the hourly
	// throttle performs the sweep.
	later := time.Now().Add(25 * time.Hour)
	s.now = func() time.Time { return later }
	if err := s.persist(&lease{Job: p.Job{Claim: "sweep"}, Until: later.Add(time.Minute)}); err != nil {
		t.Fatalf("persist: %v", err)
	}
	if _, err := os.Lstat(fresh); !os.IsNotExist(err) {
		t.Fatalf("aged residue survived the throttled sweep: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "leases", "sweep.json")); err != nil {
		t.Fatalf("sweep must not break the write itself: %v", err)
	}
}

func TestServerReclaimFailureKeepsResidueAndReports(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, d := range []string{"tmp", "leases"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tmp := leakResidue(t, root, true)
	var notes []string
	if n := tempwrite.ReclaimWith(filepath.Join(root, "tmp"), tempwrite.DirPrefix, tempwrite.InteriorKnown, func(*os.Root, string) error {
		return os.ErrPermission
	}, time.Now(), func(note string) {
		notes = append(notes, note)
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
		if strings.ContainsAny(note, "\n") || len(note) > 500 {
			t.Fatalf("note must stay one bounded line: %q", note)
		}
	}
}

// AC4: an interrupted team archive write leaves a marked .tmpwrite-*
// directory beside the hash directories in the artifacts root; startup
// and the throttled sweep reclaim it without ever traversing the
// finished archives under the hash directories, and legacy names stay.
func TestServerReclaimsArtifactResidueKeepsArchives(t *testing.T) {
	t.Parallel()
	s, f, project, root := setup(t, false)
	artifacts := filepath.Join(root, "artifacts")
	hashDir := filepath.Join(artifacts, strings.Repeat("ab", 32))
	if err := os.MkdirAll(hashDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hashDir, strings.Repeat("cd", 32)), []byte("finished archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(artifacts, ".artifact-crash")
	if err := os.WriteFile(legacy, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(legacy, oldStamp(), oldStamp()); err != nil {
		t.Fatal(err)
	}
	lock, tmp, err := tempwrite.Create(artifacts, tempwrite.DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, tempwrite.PayloadName), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	tempwrite.Unlock(lock)
	if err := os.Chtimes(tmp, oldStamp(), oldStamp()); err != nil {
		t.Fatal(err)
	}
	// A restart over the same root is the startup entry.
	if _, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, true); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Fatalf("stale artifact residue survived startup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(hashDir, strings.Repeat("cd", 32))); err != nil {
		t.Fatalf("finished archive must never be touched: %v", err)
	}
	if _, err := os.Lstat(legacy); err != nil {
		t.Fatalf("legacy .artifact-* file must never be touched: %v", err)
	}
	// A residue younger than the window at startup must not be missed
	// forever: the later throttled sweep picks it up.
	freshLock, fresh, err := tempwrite.Create(artifacts, tempwrite.DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	tempwrite.Unlock(freshLock)
	later := time.Now().Add(25 * time.Hour)
	s.now = func() time.Time { return later }
	s.sweepTemp()
	if _, err := os.Lstat(fresh); !os.IsNotExist(err) {
		t.Fatalf("aged artifact residue survived the throttled sweep: %v", err)
	}
	if _, err := os.Stat(filepath.Join(hashDir, strings.Repeat("cd", 32))); err != nil {
		t.Fatalf("finished archive must never be touched by the sweep: %v", err)
	}
}

// The temp root being a symlink — tmp -> state/proxy or any external
// directory — must make the round a no-op: the externally stale-marked
// target stays untouched, and the server still starts.
func TestServerSkipsSymlinkedTempRoot(t *testing.T) {
	t.Parallel()
	_, f, project, root := setup(t, false)
	external := filepath.Join(root, "elsewhere")
	if err := os.Mkdir(external, 0o700); err != nil {
		t.Fatal(err)
	}
	// The link target is the temp root itself, not its parent: the residue
	// below is really outside the managed root, not merely named like it.
	externalTmp := filepath.Join(external, "tmp")
	if err := os.Mkdir(externalTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := leakResidue(t, external, true)
	if err := os.Remove(filepath.Join(root, "tmp")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(externalTmp, filepath.Join(root, "tmp")); err != nil {
		t.Fatal(err)
	}
	if _, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, true); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if _, err := os.Lstat(victim); err != nil {
		t.Fatalf("externally stale-marked target through a linked root must stay: %v", err)
	}
}
