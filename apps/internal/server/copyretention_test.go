package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func writeTrendPoints(t *testing.T, root string, points []trendPoint) string {
	t.Helper()
	dir := filepath.Join(root, "storage")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(points)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "trend.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func findCopyEntry(t *testing.T, batch p.CleanupBatch, target string) p.CleanupEntry {
	t.Helper()
	for _, e := range batch.Entries {
		if e.Target == target {
			return e
		}
	}
	t.Fatalf("missing cleanup entry %q in %+v", target, batch.Entries)
	return p.CleanupEntry{}
}

// The trend preview derives the existing UTC seven-day window: a point at
// the day boundary becomes reclaimable exactly when its day leaves today
// plus the previous six days; in-window points carry a future reliable
// eligible time, and unknown/future times stay retained without an
// eligibility guess. A GET never rewrites the history.
func TestCopyRetentionPreviewSevenDayBoundaryAndReadOnly(t *testing.T) {
	t.Parallel()
	_, _, h, root, _ := storageServer(t)
	// Clock is 2026-12-20T00:00Z; window start is 2026-12-14T00:00Z.
	old := trendPoint{At: time.Date(2026, 12, 13, 23, 0, 0, 0, time.UTC), AdminBytes: 100, TotalBytes: 100}
	boundary := trendPoint{At: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), AdminBytes: 200, TotalBytes: 200}
	recent := trendPoint{At: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC), AdminBytes: 300, TotalBytes: 300}
	unknown := trendPoint{AdminBytes: 400, TotalBytes: 400}
	future := trendPoint{At: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), AdminBytes: 500, TotalBytes: 500}
	path := writeTrendPoints(t, root, []trendPoint{old, boundary, recent, unknown, future})
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	w := storageGet(h, "admin", "pass")
	if w.Code != 200 {
		t.Fatal("GET must be 200:", w.Code, w.Body.String())
	}
	var v storageView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal("view JSON:", err)
	}
	if v.Retention == nil || len(v.Retention.Batches) == 0 {
		t.Fatalf("retention preview missing: %s", w.Body.String())
	}
	var copyBatch *p.CleanupBatch
	for i := range v.Retention.Batches {
		if v.Retention.Batches[i].Scope == copyCleanupScope {
			copyBatch = &v.Retention.Batches[i]
		}
	}
	if copyBatch == nil {
		t.Fatalf("server_copy batch missing: %+v", v.Retention.Batches)
	}
	expired := findCopyEntry(t, *copyBatch, "trend_history/expired")
	if !expired.Reclaimable || expired.Action != "reclaim" || expired.Reason != copyReasonSnapshotExpired {
		t.Fatalf("old point must be reclaimable: %+v", expired)
	}
	if expired.EligibleAt == nil || !expired.EligibleAt.Equal(time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("old group eligible time = %v, want the window boundary", expired.EligibleAt)
	}
	if expired.EstimatedBytes <= 0 {
		t.Fatalf("old group must estimate released storage bytes: %+v", expired)
	}
	boundaryEntry := findCopyEntry(t, *copyBatch, "trend_history/2026-12-14")
	if boundaryEntry.Reclaimable || boundaryEntry.Reason != copyReasonSnapshotRetained {
		t.Fatalf("boundary day must be retained: %+v", boundaryEntry)
	}
	if boundaryEntry.EligibleAt == nil || !boundaryEntry.EligibleAt.Equal(time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("boundary eligible time = %v, want next UTC day", boundaryEntry.EligibleAt)
	}
	recentEntry := findCopyEntry(t, *copyBatch, "trend_history/2026-12-19")
	if recentEntry.EligibleAt == nil || !recentEntry.EligibleAt.Equal(time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("recent eligible time = %v", recentEntry.EligibleAt)
	}
	unknownEntry := findCopyEntry(t, *copyBatch, "trend_history/unknown")
	if unknownEntry.Reason != copyReasonTimeUnknown || unknownEntry.EligibleAt != nil || unknownEntry.Reclaimable {
		t.Fatalf("unknown/future time must stay retained without eligibility: %+v", unknownEntry)
	}
	if copyBatch.EstimatedBytes != expired.EstimatedBytes {
		t.Fatalf("batch estimate must count only reclaimable bytes: %+v", *copyBatch)
	}
	// GET is read-only: the history file is byte-identical after the view.
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("GET /api/storage rewrote the trend history")
	}
}

// A sweep removes only the expired points, records the actual on-disk
// byte delta, verifies the rewritten history, and a repeated sweep or a
// restart never counts the same release twice.
func TestCopyRetentionSweepRecordsActualBytesAndDoesNotDoubleCount(t *testing.T) {
	t.Parallel()
	s, clock, h, root, project := storageServer(t)
	old := trendPoint{At: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC), AdminBytes: 1000, TotalBytes: 1000}
	recent := trendPoint{At: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC), AdminBytes: 2000, TotalBytes: 2000}
	path := writeTrendPoints(t, root, []trendPoint{old, recent})
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.sweepCopyRetention(clock.Now()); err != nil {
		t.Fatal("sweep:", err)
	}
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	var left []trendPoint
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &left); err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || !left[0].At.Equal(recent.At) {
		t.Fatalf("sweep kept wrong points: %+v", left)
	}
	released := beforeInfo.Size() - afterInfo.Size()
	if released <= 0 {
		t.Fatalf("expected positive actual release, before %d after %d", beforeInfo.Size(), afterInfo.Size())
	}
	runs, corrupt := s.CopyRetentionRuns()
	if corrupt || len(runs) != 1 {
		t.Fatalf("expected one completed run, corrupt=%v runs=%+v", corrupt, runs)
	}
	run := runs[0]
	if run.State != "completed" || run.Scope != copyCleanupScope || run.ReleasedBytes != released {
		t.Fatalf("run must record actual released bytes %d: %+v", released, run)
	}
	if run.Entries[0].ReleasedBytes != released {
		t.Fatalf("entry released bytes must match the measured delta: %+v", run.Entries[0])
	}

	// Repeated sweep of already clean history records nothing new.
	if err := s.sweepCopyRetention(clock.Now()); err != nil {
		t.Fatal("repeat sweep:", err)
	}
	runs2, corrupt := s.CopyRetentionRuns()
	if corrupt || len(runs2) != 1 || runs2[0].ReleasedBytes != released {
		t.Fatalf("repeat sweep double-counted or added a record: %+v", runs2)
	}
	// A fresh Server process keeps the same execution record; sweeping
	// again still releases zero and does not add the previous amount.
	f := &fixture{base: seed.base}
	s2, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal("reload:", err)
	}
	s2.now = clock.Now
	if err := s2.sweepCopyRetention(clock.Now()); err != nil {
		t.Fatal("post-restart sweep:", err)
	}
	runs3, corrupt := s2.CopyRetentionRuns()
	if corrupt || len(runs3) != 1 || runs3[0].ReleasedBytes != released || runs3[0].State != "completed" {
		t.Fatalf("post-restart sweep changed accounting: %+v", runs3)
	}

	// The view shows the preview and the actual run separately.
	w := storageGet(h, "admin", "pass")
	var v storageView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.Retention == nil || len(v.Retention.Runs) != 1 || v.Retention.Runs[0].ReleasedBytes != released {
		t.Fatalf("view runs missing actual record: %+v", v.Retention)
	}
}

// A write-ahead started record interrupted by a crash is reconciled on
// restart against the real history: gone old points count the recorded
// estimate once; still-present old points count zero and wait for a later
// sweep; repeated reconciliation never adds the bytes again.
func TestCopyRetentionReconcilesInterruptedBatchOnRestart(t *testing.T) {
	t.Parallel()
	s, clock, _, root, project := storageServer(t)
	_ = s
	old := trendPoint{At: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC), AdminBytes: 100, TotalBytes: 100}
	recent := trendPoint{At: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC), AdminBytes: 200, TotalBytes: 200}
	writeTrendPoints(t, root, []trendPoint{recent}) // old already gone
	run := p.CleanupBatch{
		Batch: "copy-batch-1", Scope: copyCleanupScope, Owner: copyCleanupOwner,
		At: clock.Now().UTC(), State: "started", EstimatedBytes: 42,
		Entries: []p.CleanupEntry{{
			Scope: copyCleanupScope, Owner: copyCleanupOwner,
			Target: "trend_history/expired", Kind: copyTrendKind, Path: copyTrendPathLabel,
			Reason: copyReasonSnapshotExpired, Action: "reclaim", Reclaimable: true,
			EstimatedBytes: 42,
		}},
	}
	if err := os.MkdirAll(filepath.Join(root, "storage"), 0o700); err != nil {
		t.Fatal(err)
	}
	hist, _ := json.Marshal(copyCleanupHistory{Runs: []p.CleanupBatch{run}})
	if err := os.WriteFile(filepath.Join(root, "storage", "copycleanup.json"), hist, 0o600); err != nil {
		t.Fatal(err)
	}
	f := &fixture{base: seed.base}
	s2, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal("reload:", err)
	}
	runs, corrupt := s2.CopyRetentionRuns()
	if corrupt || len(runs) != 1 {
		t.Fatalf("reconciled run missing: %+v", runs)
	}
	if runs[0].State != "reconciled" || !runs[0].Reconciled || runs[0].ReleasedBytes != 42 {
		t.Fatalf("interrupted batch not reconciled once: %+v", runs[0])
	}
	// Reconcile again: the already reconciled record is untouched.
	if err := s2.reconcileCopyCleanup(); err != nil {
		t.Fatal(err)
	}
	runs2, _ := s2.CopyRetentionRuns()
	if len(runs2) != 1 || runs2[0].ReleasedBytes != 42 {
		t.Fatalf("second reconciliation double-counted: %+v", runs2)
	}
	// If the old point is still present, reconciliation counts zero.
	writeTrendPoints(t, root, []trendPoint{old, recent})
	run2 := run
	run2.Batch = "copy-batch-2"
	run2.Reconciled = false
	hist2, _ := json.Marshal(copyCleanupHistory{Runs: []p.CleanupBatch{runs2[0], run2}})
	if err := os.WriteFile(filepath.Join(root, "storage", "copycleanup.json"), hist2, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s2.reconcileCopyCleanup(); err != nil {
		t.Fatal(err)
	}
	runs3, _ := s2.CopyRetentionRuns()
	last := runs3[len(runs3)-1]
	if last.Batch != "copy-batch-2" || last.ReleasedBytes != 0 || last.State != "reconciled" {
		t.Fatalf("still-present old point must reconcile as zero: %+v", last)
	}
}

// Corrupt history is conservatively retained with a fixed reason; corrupt
// execution history blocks a new cleanup (so no deletion is untraceable)
// and is surfaced as a fixed note without any filesystem path.
func TestCopyRetentionFailurePathsKeepEvidenceAndDiagnostics(t *testing.T) {
	t.Parallel()
	s, clock, h, root, _ := storageServer(t)
	old := trendPoint{At: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC), AdminBytes: 100, TotalBytes: 100}
	path := writeTrendPoints(t, root, []trendPoint{old})
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Corrupt the persisted execution history.
	if err := os.WriteFile(filepath.Join(root, "storage", "copycleanup.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, corrupt := s.CopyRetentionRuns(); !corrupt {
		t.Fatal("corrupt copy cleanup history must be reported")
	}
	if err := s.sweepCopyRetention(clock.Now()); err == nil {
		t.Fatal("sweep must refuse an untraceable cleanup with corrupt execution history")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("trend history changed despite corrupt execution history")
	}
	w := storageGet(h, "admin", "pass")
	if w.Code != 200 {
		t.Fatal("GET must stay 200:", w.Code)
	}
	var v storageView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	noted := false
	for _, n := range v.Notes {
		if strings.Contains(n, "非产物副本回收记录损坏") {
			noted = true
		}
		if strings.Contains(n, root) {
			t.Fatal("note leaked a filesystem path:", n)
		}
	}
	if !noted {
		t.Fatalf("corrupt execution history note missing: %v", v.Notes)
	}

	// Corrupt trend JSON: preview lists it retained with no eligibility and
	// no sweep deletes or rewrites it.
	if err := os.WriteFile(filepath.Join(root, "storage", "copycleanup.json"), []byte(`{"runs":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.sweepCopyRetention(clock.Now()); err != nil {
		t.Fatal("corrupt trend must not be deleted or fail the maintenance round:", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "{not json" {
		t.Fatal("corrupt trend was rewritten")
	}
	batch, ok := s.CopyRetentionPreview(clock.Now())
	if !ok || len(batch.Entries) != 1 || batch.Entries[0].Reason != copyReasonHistoryCorrupt || batch.Entries[0].EligibleAt != nil || batch.Entries[0].Reclaimable {
		t.Fatalf("corrupt preview wrong: %+v", batch)
	}

	// A symlinked trend file is never followed or deleted; outside target
	// survives and the preview reports it as unreadable.
	outside := filepath.Join(t.TempDir(), "elsewhere.json")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	if err := s.sweepCopyRetention(clock.Now()); err != nil {
		t.Fatal("symlinked trend must be retained without error:", err)
	}
	if got, _ := os.ReadFile(outside); string(got) != "outside" {
		t.Fatal("symlink target changed")
	}
	batch, ok = s.CopyRetentionPreview(clock.Now())
	if !ok || len(batch.Entries) != 1 || batch.Entries[0].Reason != copyReasonHistoryUnreadable || batch.Entries[0].Reclaimable {
		t.Fatalf("symlink preview wrong: %+v", batch)
	}
}
