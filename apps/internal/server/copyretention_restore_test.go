package server

// #640 failure recovery for the trend copy sweep: a real post-write
// verification failure must restore the pre-cleanup original on disk so
// no point is lost, keep the released count at zero, and stay accurate
// across a restart; a completion-record failure must never leave the
// stale pre-cleanup trend in memory for a later write-back to resurrect.
// Both faults are injected through seams that stay nil in production.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestCopyRetentionVerifyFailureRestoresOriginalAndKeepsAccounting(t *testing.T) {
	t.Parallel()
	s, clock, _, root, project := storageServer(t)
	old := trendPoint{At: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC), AdminBytes: 1000, TotalBytes: 1000}
	recent := trendPoint{At: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC), AdminBytes: 2000, TotalBytes: 2000}
	path := writeTrendPoints(t, root, []trendPoint{old, recent})
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A real post-write verification failure: the rewrite lands, then the
	// on-disk history is corrupt when the read-back checks it. The sweep
	// must restore the original bytes and record a failed run that
	// releases nothing.
	s.copyTrendPostWrite = func(s *Server) {
		if e := os.WriteFile(path, []byte("{broken"), 0o600); e != nil {
			t.Errorf("inject verify fault: %v", e)
		}
	}
	if err := s.sweepCopyRetention(clock.Now()); err == nil || !strings.Contains(err.Error(), copyReasonVerifyFailed) {
		t.Fatalf("sweep must report the verification failure, got %v", err)
	}
	restored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var restoredPoints []trendPoint
	if err := json.Unmarshal(restored, &restoredPoints); err != nil {
		t.Fatalf("restored history must decode: %v (%q)", err, restored)
	}
	var originalPoints []trendPoint
	if err := json.Unmarshal(original, &originalPoints); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(restoredPoints, originalPoints) {
		t.Fatal("verification failure must restore the pre-cleanup original points")
	}
	runs, corrupt := s.CopyRetentionRuns()
	if corrupt || len(runs) != 1 {
		t.Fatalf("expected exactly one failed run, corrupt=%v runs=%+v", corrupt, runs)
	}
	run := runs[0]
	if run.State != "failed" || run.Failure != copyReasonVerifyFailed || run.ReleasedBytes != 0 {
		t.Fatalf("failed run must release zero bytes: %+v", run)
	}
	if run.Entries[0].Failure != copyReasonVerifyFailed || run.Entries[0].ReleasedBytes != 0 {
		t.Fatalf("entry must carry the fixed failure and zero release: %+v", run.Entries[0])
	}

	// A usable-but-different history after the rewrite is the same failure
	// with the same recovery.
	s.copyTrendPostWrite = func(s *Server) {
		if e := os.WriteFile(path, []byte("[]"), 0o600); e != nil {
			t.Errorf("inject verify fault: %v", e)
		}
	}
	if err := s.sweepCopyRetention(clock.Now()); err == nil || !strings.Contains(err.Error(), copyReasonVerifyFailed) {
		t.Fatalf("mismatched rewrite must fail verification, got %v", err)
	}
	restored, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(restored, &restoredPoints); err != nil {
		t.Fatalf("restored history must decode: %v (%q)", err, restored)
	}
	if !reflect.DeepEqual(restoredPoints, originalPoints) {
		t.Fatal("mismatched rewrite must restore the pre-cleanup original points")
	}

	// A restart keeps the failed record untouched (no reconciled bytes) and
	// the preview still shows the old point as reclaimable.
	f := &fixture{base: seed.base}
	s2, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal("reload:", err)
	}
	runs2, corrupt := s2.CopyRetentionRuns()
	if corrupt || len(runs2) != 1 || runs2[0].State != "failed" || runs2[0].ReleasedBytes != 0 || runs2[0].Reconciled {
		t.Fatalf("restart must not recount a failed run: %+v", runs2)
	}
	batch, ok := s2.CopyRetentionPreview(clock.Now())
	if !ok {
		t.Fatal("preview must still exist after a restored failure")
	}
	expired := findCopyEntry(t, batch, "trend_history/expired")
	if !expired.Reclaimable || expired.EstimatedBytes <= 0 {
		t.Fatalf("restored old point must stay reclaimable with an estimate: %+v", expired)
	}

	// A later clean sweep reclaims exactly once.
	s.copyTrendPostWrite = nil
	if err := s.sweepCopyRetention(clock.Now()); err != nil {
		t.Fatal("clean sweep:", err)
	}
	// The same batch id upserts the failed record into the completed one;
	// the old points are gone exactly once.
	runs3, corrupt := s.CopyRetentionRuns()
	if corrupt || len(runs3) != 1 || runs3[0].State != "completed" {
		t.Fatalf("clean sweep must complete the record: corrupt=%v runs=%+v", corrupt, runs3)
	}
	var kept []trendPoint
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &kept); err != nil {
		t.Fatal(err)
	}
	if len(kept) != 1 || !kept[0].At.Equal(recent.At) || runs3[0].ReleasedBytes <= 0 {
		t.Fatalf("clean sweep must reclaim once: kept=%+v released=%d", kept, runs3[0].ReleasedBytes)
	}
}

// A completion-record failure after a verified rewrite must not leave the
// stale pre-cleanup trend in memory: a later observation would otherwise
// write the reclaimed points back to disk. The on-disk restart reconcile
// counts the real release exactly once.
func TestCopyRetentionCompletionRecordFailureKeepsMemoryAndDiskConsistent(t *testing.T) {
	t.Parallel()
	s, clock, _, root, project := storageServer(t)
	old := trendPoint{At: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC), AdminBytes: 1000, TotalBytes: 1000}
	recent := trendPoint{At: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC), AdminBytes: 2000, TotalBytes: 2000}
	path := writeTrendPoints(t, root, []trendPoint{old, recent})
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(filepath.Join(root, "storage"), 0o700) }()
	// Make only the completed record fail: the storage directory turns
	// read-only after the started record and the verified rewrite, so the
	// upsert's committing rename fails while the started record and the
	// trend history stay intact on disk.
	s.copyTrendCompletionFault = func() {
		if e := os.Chmod(filepath.Join(root, "storage"), 0o555); e != nil {
			t.Errorf("inject completion fault: %v", e)
		}
	}
	if err := s.sweepCopyRetention(clock.Now()); err == nil || !strings.Contains(err.Error(), "recording copy cleanup completion") {
		t.Fatalf("sweep must report the completion-record failure, got %v", err)
	}
	if err := os.Chmod(filepath.Join(root, "storage"), 0o700); err != nil {
		t.Fatal(err)
	}
	var kept []trendPoint
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &kept); err != nil {
		t.Fatal(err)
	}
	if len(kept) != 1 || !kept[0].At.Equal(recent.At) {
		t.Fatalf("verified rewrite must stay on disk after a record failure: %+v", kept)
	}
	for _, tp := range s.storageTrend {
		if tp.At.Equal(old.At) {
			t.Fatal("stale pre-cleanup trend must not stay in memory after a completion-record failure")
		}
	}
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	released := beforeInfo.Size() - afterInfo.Size()
	if released <= 0 {
		t.Fatalf("expected real release, before %d after %d", beforeInfo.Size(), afterInfo.Size())
	}

	// The interrupted started record is reconciled on restart against the
	// real disk state, exactly once, with the measured amount.
	f := &fixture{base: seed.base}
	s2, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal("reload:", err)
	}
	runs, corrupt := s2.CopyRetentionRuns()
	if corrupt || len(runs) != 1 || runs[0].State != "reconciled" || !runs[0].Reconciled {
		t.Fatalf("interrupted completion must reconcile once: corrupt=%v runs=%+v", corrupt, runs)
	}
	if runs[0].ReleasedBytes != runs[0].Entries[0].EstimatedBytes || runs[0].ReleasedBytes <= 0 {
		t.Fatalf("reconciled release must be the recorded estimate: %+v", runs[0])
	}
	if err := s2.reconcileCopyCleanup(); err != nil {
		t.Fatal(err)
	}
	runs2, corrupt := s2.CopyRetentionRuns()
	if corrupt || len(runs2) != 1 || runs2[0].ReleasedBytes != runs[0].ReleasedBytes {
		t.Fatalf("repeated reconciliation must not double-count: %+v", runs2)
	}
	// A later sweep of the already clean history adds nothing.
	if err := s2.sweepCopyRetention(clock.Now()); err != nil {
		t.Fatal("post-restart sweep:", err)
	}
	runs3, corrupt := s2.CopyRetentionRuns()
	if corrupt || len(runs3) != 1 || runs3[0].ReleasedBytes != runs[0].ReleasedBytes {
		t.Fatalf("post-restart sweep must not recount: %+v", runs3)
	}
}
