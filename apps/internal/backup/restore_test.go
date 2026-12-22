package backup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRestoreIsolationRefusesLiveSources(t *testing.T) {
	f := newFixture(t)
	m := f.run()

	// Restoring over the data dir itself, over the project, or into a
	// parent that contains them must all be refused.
	for _, target := range []string{f.dataDir, f.project, f.root, filepath.Join(f.root, "sub", "..")} {
		_, err := Restore(f.dest, m.ID, target, RestoreOptions{Overwrite: true})
		if !strings.Contains(err.Error(), "overlaps") {
			t.Fatalf("restore into %s must refuse overlap, got %v", target, err)
		}
	}
	// A sibling directory is fine.
	f.restore(m.ID, filepath.Join(f.root, "restored"))
}

func TestRestoreRefusesNonEmptyTargetWithoutOverwrite(t *testing.T) {
	f := newFixture(t)
	m := f.run()
	target := filepath.Join(f.root, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(target, "keep.txt"), []byte("keep"), 0o644)
	if _, err := Restore(f.dest, m.ID, target, RestoreOptions{}); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("want non-empty refusal, got %v", err)
	}
	if _, err := Restore(f.dest, m.ID, target, RestoreOptions{Overwrite: true}); err != nil {
		t.Fatalf("overwrite restore failed: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(target, "keep.txt")); err != nil || string(b) != "keep" {
		t.Fatalf("overwrite must not discard unrelated files: %v", err)
	}
}

func TestRestoreFailsClosedOnMissingObject(t *testing.T) {
	f := newFixture(t)
	m := f.run()
	// Remove one object after backup.
	if err := os.Remove(objectPath(f.dest, m.Entries[0].Digest)); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(f.root, "target")
	_, err := Restore(f.dest, m.ID, target, RestoreOptions{})
	if err == nil || !strings.Contains(err.Error(), m.Entries[0].Digest[:8]) {
		t.Fatalf("want missing-object failure naming the digest, got %v", err)
	}
	// Pre-flight means the target was never created.
	if _, serr := os.Stat(target); !os.IsNotExist(serr) {
		t.Fatalf("target touched despite pre-flight failure: %v", serr)
	}
}

func TestRestoreManifestResolution(t *testing.T) {
	f := newFixture(t)
	first := f.run()
	write(t, filepath.Join(f.dataDir, "events", "e2.json"), []byte(`{}`), 0o644)
	second := f.run()

	byID := f.restore(first.ID, filepath.Join(f.root, "r1"))
	if byID.ID != first.ID {
		t.Fatalf("id resolution failed")
	}
	latest := f.restore("latest", filepath.Join(f.root, "r2"))
	if latest.ID != second.ID {
		t.Fatalf("latest resolution failed")
	}
	if _, err := Restore(f.dest, "nosuch", filepath.Join(f.root, "r3"), RestoreOptions{}); err == nil {
		t.Fatalf("unknown ref must fail")
	}
}

func TestStatusAndPending(t *testing.T) {
	f := newFixture(t)
	f.run()
	st, err := Status(f.dest)
	if err != nil {
		t.Fatal(err)
	}
	if st.LastID == "" || st.Objects == 0 || len(st.Manifests) != 1 {
		t.Fatalf("status incomplete: %+v", st)
	}

	// New file shows up as pending "new"; unchanged source reports none.
	write(t, filepath.Join(f.dataDir, "events", "e3.json"), []byte(`{}`), 0o644)
	pending, latest, err := Pending(f.dest, f.config, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Reason != "new" || pending[0].Path != "data/events/e3.json" {
		t.Fatalf("pending wrong: %+v (latest %s)", pending, latest.ID)
	}

	// Changed file classified as changed when size differs.
	write(t, filepath.Join(f.dataDir, "events", "e1.json"), []byte(`{"id":"e1","more":true}`+"\n"), 0o644)
	pending, _, err = Pending(f.dest, f.config, false)
	if err != nil {
		t.Fatal(err)
	}
	var reasons []string
	for _, p := range pending {
		reasons = append(reasons, p.Reason)
	}
	if len(pending) != 2 || !contains(reasons, "changed") {
		t.Fatalf("pending wrong: %+v", pending)
	}

	// After a run, nothing is pending.
	f.run()
	pending, _, err = Pending(f.dest, f.config, false)
	if err != nil || len(pending) != 0 {
		t.Fatalf("post-run pending: %v %v", pending, err)
	}
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestProofMarkerLifecycle(t *testing.T) {
	f := newFixture(t)
	f.run()
	proofInto := filepath.Join(f.root, "proof-restore")
	p, err := MarkVerified(f.dest, "latest", f.dataDir, proofInto, timeBase(9))
	if err != nil {
		t.Fatal(err)
	}
	if !p.OK || p.BackupDest != mustAbs(f.dest) {
		t.Fatalf("proof wrong: %+v", p)
	}
	got, err := ReadProof(f.dataDir)
	if err != nil || got.Manifest != p.Manifest {
		t.Fatalf("marker unreadable: %v %v", got, err)
	}
	// A not-ok marker fails closed.
	WriteProof(f.dataDir, &Proof{Version: 1, OK: false})
	if _, err := ReadProof(f.dataDir); err == nil {
		t.Fatalf("not-ok marker must fail closed")
	}
}

func TestLatestResolvesWithinSameSecond(t *testing.T) {
	f := newFixture(t)
	base := timeBase(1)
	stamp := base
	m1, err := Run(f.dest, f.config, RunOptions{Now: func() time.Time { return stamp }})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(f.dataDir, "events", "e2.json"), []byte(`{}`), 0o644)
	stamp = base.Add(300 * time.Millisecond) // same second, later run
	m2, err := Run(f.dest, f.config, RunOptions{Now: func() time.Time { return stamp }})
	if err != nil {
		t.Fatal(err)
	}
	latest, _, err := LatestManifest(f.dest)
	if err != nil {
		t.Fatal(err)
	}
	if latest.ID != m2.ID || m1.ID == m2.ID {
		t.Fatalf("latest must be the same-second later run: %s vs %s", latest.ID, m2.ID)
	}
}
