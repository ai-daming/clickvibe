package backup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// releaseSegment simulates the tiering side dropping the local copy of
// a released segment after an independent-backup proof: the catalog
// records the release and the local file is gone.
func releaseSegment(t *testing.T, f *fixture, body []byte) {
	t.Helper()
	writeTierCatalog(t, f, body, "released")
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

// seedTierMirror creates a tier destination holding the segment under
// its mirrored original-identity layout, as the Server's tiering side
// writes it — not as a content-addressed backup object.
func seedTierMirror(t *testing.T, f *fixture, body []byte) string {
	t.Helper()
	dest := filepath.Join(f.root, "tier-dest")
	p := filepath.Join(dest, filepath.FromSlash(segRel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, p, body, 0o444)
	return dest
}

func wantFor(t *testing.T, f *fixture, body []byte, mode uint32) Entry {
	t.Helper()
	return Entry{
		Path:   "data/" + segRel,
		Digest: digestOf(body),
		Size:   int64(len(body)),
		Mode:   mode,
	}
}

// requireSegmentEntry asserts a manifest covers exactly the released
// segment's bytes and carries no proof marker.
func requireSegmentEntry(t *testing.T, m *Manifest, body []byte, mode uint32) {
	t.Helper()
	want := wantFor(t, nil, body, mode)
	found := false
	for _, e := range m.Entries {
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
		t.Fatalf("released segment %s missing from manifest", want.Path)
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

	releaseSegment(t, f, body)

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
	// NewObjects covers the imported segment plus the catalog.json file
	// itself, whose recorded state legitimately changed at release.
	if second.Stats.NewObjects < 1 || second.Stats.NewBytes < int64(len(body)) {
		t.Fatalf("imported segment must cost real bytes: %+v", second.Stats)
	}
	requireSegmentEntry(t, second, body, 0o644)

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

// TestRunFirstBackupIntoEmptyDestinationCoversReleasedSegments proves
// the no-parent case: a first backup into a brand-new destination, taken
// after segments were already released, must still cover them — from a
// tier destination's mirrored layout, verified against the source's own
// catalog — instead of silently publishing an incomplete manifest.
func TestRunFirstBackupIntoEmptyDestinationCoversReleasedSegments(t *testing.T) {
	f := newFixture(t)
	body := []byte("cold-segment-before-any-backup")
	segFixture(t, f, body)
	releaseSegment(t, f, body)
	tierDest := seedTierMirror(t, f, body)

	m, err := Run(f.dest, f.config, RunOptions{FallbackDests: []string{tierDest}})
	if err != nil {
		t.Fatalf("first Run after release: %v", err)
	}
	if m.Parent != "" {
		t.Fatalf("first manifest must have no parent, got %s", m.Parent)
	}
	if m.Stats.CatalogFiles != 1 || m.Stats.CatalogBytes != int64(len(body)) {
		t.Fatalf("mirrored tier copy must be imported and visible: %+v", m.Stats)
	}
	requireSegmentEntry(t, m, body, 0o600) // no parent: the Server's segment mode applies

	out := filepath.Join(f.root, "restored-first-backup")
	f.restore(m.ID, out)
	got, err := os.ReadFile(filepath.Join(out, "data", filepath.FromSlash(segRel)))
	if err != nil {
		t.Fatalf("released segment not restored: %v", err)
	}
	if string(got) != string(body) {
		t.Fatalf("restored bytes differ: got %q want %q", got, body)
	}
	// The tier copy itself was not disturbed.
	if err := verifyMirroredObject(filepath.Join(tierDest, filepath.FromSlash(segRel)), wantFor(t, f, body, 0o600)); err != nil {
		t.Fatalf("tier mirror disturbed: %v", err)
	}
}

// TestRunFirstBackupRefusesUncoveredReleasedSegments proves the
// failure contract on the no-parent path: with no verifiable copy
// anywhere, the run fails and writes no manifest.
func TestRunFirstBackupRefusesUncoveredReleasedSegments(t *testing.T) {
	f := newFixture(t)
	body := []byte("cold-segment-nowhere-else")
	segFixture(t, f, body)
	releaseSegment(t, f, body)

	_, err := Run(f.dest, f.config, RunOptions{})
	if !errors.Is(err, ErrIncompleteSnapshot) {
		t.Fatalf("want ErrIncompleteSnapshot, got %v", err)
	}
	if _, p, err := LatestManifest(f.dest); err == nil && p != nil {
		t.Fatalf("refused first run must not publish a manifest")
	}
}

// TestRunCoversReleasedSegmentMissingFromParent proves the parent-gap
// case: the segment was offloaded and released between two backups, so
// the parent manifest never carried it; the catalog still forces
// coverage and the bytes are recovered from the tier destination.
func TestRunCoversReleasedSegmentMissingFromParent(t *testing.T) {
	f := newFixture(t)
	body := []byte("cold-segment-released-between-runs")
	first := f.run() // no segment exists yet
	segFixture(t, f, body)
	releaseSegment(t, f, body)
	tierDest := seedTierMirror(t, f, body)

	m, err := Run(f.dest, f.config, RunOptions{FallbackDests: []string{tierDest}})
	if err != nil {
		t.Fatalf("Run over parent gap: %v", err)
	}
	if m.Parent != first.ID {
		t.Fatalf("lineage broken: %s -> %s", first.ID, m.Parent)
	}
	requireSegmentEntry(t, m, body, 0o600)
	out := filepath.Join(f.root, "restored-parent-gap")
	f.restore(m.ID, out)
	got, err := os.ReadFile(filepath.Join(out, "data", filepath.FromSlash(segRel)))
	if err != nil {
		t.Fatalf("released segment not restored: %v", err)
	}
	if string(got) != string(body) {
		t.Fatalf("restored bytes differ: got %q want %q", got, body)
	}
}

// TestRunSwitchedDestinationCoversFromPreviousDest proves the
// destination-switch case: a fresh destination with no parent of its own
// reconstructs full coverage from a fallback backup destination holding
// the released segment's object, without modifying that fallback.
func TestRunSwitchedDestinationCoversFromPreviousDest(t *testing.T) {
	f := newFixture(t)
	body := []byte("cold-segment-dest-switch")
	segFixture(t, f, body)
	f.run()
	releaseSegment(t, f, body)

	oldDest := f.dest
	newDest := filepath.Join(f.root, "new-dest")
	m, err := Run(newDest, f.config, RunOptions{FallbackDests: []string{oldDest}})
	if err != nil {
		t.Fatalf("Run into switched destination: %v", err)
	}
	requireSegmentEntry(t, m, body, 0o600)
	if m.Stats.CatalogFiles != 1 {
		t.Fatalf("fallback import must be visible: %+v", m.Stats)
	}
	// The old destination was not modified beyond what it already held.
	if err := checkCatalogObject(oldDest, wantFor(t, f, body, 0o644)); err != nil {
		t.Fatalf("previous destination disturbed: %v", err)
	}
	out := filepath.Join(f.root, "restored-switched")
	f.dest = newDest
	f.restore(m.ID, out)
	f.dest = oldDest
	got, err := os.ReadFile(filepath.Join(out, "data", filepath.FromSlash(segRel)))
	if err != nil {
		t.Fatalf("released segment not restored: %v", err)
	}
	if string(got) != string(body) {
		t.Fatalf("restored bytes differ: got %q want %q", got, body)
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
	releaseSegment(t, f, body)

	// Shared catalog object destroyed, no fallback configured.
	w := wantFor(t, f, body, 0o644)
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
	// A mirrored tier copy with the wrong bytes is equally refused.
	badMirror := seedTierMirror(t, f, []byte("not-the-original-bytes"))
	if _, err := Run(f.dest, f.config, RunOptions{FallbackDests: []string{badMirror}}); !errors.Is(err, ErrIncompleteSnapshot) {
		t.Fatalf("corrupt mirrored fallback must not satisfy coverage, got %v", err)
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
	releaseSegment(t, f, body)

	w := wantFor(t, f, body, 0o644)
	if err := os.Remove(objectPath(f.dest, w.Digest)); err != nil {
		t.Fatal(err)
	}
	fb := seedFallback(t, f, w, body)

	m, err := Run(f.dest, f.config, RunOptions{FallbackDests: []string{fb}})
	if err != nil {
		t.Fatalf("Run with fallback: %v", err)
	}
	if m.Stats.CatalogFiles != 1 || m.Stats.NewObjects != 2 || m.Stats.NewBytes < int64(len(body)) {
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

// TestRunDropsLegitimatelyRetiredFiles proves the lifecycle rule: the
// issuearchive compaction and artifact lifecycle legitimately retire
// files the source once held; a missing non-segment file is reflected
// as a current-state snapshot (visible in the stats) instead of failing
// every future backup.
func TestRunDropsLegitimatelyRetiredFiles(t *testing.T) {
	f := newFixture(t)
	first := f.run()
	if err := os.Remove(filepath.Join(f.dataDir, "events", "e1.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.dataDir, "issuearchive", "abc123", "a.gz")); err != nil {
		t.Fatal(err)
	}
	second, err := Run(f.dest, f.config, RunOptions{})
	if err != nil {
		t.Fatalf("lifecycle deletions must not fail the run: %v", err)
	}
	if second.Parent != first.ID {
		t.Fatalf("lineage broken: %s -> %s", first.ID, second.Parent)
	}
	if second.Stats.DroppedFiles != 2 {
		t.Fatalf("dropped lifecycle files must be visible: %+v", second.Stats)
	}
	for _, e := range second.Entries {
		if e.Path == "data/events/e1.json" || e.Path == "data/issuearchive/abc123/a.gz" {
			t.Fatalf("retired file still in snapshot: %s", e.Path)
		}
	}
	// And the next run is unaffected — no permanent failure.
	third, err := Run(f.dest, f.config, RunOptions{})
	if err != nil {
		t.Fatalf("follow-up run failed: %v", err)
	}
	if third.Stats.DroppedFiles != 0 {
		t.Fatalf("drop must be one-shot: %+v", third.Stats)
	}
}

// TestRunRefusesUntrackedSegmentLoss proves the conservative rule for
// segments specifically: a segment that vanishes from the source with
// no catalog record at all cannot be explained by the lifecycle — the
// release path always records one — so the run refuses rather than
// paper over a possibly lost original.
func TestRunRefusesUntrackedSegmentLoss(t *testing.T) {
	f := newFixture(t)
	body := []byte("cold-segment-never-released")
	segFixture(t, f, body)
	f.run()
	if err := os.Remove(filepath.Join(f.dataDir, filepath.FromSlash(segRel))); err != nil {
		t.Fatal(err)
	}
	// The catalog record is gone too: nothing accounts for the segment.
	write(t, filepath.Join(f.dataDir, "tier", "catalog.json"), []byte("{\"version\":1,\"entries\":[]}\n"), 0o644)
	_, err := Run(f.dest, f.config, RunOptions{})
	if !errors.Is(err, ErrIncompleteSnapshot) {
		t.Fatalf("want ErrIncompleteSnapshot for untracked segment loss, got %v", err)
	}
	if !containsBounded(err.Error(), "data/"+segRel) {
		t.Fatalf("refusal must name the segment: %v", err)
	}
}

// TestRunRefusesCorruptTierCatalog proves the fail-closed rule for the
// authoritative metadata itself: a tier catalog that exists but cannot
// be parsed must stop the run, because released segments may depend on
// it and guessing would risk an incomplete snapshot.
func TestRunRefusesCorruptTierCatalog(t *testing.T) {
	f := newFixture(t)
	f.run()
	if err := os.MkdirAll(filepath.Join(f.dataDir, "tier"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(f.dataDir, "tier", "catalog.json"), []byte("{not json"), 0o644)
	if _, err := Run(f.dest, f.config, RunOptions{}); err == nil || !strings.Contains(err.Error(), "tier catalog") {
		t.Fatalf("corrupt tier catalog must refuse the run, got %v", err)
	}
}

// TestInitDestinationAcceptsPresetEmptyDirectory proves a
// pre-provisioned empty destination directory is accepted: deciding
// emptiness per-directory after creating the first layout dir would
// make every preset destination fail as "not empty".
func TestInitDestinationAcceptsPresetEmptyDirectory(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "preset-dest")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := initDestination(dest); err != nil {
		t.Fatalf("preset empty destination must be accepted: %v", err)
	}
	// And a second init on the now-initialized destination stays fine.
	if err := initDestination(dest); err != nil {
		t.Fatalf("re-init of an initialized destination must stay fine: %v", err)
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
