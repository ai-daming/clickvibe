package server

// #644 tiering: offload/catalog/on-demand retrieval over the existing
// segment store. These tests use isolated destinations only; real
// off-host enablement is an operator action, not covered here.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/backup"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// tierPack builds one delivered issue with two big bodies, packs it into
// the compressed archive with segments, and returns the server plus the
// segment file names.
func tierPack(t *testing.T) (*Server, []string, map[string]string) {
	s, _, _, names, digests := tierPackFull(t)
	return s, names, digests
}

// tierPackFull is tierPack with the fixture host and the claim key, for
// tests that need a host-backed Server on the restored tree or must
// derive archived event identities.
func tierPackFull(t *testing.T) (*Server, *fixture, string, []string, map[string]string) {
	t.Helper()
	s, f, _, _ := setup(t, false)
	s.segMaxOriginal = 1 << 20
	j, _ := finishIssue(t, s, f)
	big1, d1 := segTestBody(t, int(segBodyMin)+4096)
	big2, d2 := segTestBody(t, int(segBodyMin)+8192)
	if err := s.Log(context.Background(), j.Claim, p.Event{ID: "t1", Agent: "w", Role: "worker", Kind: "model_out", To: "1/1", Text: big1, Session: p.RunSession(j.Claim)}); err != nil {
		t.Fatal(err)
	}
	if err := s.Log(context.Background(), j.Claim, p.Event{ID: "t2", Agent: "w", Role: "worker", Kind: "model_out", To: "2/2", Text: big2, Session: p.RunSession(j.Claim)}); err != nil {
		t.Fatal(err)
	}
	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	pack := filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile)
	a, have, err := loadArchive(pack)
	if err != nil || !have {
		t.Fatalf("archive: %v have=%v", err, have)
	}
	if len(a.Segments) < 2 {
		t.Fatalf("expected packed segments, got %d", len(a.Segments))
	}
	names := make([]string, 0, len(a.Segments))
	for _, seg := range a.Segments {
		names = append(names, seg.File)
	}
	return s, f, j.Claim, names, map[string]string{"t1": d1, "t2": d2}
}

// tierDev returns the st_dev of a path, or 0 when unknown.
func tierDev(path string) uint64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	if s, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(s.Dev)
	}
	return 0
}

// tierCrossRoot creates a directory on a filesystem different from the
// default temp dir, standing in for an independently provisioned mount.
// CheckIndependent rejects two destinations on one device, so any test
// that exercises the release gate's success or coverage paths needs a
// genuinely cross-device pair; without one the test skips rather than
// pretending the gate passed. The directory is removed at cleanup.
func tierCrossRoot(t *testing.T, name string) string {
	t.Helper()
	base := tierDev(t.TempDir())
	for _, c := range []string{"/dev/shm", "/tmp", "/var/tmp"} {
		if tierDev(c) == 0 || tierDev(c) == base {
			continue
		}
		d := filepath.Join(c, fmt.Sprintf("clickvibe-tier-%d-%s", os.Getpid(), name))
		os.RemoveAll(d)
		if err := os.MkdirAll(d, 0o700); err != nil {
			continue
		}
		t.Cleanup(func() { os.RemoveAll(d) })
		return d
	}
	t.Skipf("no cross-device directory available next to %s; release-gate paths need one", name)
	return ""
}

// tierWriteProof builds a real independent backup of the server data
// directory in dest (which must be cross-device from the tier
// destination) and writes the verified proof marker through the backup
// package: exactly what an operator's backup run produces.
func tierWriteProof(t *testing.T, s *Server, dest string) {
	t.Helper()
	work := t.TempDir()
	cfg := filepath.Join(work, "server.json")
	if err := os.WriteFile(cfg, []byte(fmt.Sprintf(`{"data_dir":%q,"projects":[]}`, s.root)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := backup.Run(dest, cfg, backup.RunOptions{Now: func() time.Time { return s.now().UTC() }}); err != nil {
		t.Fatalf("backup.Run: %v", err)
	}
	if _, err := backup.MarkVerified(dest, "latest", s.root, filepath.Join(work, "proof-restore"), s.now()); err != nil {
		t.Fatalf("backup.MarkVerified: %v", err)
	}
}

// writeRawProof writes a marker directly, without a manifest behind it:
// enough to exercise the gates that run before manifest coverage.
func writeRawProof(t *testing.T, s *Server, dest, source string) {
	t.Helper()
	if err := backup.WriteProof(source, &backup.Proof{
		Version: 1, OK: true, BackupDest: dest, Manifest: "manifest-x",
		VerifiedAt: s.now().UTC().Format(time.RFC3339), SourceDataDir: source,
	}); err != nil {
		t.Fatal(err)
	}
}

// tamperSource rewrites the marker's bound source after a real proof.
func tamperSource(t *testing.T, s *Server, source string) {
	t.Helper()
	p, err := backup.ReadProof(s.root)
	if err != nil {
		t.Fatal(err)
	}
	p.SourceDataDir = source
	if err := backup.WriteProof(s.root, p); err != nil {
		t.Fatal(err)
	}
}

func tierModTimes(t *testing.T, dir string, names []string) map[string]time.Time {
	t.Helper()
	out := map[string]time.Time{}
	for _, n := range names {
		info, err := os.Stat(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		out[n] = info.ModTime()
	}
	return out
}

func tierDestSegDir(t *testing.T, s *Server) string {
	t.Helper()
	return filepath.Join(s.TierStatus().Destination, "issuearchive", hash("demo", "opaque"), "segments")
}

func TestTierDefaultLocalRetention(t *testing.T) {
	t.Parallel()
	s, _, _ := tierPack(t)
	st := s.TierStatus()
	if st.Destination != "" || st.ReleaseEnabled {
		t.Fatalf("default state: %+v", st)
	}
	if st.LocalFreeBytes <= 0 {
		t.Fatalf("local capacity not reported: %+v", st)
	}
	if _, err := s.TierOffloadIssue(context.Background(), "demo", "opaque"); err == nil || !strings.Contains(err.Error(), reasonDestUnset) {
		t.Fatalf("offload without destination: %v", err)
	}
	if _, err := s.TierReleaseIssue("demo", "opaque"); err == nil || !strings.Contains(err.Error(), reasonReleaseOff) {
		t.Fatalf("release without enablement: %v", err)
	}
	seg := filepath.Join(s.segDir("demo", "opaque"), "seg-000001.json.zst")
	if _, err := os.Stat(seg); err != nil {
		t.Fatalf("local original must be retained: %v", err)
	}
}

func TestTierOffloadIncrementalAndResume(t *testing.T) {
	t.Parallel()
	s, names, _ := tierPack(t)
	dest := t.TempDir()
	if err := s.TierSetDestination(dest); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TierOffloadAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	dd := tierDestSegDir(t, s)
	st := s.TierStatus()
	if st.OffloadedCount != len(names) || st.OffloadedBytes <= 0 {
		t.Fatalf("offload status: %+v", st)
	}
	mt1 := tierModTimes(t, dd, names)

	// A repeat round is incremental: everything is already verified at
	// the destination, so no destination file is touched again.
	if _, err := s.TierOffloadIssue(context.Background(), "demo", "opaque"); err != nil {
		t.Fatal(err)
	}
	mt2 := tierModTimes(t, dd, names)
	for n := range mt1 {
		if !mt1[n].Equal(mt2[n]) {
			t.Fatalf("incremental round rewrote %s", n)
		}
	}
	// No duplicate records on retry.
	if c := s.tierCatalogCount(t); c != len(names) {
		t.Fatalf("catalog entries %d, want %d", c, len(names))
	}

	// Breakpoint resume: a lost destination copy and catalog entry for
	// one segment is re-copied alone; the others stay untouched.
	victim := names[0]
	os.Remove(filepath.Join(dd, victim))
	s.tierDropEntry(t, victim)
	if _, err := s.TierOffloadIssue(context.Background(), "demo", "opaque"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dd, victim)); err != nil {
		t.Fatalf("victim not resumed: %v", err)
	}
	mt3 := tierModTimes(t, dd, names)
	for _, n := range names[1:] {
		if !mt2[n].Equal(mt3[n]) {
			t.Fatalf("resume rewrote unrelated %s", n)
		}
	}
	if c := s.tierCatalogCount(t); c != len(names) {
		t.Fatalf("resume duplicated catalog entries: %d", c)
	}
}

func TestTierDestUnusableFailsLoudly(t *testing.T) {
	t.Parallel()
	s, names, _ := tierPack(t)
	// A destination under a regular file cannot exist: configuration
	// itself fails, before any byte moves.
	file := filepath.Join(t.TempDir(), "f")
	os.WriteFile(file, []byte("x"), 0o600)
	if err := s.TierSetDestination(filepath.Join(file, "sub")); err == nil {
		t.Fatal("destination under a file was accepted")
	}
	// A destination whose managed temp root vanished mid-life fails the
	// copy round: the local originals are untouched and the failure is
	// recorded with a fixed reason.
	dest := t.TempDir()
	if err := s.TierSetDestination(dest); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(filepath.Join(dest, tierDestTemp))
	if _, err := s.TierOffloadIssue(context.Background(), "demo", "opaque"); err == nil {
		t.Fatal("offload succeeded without a temp root")
	}
	for _, n := range names {
		if _, err := os.Stat(filepath.Join(s.segDir("demo", "opaque"), n)); err != nil {
			t.Fatalf("source %s lost on failed offload: %v", n, err)
		}
	}
	if st := s.TierStatus(); st.LastError == "" || st.OffloadedCount != 0 {
		t.Fatalf("failure not visible in status: %+v", st)
	}
}

func TestTierReleaseFailClosedAndRetrieve(t *testing.T) {
	t.Parallel()
	s, names, digests := tierPack(t)
	dest := t.TempDir()
	other := tierCrossRoot(t, "backup-dest")
	if err := s.TierSetDestination(dest); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TierOffloadIssue(context.Background(), "demo", "opaque"); err != nil {
		t.Fatal(err)
	}
	dd := tierDestSegDir(t, s)
	seg := func(n string) string { return filepath.Join(s.segDir("demo", "opaque"), n) }

	// Explicit enablement first: without it nothing else is examined.
	if _, err := s.TierReleaseIssue("demo", "opaque"); err == nil || !strings.Contains(err.Error(), reasonReleaseOff) {
		t.Fatalf("release without enablement: %v", err)
	}
	s.TierSetReleaseEnabled(true)
	// No proof: fail closed.
	if _, err := s.TierReleaseIssue("demo", "opaque"); err == nil || !strings.Contains(err.Error(), reasonBackupUnverified) {
		t.Fatalf("release without proof: %v", err)
	}
	// Proof pointing at the tier destination itself: ambiguous, fail
	// closed through the shared CheckIndependent before any manifest is
	// read; a bare marker (no manifest behind it) is enough to reach it.
	writeRawProof(t, s, dest, s.root)
	if _, err := s.TierReleaseIssue("demo", "opaque"); err == nil || !strings.Contains(err.Error(), reasonNotIndependent) {
		t.Fatalf("release with same-destination proof: %v", err)
	}
	// Proof bound to another data_dir: fail closed even though the
	// manifest itself would verify.
	tierWriteProof(t, s, other)
	tamperSource(t, s, filepath.Join(other, "elsewhere"))
	if _, err := s.TierReleaseIssue("demo", "opaque"); err == nil || !strings.Contains(err.Error(), reasonProofMismatch) {
		t.Fatalf("release with foreign data_dir proof: %v", err)
	}
	// Manifest swapped under the proof: coverage fails closed.
	tierWriteProof(t, s, other)
	ms, _, err := backup.ListManifests(other)
	if err != nil || len(ms) == 0 {
		t.Fatalf("list manifests: %v %v", ms, err)
	}
	mpath := filepath.Join(other, "manifests", "manifest-"+ms[len(ms)-1].ID+".json")
	origManifest, _ := os.ReadFile(mpath)
	os.WriteFile(mpath, []byte("{}"), 0o600)
	if _, err := s.TierReleaseIssue("demo", "opaque"); err == nil || !strings.Contains(err.Error(), reasonProofMismatch) {
		t.Fatalf("release with swapped manifest: %v", err)
	}
	os.WriteFile(mpath, origManifest, 0o600)
	// A segment whose local bytes no longer match the proven manifest
	// (rewritten/recompressed after the backup) is never released.
	tierWriteProof(t, s, other)
	victim := seg(names[0])
	orig, _ := os.ReadFile(victim)
	os.WriteFile(victim, append([]byte("x"), orig...), 0o600)
	if _, err := s.TierReleaseIssue("demo", "opaque"); err == nil || !strings.Contains(err.Error(), reasonDigestMismatch) {
		t.Fatalf("release passed with uncovered segment bytes: %v", err)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("uncovered segment deleted: %v", err)
	}
	// Restore the exact bytes via the verified tier copy, then corrupt
	// every backup object: release must fail closed.
	if _, err := s.TierRetrieve("demo", "opaque", names[0]); err != nil {
		t.Fatal(err)
	}
	// Corrupt one backup object the marker's manifest covers: release
	// must fail closed (the store keeps objects read-only, so chmod
	// first or the corruption would silently not land).
	pf, err := backup.ReadProof(s.root)
	if err != nil {
		t.Fatal(err)
	}
	m2, err := backup.LoadManifest(filepath.Join(other, "manifests", "manifest-"+pf.Manifest+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var segDigest string
	for _, e := range m2.Entries {
		if strings.HasSuffix(e.Path, ".json.zst") {
			segDigest = e.Digest
			break
		}
	}
	if segDigest == "" {
		t.Fatal("marker manifest covers no segment")
	}
	objPath := filepath.Join(other, "objects", segDigest[:2], segDigest)
	os.Chmod(objPath, 0o600)
	if werr := os.WriteFile(objPath, []byte("junk"), 0o600); werr != nil {
		t.Fatalf("corrupt object: %v", werr)
	}
	if _, err := s.TierReleaseIssue("demo", "opaque"); err == nil || !strings.Contains(err.Error(), reasonProofMismatch) {
		t.Fatalf("release with corrupt backup objects: %v", err)
	}
	for _, n := range names {
		if _, err := os.Stat(seg(n)); err != nil {
			t.Fatalf("fail-closed release deleted %s", n)
		}
	}
	// Enabled, independently verified proof: release succeeds.
	other = tierCrossRoot(t, "backup-dest-fresh")
	tierWriteProof(t, s, other)
	st, err := s.TierReleaseIssue("demo", "opaque")
	if err != nil {
		t.Fatal(err)
	}
	if st.ReleasedCount != len(names) || st.ReleasedBytes <= 0 {
		t.Fatalf("release status: %+v", st)
	}
	for _, n := range names {
		if _, err := os.Stat(seg(n)); !os.IsNotExist(err) {
			t.Fatalf("released %s still present: %v", n, err)
		}
	}
	if c := s.tierCatalogCount(t); c != len(names) {
		t.Fatalf("release changed catalog cardinality: %d", c)
	}
	// A repeat release is a no-op, never a duplicate record.
	if _, err = s.TierReleaseIssue("demo", "opaque"); err != nil {
		t.Fatal(err)
	}
	if c := s.tierCatalogCount(t); c != len(names) {
		t.Fatalf("repeat release duplicated entries: %d", c)
	}

	// On-demand retrieval through the ordinary reader: the archive is
	// byte-identical again, with the original digests intact.
	pack := filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile)
	a, have, err := loadArchive(pack)
	if err != nil || !have {
		t.Fatalf("post-release read: %v", err)
	}
	for _, e := range a.Events {
		if d, ok := digests[e.ID]; ok {
			sum := sha256hex([]byte(e.Text))
			if sum != d {
				t.Fatalf("event %s digest %s, want %s", e.ID, sum, d)
			}
		}
	}
	for _, n := range names {
		if _, err := os.Stat(seg(n)); err != nil {
			t.Fatalf("retrieval did not restore %s: %v", n, err)
		}
	}

	// A corrupt destination copy is a loud failure, not silent success.
	v2 := names[0]
	os.Remove(seg(v2))
	os.WriteFile(filepath.Join(dd, v2), []byte("corrupt"), 0o600)
	if _, _, err := loadArchive(pack); err == nil {
		t.Fatal("corrupt destination copy read as success")
	}
}

func TestTierRetrieveUnknownSegmentFailsLoudly(t *testing.T) {
	t.Parallel()
	s, _, _ := tierPack(t)
	dest := t.TempDir()
	if err := s.TierSetDestination(dest); err != nil {
		t.Fatal(err)
	}
	seg := filepath.Join(s.segDir("demo", "opaque"), "seg-000099.json.zst")
	if _, err := s.TierRetrieve("demo", "opaque", "seg-000099.json.zst"); err == nil || !strings.Contains(err.Error(), reasonNotOffloaded) {
		t.Fatalf("retrieve without a catalog record: %v", err)
	}
	if _, err := os.Stat(seg); !os.IsNotExist(err) {
		t.Fatal("failed retrieve materialized a file")
	}
	// Single remaining copy lost after release: loud error, no false
	// success, nothing fabricated.
	other := tierCrossRoot(t, "backup-dest-single")
	s.TierSetReleaseEnabled(true)
	tierWriteProof(t, s, other)
	if _, err := s.TierOffloadIssue(context.Background(), "demo", "opaque"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TierReleaseIssue("demo", "opaque"); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(filepath.Join(tierDestSegDir(t, s)))
	if _, _, err := loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile)); err == nil {
		t.Fatal("missing only copy read as success")
	}
}

func (s *Server) tierCatalogCount(t *testing.T) int {
	t.Helper()
	s.tierMu.Lock()
	defer s.tierMu.Unlock()
	c, err := s.tierState()
	if err != nil {
		t.Fatal(err)
	}
	return len(c.Entries)
}

func (s *Server) tierDropEntry(t *testing.T, file string) {
	t.Helper()
	s.tierMu.Lock()
	defer s.tierMu.Unlock()
	c, err := s.tierState()
	if err != nil {
		t.Fatal(err)
	}
	kept := c.Entries[:0]
	for _, e := range c.Entries {
		if e.File != file {
			kept = append(kept, e)
		}
	}
	c.Entries = kept
	if err := s.tierSave(c); err != nil {
		t.Fatal(err)
	}
}

func sha256hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// TestTierReleaseThenOfflineRestore is the end-to-end acceptance path:
// offload, independently verify a backup, release the redundant local
// segments, take a NEW incremental snapshot that must still cover the
// released segments, make the tier destination unavailable, and recover
// everything from the backup destination alone in an isolated empty
// directory: original segment bytes, rebuilt index, and a query by the
// original event identity. This is an isolated-destination proof, not a
// real off-host enablement.
func TestTierReleaseThenOfflineRestore(t *testing.T) {
	t.Parallel()
	s, _, claim, names, digests := tierPackFull(t)
	ctx := context.Background()
	tierDest := t.TempDir()
	backupDest := tierCrossRoot(t, "e2e-backup")
	if err := s.TierSetDestination(tierDest); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TierOffloadIssue(ctx, "demo", "opaque"); err != nil {
		t.Fatal(err)
	}
	// Keep the original segment bytes for the final byte-level check.
	orig := map[string][]byte{}
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(s.segDir("demo", "opaque"), n))
		if err != nil {
			t.Fatal(err)
		}
		orig[n] = b
	}
	// First snapshot + verified marker, then release.
	tierWriteProof(t, s, backupDest)
	s.TierSetReleaseEnabled(true)
	st, err := s.TierReleaseIssue("demo", "opaque")
	if err != nil {
		t.Fatal(err)
	}
	if st.ReleasedCount != len(names) {
		t.Fatalf("release: %+v", st)
	}

	// Post-release incremental snapshot: the released segments are gone
	// locally, so the new manifest must cover them from the verified
	// shared catalog, writing no new bytes.
	cfgDir := t.TempDir()
	cfg := filepath.Join(cfgDir, "server.json")
	cfgBody := map[string]any{"data_dir": s.root}
	b, _ := json.Marshal(cfgBody)
	os.WriteFile(cfg, b, 0o600)
	m2, err := backup.Run(backupDest, cfg, backup.RunOptions{Now: func() time.Time {
		return s.now().UTC().Add(time.Minute)
	}})
	if err != nil {
		t.Fatalf("post-release snapshot: %v", err)
	}
	// Incremental: only the metadata that legitimately changed (the tier
	// catalog now records the releases) is written again; the released
	// segments' objects are reused, never rewritten.
	if m2.Parent == "" || m2.Stats.NewObjects > 2 {
		t.Fatalf("post-release snapshot not incremental: %+v", m2.Stats)
	}
	segDigests := map[string]string{}
	for _, e := range m2.Entries {
		if strings.HasSuffix(e.Path, ".json.zst") {
			segDigests[e.Path] = e.Digest
		}
	}
	for _, n := range names {
		key := "data/issuearchive/" + hash("demo", "opaque") + "/segments/" + n
		want := sha256hex(orig[n])
		if segDigests[key] != want {
			t.Fatalf("post-release manifest covers %s as %q, want %s", key, segDigests[key], want)
		}
	}
	if got := m2.Stats.CatalogFiles; got != len(names) {
		t.Fatalf("catalog files %d, want %d", got, len(names))
	}

	// The tier destination becomes unavailable: destroy it entirely.
	if err := os.RemoveAll(tierDest); err != nil {
		t.Fatal(err)
	}
	// Offline recovery from the backup destination alone, into an
	// isolated empty directory.
	target := t.TempDir()
	if _, err := backup.Restore(backupDest, "latest", target, backup.RestoreOptions{}); err != nil {
		t.Fatalf("offline restore: %v", err)
	}
	for _, n := range names {
		restored := filepath.Join(target, "data", "issuearchive", hash("demo", "opaque"), "segments", n)
		b, err := os.ReadFile(restored)
		if err != nil {
			t.Fatalf("restored segment %s: %v", n, err)
		}
		if string(b) != string(orig[n]) {
			t.Fatalf("restored segment %s bytes differ", n)
		}
	}

	// A fresh Server on the restored data directory rebuilds the index
	// and answers a query by the original event identity.
	s2, err := New(filepath.Join(target, "data"), []p.Project{{Name: "demo", Kind: "local", Path: filepath.Join(target, "project", "demo"), Base: "main"}}, map[string]p.Host{"demo": new(nopHost)}, true)
	if err != nil {
		t.Fatalf("server on restored tree: %v", err)
	}
	if _, err := s2.RebuildLogIndex(ctx); err != nil {
		t.Fatalf("index rebuild on restored tree: %v", err)
	}
	// Rebuild the original t1 body the same way tierPackFull made it and
	// search a mid-body term: the hit must come back under the original
	// event ID with the identical body.
	b1, d1 := segTestBody(t, int(segBodyMin)+4096)
	if d1 != digests["t1"] {
		t.Fatalf("body reconstruction drifted: %s != %s", d1, digests["t1"])
	}
	page, err := s2.SearchLogs(ctx, p.LogQuery{Project: "demo", Issue: "opaque", Text: b1[100:140]})
	if err != nil {
		t.Fatalf("query on restored tree: %v", err)
	}
	// The archive stores the event under its original identity's
	// deterministic derived ID: hash(claim, authored ID). The restored
	// tree must answer that identity with the byte-identical body.
	wantID := hash(claim, "t1")
	found := false
	for _, it := range page.Events {
		if it.ID == wantID && it.To == "1/1" && it.Session == p.RunSession(claim) {
			// The hit only appears when the restored segment decoded to
			// the exact body (the search matches the body text and the
			// archive fingerprint re-verification passed inside the
			// reader); the excerpt proves the served body bytes.
			if !strings.Contains(it.Summary, b1[100:140]) {
				t.Fatalf("hit %s excerpt does not carry the body term: %q", wantID, it.Summary)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("original event t1 not recoverable by identity: %+v", page)
	}
}

// nopHost is the minimal host stand-in for a restored installation that
// only serves archived log queries.
type nopHost struct{}

func (nopHost) List(context.Context) ([]p.Issue, error)               { return nil, nil }
func (nopHost) Get(context.Context, string) (p.Issue, error)          { return p.Issue{}, nil }
func (nopHost) Base(context.Context) (string, error)                  { return "", nil }
func (nopHost) Lookup(context.Context, string, string) (p.PR, error)  { return p.PR{}, nil }
func (nopHost) Comments(context.Context, string) ([]p.Comment, error) { return nil, nil }
func (nopHost) Comment(context.Context, string, p.Comment) error      { return nil }
func (nopHost) Create(context.Context, string, string, string) (p.Issue, error) {
	return p.Issue{}, nil
}
func (nopHost) FindCreate(context.Context, string) (p.Issue, bool, error) {
	return p.Issue{}, false, nil
}
func (nopHost) Publish(context.Context, p.Issue, string, string, string, string) (p.PR, error) {
	return p.PR{}, nil
}
func (nopHost) RecordReview(context.Context, p.PR, p.Review) error { return nil }
func (nopHost) Merge(context.Context, p.PR) error                  { return nil }
func (nopHost) Close(context.Context, string) error                { return nil }
