package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The segment layout matches the Server's issuearchive layout: segments
// live at data/issuearchive/<hash>/segments/<file>, and the hash matches
// the fixture's issuearchive directory.
const segRel = "issuearchive/abc123/segments/seg-000001.json.zst"

// writeTierCatalog records the segment in the source's tier catalog,
// like the Server's tiering side does at offload time; the release step
// flips the state without changing the recorded bytes.
func writeTierCatalog(t *testing.T, f *fixture, body []byte, state string) {
	t.Helper()
	entry := map[string]any{
		"key":    segRel,
		"sha256": digestOf(body),
		"size":   len(body),
		"state":  state,
	}
	b, err := json.Marshal(map[string]any{"version": 1, "entries": []any{entry}})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.dataDir, "tier")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "catalog.json"), b, 0o644)
}

// segFixture adds one tier segment to the data directory so manifests
// cover it like any other data file, and records it as offloaded in the
// tier catalog.
func segFixture(t *testing.T, f *fixture, body []byte) string {
	t.Helper()
	p := filepath.Join(f.dataDir, filepath.FromSlash(segRel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, p, body, 0o644)
	writeTierCatalog(t, f, body, "offloaded")
	return p
}

func digestOf(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func segWant(t *testing.T, f *fixture) SegmentWant {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dataDir, filepath.FromSlash(segRel)))
	if err != nil {
		t.Fatal(err)
	}
	return SegmentWant{Path: segRel, Digest: digestOf(b), Size: int64(len(b))}
}

func TestVerifyReleaseProofAcceptsCoveredSegments(t *testing.T) {
	f := newFixture(t)
	segFixture(t, f, []byte("cold-segment-bytes"))
	m := f.run()
	proofInto := filepath.Join(f.root, "proof-restore")
	if _, err := MarkVerified(f.dest, m.ID, f.dataDir, proofInto, timeBase(9)); err != nil {
		t.Fatalf("MarkVerified: %v", err)
	}
	if err := VerifyReleaseProof(f.dest, f.dataDir, []SegmentWant{segWant(t, f)}); err != nil {
		t.Fatalf("VerifyReleaseProof: %v", err)
	}
}

func TestVerifyReleaseProofRejectsStaleSnapshot(t *testing.T) {
	f := newFixture(t)
	segFixture(t, f, []byte("old-bytes"))
	m := f.run()
	if _, err := MarkVerified(f.dest, m.ID, f.dataDir, filepath.Join(f.root, "proof-restore"), timeBase(9)); err != nil {
		t.Fatalf("MarkVerified: %v", err)
	}
	// The segment changed after the marked snapshot; its catalog digest
	// no longer matches what the manifest covers — release must fail
	// closed and preserve the source.
	write(t, filepath.Join(f.dataDir, filepath.FromSlash(segRel)), []byte("newer-bytes"), 0o644)
	err := VerifyReleaseProof(f.dest, f.dataDir, []SegmentWant{segWant(t, f)})
	if !errors.Is(err, ErrProofMismatch) {
		t.Fatalf("want ErrProofMismatch, got %v", err)
	}
}

func TestVerifyReleaseProofRejectsWrongSource(t *testing.T) {
	f := newFixture(t)
	segFixture(t, f, []byte("bytes"))
	m := f.run()
	if _, err := MarkVerified(f.dest, m.ID, f.dataDir, filepath.Join(f.root, "proof-restore"), timeBase(9)); err != nil {
		t.Fatalf("MarkVerified: %v", err)
	}
	other := filepath.Join(f.root, "other-data")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := VerifyReleaseProof(f.dest, other, []SegmentWant{segWant(t, f)}); !errors.Is(err, ErrProofMismatch) {
		t.Fatalf("want ErrProofMismatch for foreign data dir, got %v", err)
	}
	// A legacy marker without a source binding cannot be attributed.
	p, err := ReadProof(f.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	p.SourceDataDir = ""
	if err := WriteProof(f.dataDir, p); err != nil {
		t.Fatal(err)
	}
	if err := VerifyReleaseProof(f.dest, f.dataDir, []SegmentWant{segWant(t, f)}); !errors.Is(err, ErrProofMismatch) {
		t.Fatalf("want ErrProofMismatch for legacy marker, got %v", err)
	}
}

func TestVerifyReleaseProofRejectsLostBackup(t *testing.T) {
	f := newFixture(t)
	segFixture(t, f, []byte("bytes"))
	m := f.run()
	if _, err := MarkVerified(f.dest, m.ID, f.dataDir, filepath.Join(f.root, "proof-restore"), timeBase(9)); err != nil {
		t.Fatalf("MarkVerified: %v", err)
	}
	w := segWant(t, f)
	if err := os.Remove(objectPath(f.dest, w.Digest)); err != nil {
		t.Fatal(err)
	}
	if err := VerifyReleaseProof(f.dest, f.dataDir, []SegmentWant{w}); !errors.Is(err, ErrProofMismatch) {
		t.Fatalf("want ErrProofMismatch after object loss, got %v", err)
	}
}

func TestCheckIndependent(t *testing.T) {
	root := t.TempDir()
	backup := filepath.Join(root, "backup-dest")
	tier := filepath.Join(root, "tier-dest")
	for _, d := range []string{backup, tier} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Same host directories share one filesystem device: independence
	// cannot be determined, so the check must fail closed.
	if err := CheckIndependent(backup, tier); !errors.Is(err, ErrNotIndependent) {
		t.Fatalf("same-device destinations must fail closed, got %v", err)
	}
	// Same path and nesting are the same storage by construction.
	if err := CheckIndependent(backup, backup); !errors.Is(err, ErrNotIndependent) {
		t.Fatalf("equal paths must fail, got %v", err)
	}
	if err := CheckIndependent(backup, root); !errors.Is(err, ErrNotIndependent) {
		t.Fatalf("nested paths must fail, got %v", err)
	}
	// A destination that does not exist is undeterminable, not free.
	if err := CheckIndependent(backup, filepath.Join(root, "missing")); !errors.Is(err, ErrNotIndependent) {
		t.Fatalf("missing location must fail closed, got %v", err)
	}
}

// TestReleasedSnapshotRestoresItsCoverage proves the acceptance point:
// after tiering releases the local segment copies, an earlier marked
// snapshot still restores every released segment's exact bytes from the
// independent backup alone — no tier destination, no live source.
func TestReleasedSnapshotRestoresItsCoverage(t *testing.T) {
	f := newFixture(t)
	body := []byte("cold-segment-bytes-v1")
	segFixture(t, f, body)
	m := f.run()
	if _, err := MarkVerified(f.dest, m.ID, f.dataDir, filepath.Join(f.root, "proof-restore"), timeBase(9)); err != nil {
		t.Fatalf("MarkVerified: %v", err)
	}
	if err := VerifyReleaseProof(f.dest, f.dataDir, []SegmentWant{segWant(t, f)}); err != nil {
		t.Fatalf("pre-release proof: %v", err)
	}
	// Simulate the tier release: the catalog flips the segment's state
	// and the local copies are gone; the tier destination (never
	// consulted below) holds its own copy.
	writeTierCatalog(t, f, body, "released")
	local := filepath.Join(f.dataDir, filepath.FromSlash(segRel))
	if err := os.Remove(local); err != nil {
		t.Fatal(err)
	}
	// The marked snapshot was taken while the segment still existed
	// locally, so it still carries its bytes.
	out := filepath.Join(f.root, "isolated-restore")
	f.restore(m.ID, out)
	got, err := os.ReadFile(filepath.Join(out, "data", filepath.FromSlash(segRel)))
	if err != nil {
		t.Fatalf("released segment not in restore: %v", err)
	}
	if string(got) != string(body) {
		t.Fatalf("restored segment bytes differ: got %q want %q", got, body)
	}
	// Release does not invalidate the marker: the proof still vouches
	// for the manifest covering the released digest, because the backup
	// destination independently holds those bytes.
	released := SegmentWant{Path: segRel, Digest: digestOf(body), Size: int64(len(body))}
	if err := VerifyReleaseProof(f.dest, f.dataDir, []SegmentWant{released}); err != nil {
		t.Fatalf("post-release proof must still hold from the backup alone: %v", err)
	}
}
