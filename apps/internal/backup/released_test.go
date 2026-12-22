package backup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// releaseSegment simulates the tiering side dropping the local copy of
// a released segment after an independent-backup proof.
func releaseSegment(t *testing.T, f *fixture) {
	t.Helper()
	if err := os.Remove(filepath.Join(f.dataDir, filepath.FromSlash(segRel))); err != nil {
		t.Fatal(err)
	}
}

// seedFallback creates a fallback destination holding exactly one
// verified object for want. It writes through a temporary file and
// renames, like the store does, so the bytes are what a real
// independently maintained backup would contain.
func seedFallback(t *testing.T, f *fixture, want Entry, body []byte) string {
	t.Helper()
	dest := filepath.Join(f.root, "fallback-dest")
	if err := initDestination(dest); err != nil {
		t.Fatal(err)
	}
	p := objectPath(dest, want.Digest)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	tmp, err := os.CreateTemp(filepath.Join(dest, tempDir), "seed-*")
	if err != nil {
		t.Fatal(err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		t.Fatal(err)
	}
	if err := tmp.Chmod(0o444); err != nil {
		tmp.Close()
		t.Fatal(err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpName, p); err != nil {
		t.Fatal(err)
	}
	return dest
}

func wantFor(t *testing.T, f *fixture, body []byte) Entry {
	t.Helper()
	return Entry{
		Path:   "data/" + segRel,
		Digest: digestOf(body),
		Size:   int64(len(body)),
		Mode:   0o644,
	}
}

// TestRunAfterReleaseCoversSegmentsFromCatalog proves the core scenario:
// after tiering releases the local segment copies, the next backup still
// publishes a complete snapshot by covering the missing segments from
// the verified shared catalog, and that snapshot restores to the exact
// original bytes.
func TestRunAfterReleaseCoversSegmentsFromCatalog(t *testing.T) {
	f := newFixture(t)
	body := []byte("cold-segment-bytes-released")
	segFixture(t, f, body)
	first := f.run()

	releaseSegment(t, f)

	second, err := Run(f.dest, f.config, RunOptions{})
	if err != nil {
		t.Fatalf("Run after release: %v", err)
	}
	if second.Parent != first.ID {
		t.Fatalf("lineage broken: %s -> %s", first.ID, second.Parent)
	}
	if second.Stats.CatalogFiles != 1 || second.Stats.CatalogBytes != int64(len(body)) {
		t.Fatalf("catalog coverage not visible in stats: %+v", second.Stats)
	}
	if second.Stats.NewObjects != 0 || second.Stats.NewBytes != 0 {
		t.Fatalf("catalog coverage must not cost new bytes: %+v", second.Stats)
	}
	want := wantFor(t, f, body)
	found := false
	for _, e := range second.Entries {
		if e.Path == want.Path {
			found = true
			if e != want {
				t.Fatalf("catalog entry differs: got %+v want %+v", e, want)
			}
		}
		// The snapshot must stay self-contained: no pointer to the
		// original backup destination may ride along.
		if e.Path == proofMarkerEntryPath {
			t.Fatalf("release-proof marker must not enter a snapshot")
		}
	}
	if !found {
		t.Fatalf("released segment %s missing from new manifest", want.Path)
	}

	out := filepath.Join(f.root, "restored-after-release")
	m := f.restore(second.ID, out)
	got, err := os.ReadFile(filepath.Join(out, "data", filepath.FromSlash(segRel)))
	if err != nil {
		t.Fatalf("released segment not restored: %v", err)
	}
	if string(got) != string(body) {
		t.Fatalf("restored bytes differ: got %q want %q", got, body)
	}
	if len(m.Entries) != len(second.Entries) {
		t.Fatalf("restore entry count differs")
	}
}

// TestRunAfterReleaseRefusesUnverifiableSegments proves the failure
// contract: when the shared catalog can no longer serve a released
// segment and no fallback destination can, the run fails and writes no
// manifest — an incomplete snapshot is never published.
func TestRunAfterReleaseRefusesUnverifiableSegments(t *testing.T) {
	f := newFixture(t)
	body := []byte("cold-segment-bytes")
	segFixture(t, f, body)
	f.run()
	releaseSegment(t, f)

	// Shared catalog object destroyed, no fallback configured.
	w := wantFor(t, f, body)
	if err := os.Remove(objectPath(f.dest, w.Digest)); err != nil {
		t.Fatal(err)
	}
	before, _, err := LatestManifest(f.dest)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Run(f.dest, f.config, RunOptions{})
	if !errors.Is(err, ErrIncompleteSnapshot) {
		t.Fatalf("want ErrIncompleteSnapshot, got %v", err)
	}
	if !containsBounded(err.Error(), w.Path, w.Digest) {
		t.Fatalf("refusal must name the segment and digest: %v", err)
	}
	after, _, err := LatestManifest(f.dest)
	if err != nil {
		t.Fatal(err)
	}
	if after.ID != before.ID {
		t.Fatalf("refused run must not publish a manifest: %s -> %s", before.ID, after.ID)
	}

	// A fallback exists but its object is corrupt: still refused.
	bad := seedFallback(t, f, w, []byte("not-the-original-bytes"))
	if _, err := Run(f.dest, f.config, RunOptions{FallbackDests: []string{bad}}); !errors.Is(err, ErrIncompleteSnapshot) {
		t.Fatalf("corrupt fallback must not satisfy coverage, got %v", err)
	}
}

// TestRunAfterReleaseRecoversFromIndependentFallback proves the
// disaster path: the shared catalog object is lost, but a separately
// maintained backup destination still holds verifiable bytes — the run
// recovers the segment into the shared catalog and the new snapshot
// restores byte-identically.
func TestRunAfterReleaseRecoversFromIndependentFallback(t *testing.T) {
	f := newFixture(t)
	body := []byte("cold-segment-bytes-disaster")
	segFixture(t, f, body)
	f.run()
	releaseSegment(t, f)

	w := wantFor(t, f, body)
	if err := os.Remove(objectPath(f.dest, w.Digest)); err != nil {
		t.Fatal(err)
	}
	fb := seedFallback(t, f, w, body)

	m, err := Run(f.dest, f.config, RunOptions{FallbackDests: []string{fb}})
	if err != nil {
		t.Fatalf("Run with fallback: %v", err)
	}
	if m.Stats.CatalogFiles != 1 || m.Stats.NewObjects != 1 || m.Stats.NewBytes != int64(len(body)) {
		t.Fatalf("fallback recovery not visible in stats: %+v", m.Stats)
	}
	// The recovered object now lives (verified) in the shared catalog.
	if err := checkCatalogObject(f.dest, w); err != nil {
		t.Fatalf("recovered object does not verify: %v", err)
	}
	// And the fallback itself was not modified.
	if err := checkCatalogObject(fb, w); err != nil {
		t.Fatalf("fallback object disturbed: %v", err)
	}
	out := filepath.Join(f.root, "restored-from-fallback")
	f.restore(m.ID, out)
	got, err := os.ReadFile(filepath.Join(out, "data", filepath.FromSlash(segRel)))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(body) {
		t.Fatalf("restored bytes differ: got %q want %q", got, body)
	}
}

// TestRunRefusesUnexpectedLocalLoss proves the conservative rule: a
// source file that disappears without being releasable segment content
// is never papered over from the catalog — the run refuses.
func TestRunRefusesUnexpectedLocalLoss(t *testing.T) {
	f := newFixture(t)
	f.run()
	if err := os.Remove(filepath.Join(f.dataDir, "events", "e1.json")); err != nil {
		t.Fatal(err)
	}
	_, err := Run(f.dest, f.config, RunOptions{})
	if !errors.Is(err, ErrIncompleteSnapshot) {
		t.Fatalf("want ErrIncompleteSnapshot for non-releasable loss, got %v", err)
	}
	if !containsBounded(err.Error(), "data/events/e1.json") {
		t.Fatalf("refusal must name the missing file: %v", err)
	}
}

// TestSnapshotExcludesProofMarker proves the self-containment invariant
// directly: the marker file exists in the live data directory and is
// used for release gating, but never enters any snapshot.
func TestSnapshotExcludesProofMarker(t *testing.T) {
	f := newFixture(t)
	segFixture(t, f, []byte("bytes"))
	m := f.run()
	if _, err := MarkVerified(f.dest, m.ID, f.dataDir, filepath.Join(f.root, "proof-restore"), timeBase(9)); err != nil {
		t.Fatalf("MarkVerified: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.dataDir, filepath.FromSlash(ProofMarkerName))); err != nil {
		t.Fatalf("marker must exist in the live data dir: %v", err)
	}
	second := f.run()
	for _, e := range second.Entries {
		if e.Path == proofMarkerEntryPath {
			t.Fatalf("marker entered snapshot")
		}
	}
	out := filepath.Join(f.root, "restored-no-marker")
	f.restore("latest", out)
	if _, err := os.Stat(filepath.Join(out, "data", filepath.FromSlash(ProofMarkerName))); !os.IsNotExist(err) {
		t.Fatalf("restored installation carries a marker pointing at the original target: %v", err)
	}
}

func containsBounded(s string, subs ...string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}
