package intake

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

// AC4: every model call's work directory carries a marker whose flock is
// inherited by the model subprocess, so a parent crash cannot make a live
// run look abandoned. Reclamation after each model call removes only
// strictly stale, marked, unlocked cv-model-* directories; legacy or
// unmarked names stay.

func oldStamp() time.Time { return time.Now().Add(-25 * time.Hour) }

func withIsolatedTemp(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	return root
}

// leakModelTemp builds a crash residue through the production creation
// logic and backdates it past the reclamation window.
func leakModelTemp(t *testing.T, root string) string {
	t.Helper()
	lock, tmp, err := tempwrite.Create(root, "cv-model-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "clickvibe-tools.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	tempwrite.Unlock(lock)
	if err := os.Chtimes(tmp, oldStamp(), oldStamp()); err != nil {
		t.Fatal(err)
	}
	return tmp
}

func cvModelDirs(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "cv-model-") {
			names = append(names, e.Name())
		}
	}
	return names
}

// AC4, normal exit: every invoke's work directory is removed when the
// call returns, whether it succeeded or failed.
func TestModelTempDirRemovedAfterRun(t *testing.T) {
	root := withIsolatedTemp(t)
	script := writeScript(t, "ok.sh", "cat >/dev/null\nprintf '{\"question\":\"q\"}'\n")
	m := &modelRunner{argv: []string{script}, timeout: 10 * time.Second}
	if _, err := m.run(context.Background(), "p"); err != nil {
		t.Fatalf("run: %v", err)
	}
	if names := cvModelDirs(t, root); len(names) != 0 {
		t.Fatalf("temp workdir left behind after normal exit: %v", names)
	}
}

// AC4, abnormal exit: a killed intake leaves cv-model-* directories in
// the temp root. The next model call reclaims those older than 24 hours
// that carry a matching marker and no writer; fresh, locked, unmarked and
// linked entries stay.
func TestInvokeReclaimsAbandonedModelTemp(t *testing.T) {
	root := withIsolatedTemp(t)
	abandoned := leakModelTemp(t, root)
	// Same-named unmarked foreigner, built by hand.
	foreign := filepath.Join(root, "cv-model-opaque")
	if err := os.Mkdir(foreign, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(foreign, oldStamp(), oldStamp()); err != nil {
		t.Fatal(err)
	}
	// Locked over-age residue: the writer (here the test) still holds the
	// marker lock, so the directory stays even past 24 hours.
	held, locked, err := tempwrite.Create(root, "cv-model-")
	if err != nil {
		t.Fatal(err)
	}
	defer tempwrite.Unlock(held)
	if err := os.Chtimes(locked, oldStamp(), oldStamp()); err != nil {
		t.Fatal(err)
	}
	// A symlinked name never leads to a removal.
	target := leakModelTemp(t, root)
	link := filepath.Join(root, "cv-model-link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(target); err != nil {
		t.Fatal(err)
	}

	script := writeScript(t, "ok.sh", "cat >/dev/null\nprintf '{\"question\":\"q\"}'\n")
	m := &modelRunner{argv: []string{script}, timeout: 10 * time.Second}
	if _, err := m.run(context.Background(), "p"); err != nil {
		t.Fatalf("run: %v", err)
	}
	if _, err := os.Lstat(abandoned); !os.IsNotExist(err) {
		t.Fatalf("abandoned directory survived the next model call: %v", err)
	}
	for _, kept := range []string{foreign, locked, link} {
		if _, err := os.Lstat(kept); err != nil {
			t.Fatalf("kept entry %s disappeared: %v", kept, err)
		}
	}
	// The run's own directory is removed by the deferred cleanup; what
	// stays is exactly the locked, foreign and linked entries.
	if names := cvModelDirs(t, root); len(names) != 3 {
		t.Fatalf("unexpected residue after invoke: %v", names)
	}
}

// Unlocking the residue makes the next model call reclaim it.
func TestUnlockedResidueRetries(t *testing.T) {
	root := withIsolatedTemp(t)
	stale := leakModelTemp(t, root)
	script := writeScript(t, "ok.sh", "cat >/dev/null\nprintf '{\"question\":\"q\"}'\n")
	m := &modelRunner{argv: []string{script}, timeout: 10 * time.Second}
	if _, err := m.run(context.Background(), "p"); err != nil {
		t.Fatalf("run: %v", err)
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatalf("unlocked stale residue must be reclaimable: %v", err)
	}
}

// The model subprocess inherits the marker's flock through ExtraFiles, so
// a parent crash cannot make a live run look abandoned.
func TestModelChildInheritsLock(t *testing.T) {
	withIsolatedTemp(t)
	script := writeScript(t, "fd.sh", `cat >/dev/null
if [ -e /dev/fd/3 ]; then : > "$(dirname "$0")/fd3-inherited"; fi
printf '{"question":"q"}'
`)
	m := &modelRunner{argv: []string{script}, timeout: 10 * time.Second}
	if _, err := m.run(context.Background(), "p"); err != nil {
		t.Fatalf("run: %v", err)
	}
	if _, err := os.Lstat(filepath.Dir(script) + "/fd3-inherited"); err != nil {
		t.Fatalf("model subprocess must inherit the marker lock fd: %v", err)
	}
}

// 24h boundary and the failure path of the scan itself.
func TestReclaimModelTempBoundaryAndFailure(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	at := func(name string, m time.Time) string {
		p := filepath.Join(root, name)
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, tempwrite.MarkerName), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, m, m); err != nil {
			t.Fatal(err)
		}
		return p
	}
	boundary := at("cv-model-boundary", now.Add(-24*time.Hour))
	stale := at("cv-model-stale", now.Add(-24*time.Hour-time.Second))
	var notes []string
	if n := reclaimModelTemp(root, now, func(note string) { notes = append(notes, note) }); n != 1 {
		t.Fatalf("reclaimed %d, want 1", n)
	}
	if _, err := os.Lstat(boundary); err != nil {
		t.Fatalf("24h-boundary residue must stay: %v", err)
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatalf("strictly stale residue must go: %v", err)
	}
	if len(notes) != 0 {
		t.Fatalf("clean round must stay quiet: %q", notes)
	}

	stuck := at("cv-model-stuck", now.Add(-24*time.Hour-time.Second))
	notes = nil
	if n := reclaimModelTempWith(root, now, func(note string) { notes = append(notes, note) }, func(*os.Root, string) error {
		return os.ErrPermission
	}); n != 0 {
		t.Fatalf("reclaimed %d, want 0", n)
	}
	if _, err := os.Lstat(stuck); err != nil {
		t.Fatalf("failed reclamation must keep the directory for retry: %v", err)
	}
	if len(notes) == 0 {
		t.Fatalf("failure must produce a note")
	}
	for _, note := range notes {
		if !strings.Contains(note, "model") || strings.ContainsAny(note, "\n") || len(note) > 500 {
			t.Fatalf("note must carry the phase on one bounded line: %q", note)
		}
	}
}
