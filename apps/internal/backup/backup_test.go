package backup

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBackupThenRestoreByteIdentical(t *testing.T) {
	f := newFixture(t)
	m := f.run()

	if m.Stats.Files == 0 || m.ID == "" {
		t.Fatalf("manifest incomplete: %+v", m)
	}
	// The rebuildable log index must not enter the manifest.
	for _, e := range m.Entries {
		if strings.HasPrefix(e.Path, "data/index/") {
			t.Fatalf("rebuildable index was backed up: %s", e.Path)
		}
	}

	target := filepath.Join(f.root, "restored")
	f.restore(m.ID, target)

	// data bytes identical, config included, mode preserved exactly as
	// the source Stat recorded it (Windows reports 0o666, not 0o644).
	origInfo, err := os.Stat(filepath.Join(f.dataDir, "events", "e1.json"))
	if err != nil {
		t.Fatal(err)
	}
	orig, err := os.ReadFile(filepath.Join(f.dataDir, "events", "e1.json"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(target, "data", "events", "e1.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(orig) != string(got) {
		t.Fatalf("restored data differs")
	}
	if _, err := os.Stat(filepath.Join(target, "config", "server.json")); err != nil {
		t.Fatalf("config not restored: %v", err)
	}
	info, _ := os.Stat(filepath.Join(target, "data", "events", "e1.json"))
	if info.Mode().Perm() != origInfo.Mode().Perm() {
		t.Fatalf("mode not preserved: %v, want %v", info.Mode().Perm(), origInfo.Mode().Perm())
	}
}

func TestRestoreRepoKeepsDecisionRefAndWorkingTree(t *testing.T) {
	f := newFixture(t)
	m := f.run()
	target := filepath.Join(f.root, "restored")
	f.restore(m.ID, target)

	repo := filepath.Join(target, "project", "demo")
	cmd := exec.Command("git", "-C", repo, "log", "--oneline", "-1")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "init") {
		t.Fatalf("restored repo broken: %v %s", err, out)
	}
	refOut, err := exec.Command("git", "-C", repo, "rev-parse", "refs/clickvibe/decisions/demo").CombinedOutput()
	if err != nil {
		t.Fatalf("local decision ref lost: %v %s", err, refOut)
	}
	headOut, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").CombinedOutput()
	if err != nil || strings.TrimSpace(string(headOut)) != strings.TrimSpace(string(refOut)) {
		t.Fatalf("decision ref does not resolve to expected commit: %s vs %s", headOut, refOut)
	}
}

func TestIncrementalOnlyNewContent(t *testing.T) {
	f := newFixture(t)
	first := f.run()
	if first.Stats.NewObjects == 0 {
		t.Fatalf("first backup must write objects")
	}

	// Change one file and add another.
	write(t, filepath.Join(f.dataDir, "events", "e1.json"), []byte(`{"id":"e1","x":2}`+"\n"), 0o644)
	write(t, filepath.Join(f.dataDir, "events", "e2.json"), []byte(`{"id":"e2"}`+"\n"), 0o644)
	second := f.run()

	if second.Stats.NewObjects != 2 || second.Stats.NewBytes != int64(len(`{"id":"e1","x":2}`)+1+len(`{"id":"e2"}`)+1) {
		t.Fatalf("increment wrote unexpected volume: %+v", second.Stats)
	}
	if second.Parent != first.ID {
		t.Fatalf("lineage broken: %s -> %s", first.ID, second.Parent)
	}
	// Third run with no change costs nothing new.
	third := f.run()
	if third.Stats.NewObjects != 0 || third.Stats.NewBytes != 0 {
		t.Fatalf("unchanged source produced new bytes: %+v", third.Stats)
	}
}

func TestQuiescenceRefusalAndLeaseFiles(t *testing.T) {
	f := newFixture(t)
	write(t, filepath.Join(f.dataDir, "leases", "demo#7.json"), []byte(`{}`), 0o644)
	_, err := Run(f.dest, f.config, RunOptions{})
	if !errors.Is(err, ErrNotQuiescent) {
		t.Fatalf("want ErrNotQuiescent, got %v", err)
	}
	if !strings.Contains(err.Error(), "demo#7.json") {
		t.Fatalf("refusal must name the lease: %v", err)
	}
	// Explicit override records the run but is opt-in.
	if _, err := Run(f.dest, f.config, RunOptions{AllowActive: true}); err != nil {
		t.Fatalf("allow-active refused: %v", err)
	}
}

func TestCorruptObjectRepairedFromSource(t *testing.T) {
	f := newFixture(t)
	f.run()
	// Corrupt one stored object as a bad packet or interrupted transfer would.
	m, _, err := LatestManifest(f.dest)
	if err != nil {
		t.Fatal(err)
	}
	victim := objectPath(f.dest, m.Entries[0].Digest)
	if err := os.Remove(victim); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(victim, []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	if bad, err := (Store{Root: f.dest}).Verify(); err != nil || len(bad) != 1 {
		t.Fatalf("verify must report the corruption: %v %v", bad, err)
	}
	// A rerun with the intact source repairs the object.
	f.run()
	if bad, err := (Store{Root: f.dest}).Verify(); err != nil || len(bad) != 0 {
		t.Fatalf("rerun did not repair: %v %v", bad, err)
	}
	// And the latest manifest still restores.
	target := filepath.Join(f.root, "restored")
	f.restore("latest", target)
}

func TestRefusesNonRegularFiles(t *testing.T) {
	f := newFixture(t)
	link := filepath.Join(f.dataDir, "events", "elsewhere")
	if err := os.Symlink("/etc", link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := Run(f.dest, f.config, RunOptions{}); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("want non-regular refusal, got %v", err)
	}
}

func TestDestinationGuard(t *testing.T) {
	f := newFixture(t)
	notDest := filepath.Join(f.root, "not-a-dest")
	if err := os.MkdirAll(notDest, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(notDest, "unrelated.txt"), []byte("x"), 0o644)
	if _, err := Run(notDest, f.config, RunOptions{}); !errors.Is(err, errEmptyDestination) && err == nil {
		t.Fatalf("want destination guard, got %v", err)
	}
}

func TestManifestAtomicUnderFailure(t *testing.T) {
	f := newFixture(t)
	m := f.run()
	// Force the next run to fail deterministically on every platform:
	// a plain file occupies the temp area path, so Run cannot create a
	// single temporary object or manifest. No skip, no root special case.
	tmp := filepath.Join(f.dest, tempDir)
	if err := os.RemoveAll(tmp); err != nil {
		t.Fatal(err)
	}
	write(t, tmp, []byte("occupied"), 0o644)
	write(t, filepath.Join(f.dataDir, "events", "e1.json"), []byte(`{"id":"e1","x":3}`+"\n"), 0o644)
	if _, err := Run(f.dest, f.config, RunOptions{}); err == nil {
		t.Fatalf("run should have failed with the temp area occupied by a plain file")
	}
	if err := os.Remove(tmp); err != nil {
		t.Fatal(err)
	}
	// The old manifest is still intact and restorable.
	target := filepath.Join(f.root, "restored")
	f.restore(m.ID, target)
}
