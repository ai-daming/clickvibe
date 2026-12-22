package server

// #644 tiering: offload/catalog/on-demand retrieval over the existing
// segment store. These tests use isolated destinations only; real
// off-host enablement is an operator action, not covered here.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// tierPack builds one delivered issue with two big bodies, packs it into
// the compressed archive with segments, and returns the server plus the
// segment file names.
func tierPack(t *testing.T) (*Server, []string, map[string]string) {
	t.Helper()
	oldMax := segMaxOriginal
	segMaxOriginal = 1 << 20
	t.Cleanup(func() { segMaxOriginal = oldMax })
	s, f, _, _ := setup(t, false)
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
	return s, names, map[string]string{"t1": d1, "t2": d2}
}

func tierWriteProof(t *testing.T, s *Server, dest string) {
	t.Helper()
	if err := os.MkdirAll(s.tierDirPath(), 0o700); err != nil {
		t.Fatal(err)
	}
	// Build a manifest covering every local segment by its current bytes,
	// and the content-addressed objects the gate re-verifies live.
	segDir := s.segDir("demo", "opaque")
	ents, err := os.ReadDir(segDir)
	if err != nil {
		t.Fatal(err)
	}
	type mEntry struct {
		Path   string `json:"path"`
		Digest string `json:"digest"`
		Size   int64  `json:"size"`
	}
	var entries []mEntry
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json.zst") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(segDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		digest := hex.EncodeToString(sha256Sum(b))
		obj := filepath.Join(dest, "objects", digest[:2], digest)
		if err := os.MkdirAll(filepath.Dir(obj), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(obj, b, 0o600); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, mEntry{Path: e.Name(), Digest: digest, Size: int64(len(b))})
	}
	mb, _ := json.Marshal(map[string]any{"entries": entries})
	if err := os.MkdirAll(filepath.Join(dest, "manifests"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dest, "manifests", "manifest-1.json"), mb, 0o600); err != nil {
		t.Fatal(err)
	}
	p, _ := json.Marshal(tierBackupProof{Version: 1, OK: true, BackupDest: dest, Manifest: "manifest-1",
		VerifiedAt: s.now().UTC(), SourceDataDir: s.root, ManifestEntriesSHA256: hex.EncodeToString(sha256Sum(mb))})
	if err := os.WriteFile(s.tierProofPath(), p, 0o600); err != nil {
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
	s, names, digests := tierPack(t)
	dest := t.TempDir()
	other := t.TempDir()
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
	// Proof pointing at the tier destination itself: ambiguous, fail closed.
	tierWriteProof(t, s, dest)
	if _, err := s.TierReleaseIssue("demo", "opaque"); err == nil || !strings.Contains(err.Error(), reasonSameDest) {
		t.Fatalf("release with same-destination proof: %v", err)
	}
	// Proof bound to another data_dir: fail closed even though the
	// manifest itself would verify.
	tierWriteProof(t, s, other)
	var bad tierBackupProof
	b, _ := os.ReadFile(s.tierProofPath())
	json.Unmarshal(b, &bad)
	bad.SourceDataDir = filepath.Join(other, "elsewhere")
	bb, _ := json.Marshal(bad)
	os.WriteFile(s.tierProofPath(), bb, 0o600)
	if _, err := s.TierReleaseIssue("demo", "opaque"); err == nil || !strings.Contains(err.Error(), reasonProofSourceMismatch) {
		t.Fatalf("release with foreign data_dir proof: %v", err)
	}
	// Manifest swapped under the proof: digest binding fails closed.
	tierWriteProof(t, s, other)
	os.WriteFile(filepath.Join(other, "manifests", "manifest-1.json"), []byte("{\"entries\":[]}"), 0o600)
	if _, err := s.TierReleaseIssue("demo", "opaque"); err == nil || !strings.Contains(err.Error(), reasonProofDigestMismatch) {
		t.Fatalf("release with swapped manifest: %v", err)
	}
	// A segment whose local bytes no longer match the proven manifest
	// (rewritten/recompressed after the backup) is never released.
	tierWriteProof(t, s, other)
	victim := seg(names[0])
	orig, _ := os.ReadFile(victim)
	os.WriteFile(victim, append([]byte("x"), orig...), 0o600)
	if _, err := s.TierReleaseIssue("demo", "opaque"); err == nil || !strings.Contains(err.Error(), reasonProofSegmentUncovered) {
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
	filepath.Walk(filepath.Join(other, "objects"), func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			os.WriteFile(p, []byte("junk"), 0o600)
		}
		return nil
	})
	if _, err := s.TierReleaseIssue("demo", "opaque"); err == nil || !strings.Contains(err.Error(), reasonProofObjectUnverified) {
		t.Fatalf("release with corrupt backup objects: %v", err)
	}
	for _, n := range names {
		if _, err := os.Stat(seg(n)); err != nil {
			t.Fatalf("fail-closed release deleted %s", n)
		}
	}
	// Enabled, independently verified proof: release succeeds.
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
	other := t.TempDir()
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
