package server

// #640 crash windows around the trend copy sweep. The staged replacement
// is verified before the commit rename, so an unverified write can never
// become the only copy; the pre-cleanup original is persisted to a
// restore file for the whole rewrite window, so a process that dies after
// the commit but before restoring recovers on the next start. Every
// restart case checks the actual released bytes and never counts twice.

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

var crashOldPoint = trendPoint{At: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC), AdminBytes: 1000, TotalBytes: 1000}
var crashRecentPoint = trendPoint{At: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC), AdminBytes: 2000, TotalBytes: 2000}

func crashOriginalBytes(t *testing.T, root string, points []trendPoint) []byte {
	t.Helper()
	data, err := json.Marshal(points)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// writeCopyStartedRecord saves a write-ahead started batch for the
// current disk state, as a sweep would just before its rewrite.
func writeCopyStartedRecord(t *testing.T, s *Server, now time.Time) p.CleanupBatch {
	t.Helper()
	st := s.readCopyTrendDisk()
	if !st.usable {
		t.Fatal("started record needs a usable history")
	}
	batch, ok := s.copyTrendBatch(st, now)
	if !ok {
		t.Fatal("started record needs a preview batch")
	}
	run := batch
	run.State = "started"
	run.Failure = ""
	for i := range run.Entries {
		run.Entries[i].ReleasedBytes = 0
	}
	if err := s.saveCopyCleanupRun(run); err != nil {
		t.Fatal(err)
	}
	return run
}

// A staged payload that does not match the planned points must fail
// verification before the commit: the live history stays byte-identical,
// the failed run releases nothing, a restart recounts nothing, and a
// later clean sweep reclaims exactly once with the real byte delta.
func TestCopyRetentionStagedVerifyFailureKeepsOriginalAndAccounting(t *testing.T) {
	t.Parallel()
	s, clock, _, root, project := storageServer(t)
	path := writeTrendPoints(t, root, []trendPoint{crashOldPoint, crashRecentPoint})
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Corrupt the staged copy in place, before its pre-commit verification.
	s.copyTrendStagedPayload = func(pp string) {
		if e := os.WriteFile(pp, []byte("{staged-broken"), 0o600); e != nil {
			t.Errorf("inject staged fault: %v", e)
		}
	}
	if err := s.sweepCopyRetention(clock.Now()); err == nil || !strings.Contains(err.Error(), copyReasonVerifyFailed) {
		t.Fatalf("sweep must report the staged verification failure, got %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(original) {
		t.Fatal("a staged verification failure must leave the live history byte-identical")
	}
	if _, err := os.Stat(s.copyTrendRestorePath()); !os.IsNotExist(err) {
		t.Fatalf("restore copy must be cleared after the failed round: %v", err)
	}
	runs, corrupt := s.CopyRetentionRuns()
	if corrupt || len(runs) != 1 || runs[0].State != "failed" || runs[0].ReleasedBytes != 0 || runs[0].Failure != copyReasonVerifyFailed {
		t.Fatalf("staged failure must release zero bytes: corrupt=%v runs=%+v", corrupt, runs)
	}

	// A restart keeps the failed record untouched: nothing reconciled,
	// nothing counted.
	f := &fixture{base: seed.base}
	s2, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal("reload:", err)
	}
	runs2, corrupt := s2.CopyRetentionRuns()
	if corrupt || len(runs2) != 1 || runs2[0].State != "failed" || runs2[0].ReleasedBytes != 0 || runs2[0].Reconciled {
		t.Fatalf("restart must not recount a staged failure: %+v", runs2)
	}

	// A later clean sweep reclaims exactly once, with the real delta.
	s.copyTrendStagedPayload = nil
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.sweepCopyRetention(clock.Now()); err != nil {
		t.Fatal("clean sweep:", err)
	}
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	want := beforeInfo.Size() - afterInfo.Size()
	if want <= 0 {
		t.Fatalf("expected a real release, before %d after %d", beforeInfo.Size(), afterInfo.Size())
	}
	runs3, corrupt := s.CopyRetentionRuns()
	if corrupt || len(runs3) != 1 || runs3[0].State != "completed" || runs3[0].ReleasedBytes != want {
		t.Fatalf("clean sweep must record the actual released bytes %d: corrupt=%v runs=%+v", want, corrupt, runs3)
	}
	var kept []trendPoint
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &kept); err != nil {
		t.Fatal(err)
	}
	if len(kept) != 1 || !kept[0].At.Equal(crashRecentPoint.At) {
		t.Fatalf("only the recent point must survive: %+v", kept)
	}
}

// A process that dies after the committed rewrite but before restoring a
// failed verification leaves a corrupt history and a usable restore copy.
// The next start must recover the original from the restore file, count
// nothing for the interrupted round, and let a later sweep reclaim the
// old points exactly once with the real byte delta. Repeated reconcile
// and repeated sweeps never count twice.
func TestCopyRetentionCrashAfterCommitRestoresFromDiskOnRestart(t *testing.T) {
	t.Parallel()
	s, clock, _, root, project := storageServer(t)
	path := writeTrendPoints(t, root, []trendPoint{crashOldPoint, crashRecentPoint})
	original := crashOriginalBytes(t, root, []trendPoint{crashOldPoint, crashRecentPoint})
	now := clock.Now()
	run := writeCopyStartedRecord(t, s, now)
	_ = run.Batch
	// Simulate the crash: the committed rewrite landed wrong (corrupt)
	// and the process died before the in-process restore could run. The
	// persisted restore copy still holds the original points.
	restorePath := s.copyTrendRestorePath()
	if err := os.WriteFile(restorePath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{committed-broken"), 0o600); err != nil {
		t.Fatal(err)
	}

	f := &fixture{base: seed.base}
	s2, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal("reload:", err)
	}
	back, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var restored []trendPoint
	if err := json.Unmarshal(back, &restored); err != nil {
		t.Fatalf("restart must restore a decodable history: %v (%q)", err, back)
	}
	if !reflect.DeepEqual(restored, []trendPoint{crashOldPoint, crashRecentPoint}) {
		t.Fatalf("restart must restore the pre-cleanup original points: %+v", restored)
	}
	if _, err := os.Stat(restorePath); !os.IsNotExist(err) {
		t.Fatalf("restore copy must be consumed by the restart recovery: %v", err)
	}
	runs, corrupt := s2.CopyRetentionRuns()
	if corrupt || len(runs) != 1 || runs[0].State != "reconciled" || !runs[0].Reconciled {
		t.Fatalf("interrupted round must reconcile once: corrupt=%v runs=%+v", corrupt, runs)
	}
	if runs[0].ReleasedBytes != 0 || runs[0].Failure != copyReasonVerifyFailed || runs[0].Entries[0].Failure != copyReasonVerifyFailed {
		t.Fatalf("an interrupted unverified commit must release nothing: %+v", runs[0])
	}
	// Running the reconcile again counts nothing and changes nothing.
	if err := s2.reconcileCopyCleanup(); err != nil {
		t.Fatal(err)
	}
	runsAgain, corrupt := s2.CopyRetentionRuns()
	if corrupt || len(runsAgain) != 1 || runsAgain[0].ReleasedBytes != 0 {
		t.Fatalf("repeated reconcile must not count: %+v", runsAgain)
	}

	// The recovered old points are reclaimable again: a later sweep
	// reclaims exactly once with the real delta, and nothing recounts.
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.sweepCopyRetention(now); err != nil {
		t.Fatal("sweep after recovery:", err)
	}
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	want := beforeInfo.Size() - afterInfo.Size()
	if want <= 0 {
		t.Fatalf("expected a real release, before %d after %d", beforeInfo.Size(), afterInfo.Size())
	}
	runs3, corrupt := s2.CopyRetentionRuns()
	if corrupt || len(runs3) != 1 || runs3[0].ReleasedBytes != want {
		t.Fatalf("later sweep must record the actual released bytes %d: corrupt=%v runs=%+v", want, corrupt, runs3)
	}
	if err := s2.sweepCopyRetention(now); err != nil {
		t.Fatal("repeat sweep:", err)
	}
	if err := s2.reconcileCopyCleanup(); err != nil {
		t.Fatal(err)
	}
	runs4, corrupt := s2.CopyRetentionRuns()
	if corrupt || len(runs4) != 1 || runs4[0].ReleasedBytes != want {
		t.Fatalf("repeat reconcile and sweep must not double-count: %+v", runs4)
	}
}

// A process that dies after the restore copy is written but before the
// staged copy is committed leaves the live history as the original. The
// restart must count nothing for the interrupted round and clear the
// restore copy; a later sweep reclaims exactly once.
func TestCopyRetentionCrashBeforeCommitCountsNothing(t *testing.T) {
	t.Parallel()
	s, clock, _, root, project := storageServer(t)
	path := writeTrendPoints(t, root, []trendPoint{crashOldPoint, crashRecentPoint})
	original := crashOriginalBytes(t, root, []trendPoint{crashOldPoint, crashRecentPoint})
	now := clock.Now()
	writeCopyStartedRecord(t, s, now)
	restorePath := s.copyTrendRestorePath()
	if err := os.WriteFile(restorePath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	// The live history is still the untouched original: the crash happened
	// before the commit rename.

	f := &fixture{base: seed.base}
	s2, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal("reload:", err)
	}
	runs, corrupt := s2.CopyRetentionRuns()
	if corrupt || len(runs) != 1 || runs[0].State != "reconciled" || !runs[0].Reconciled || runs[0].ReleasedBytes != 0 {
		t.Fatalf("a pre-commit interruption must reconcile to zero: corrupt=%v runs=%+v", corrupt, runs)
	}
	if _, err := os.Stat(restorePath); !os.IsNotExist(err) {
		t.Fatalf("restore copy must be cleared after a pre-commit reconcile: %v", err)
	}
	// The old points were never released: a later sweep reclaims them
	// exactly once with the real delta.
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.sweepCopyRetention(now); err != nil {
		t.Fatal("sweep after reconcile:", err)
	}
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	want := beforeInfo.Size() - afterInfo.Size()
	if want <= 0 {
		t.Fatalf("expected a real release, before %d after %d", beforeInfo.Size(), afterInfo.Size())
	}
	runs2, corrupt := s2.CopyRetentionRuns()
	if corrupt || len(runs2) != 1 || runs2[0].ReleasedBytes != want {
		t.Fatalf("later sweep must record the actual released bytes %d: corrupt=%v runs=%+v", want, corrupt, runs2)
	}
}

// A reconcile whose failure record cannot be persisted leaves the
// interrupted batch started on disk. The same process must settle that
// old started batch under the same lock before its next real write, so
// the release of the old points is attributed once; after a restart the
// total released across all records equals only the actual byte delta,
// never the interrupted round's estimate on top of it.
func TestCopyRetentionRecordWriteFailureThenRestartCountsActualDeltaOnce(t *testing.T) {
	t.Parallel()
	s, clock, _, root, project := storageServer(t)
	path := writeTrendPoints(t, root, []trendPoint{crashOldPoint, crashRecentPoint})
	original := crashOriginalBytes(t, root, []trendPoint{crashOldPoint, crashRecentPoint})
	now := clock.Now()
	writeCopyStartedRecord(t, s, now)
	// The interrupted round crashed before its commit: the persisted
	// restore copy still holds the pre-cleanup original.
	restorePath := s.copyTrendRestorePath()
	if err := os.WriteFile(restorePath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	// The failure record cannot be written: the reconcile fails and the
	// started batch stays started on disk.
	failed := false
	s.copyCleanupRecordFault = func() error {
		if failed {
			return nil
		}
		failed = true
		return errors.New("copy cleanup history write failed")
	}
	if err := s.reconcileCopyCleanup(); err == nil {
		t.Fatal("a history that cannot be written must fail the reconcile")
	}
	s.copyCleanupRecordFault = nil

	// The same process runs its next sweep: the old started batch must
	// be settled under the same lock before any write, so the later
	// round is the only one attributed the old points' release.
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.sweepCopyRetention(now.Add(time.Hour)); err != nil {
		t.Fatal("sweep after unsettled record:", err)
	}
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	delta := beforeInfo.Size() - afterInfo.Size()
	if delta <= 0 {
		t.Fatalf("expected a real release, before %d after %d", beforeInfo.Size(), afterInfo.Size())
	}

	// A restart reconciles whatever is still started: the total released
	// across every record must equal only the actual delta.
	f := &fixture{base: seed.base}
	s2, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal("reload:", err)
	}
	runs, corrupt := s2.CopyRetentionRuns()
	if corrupt || len(runs) == 0 {
		t.Fatalf("restart must keep readable records: corrupt=%v runs=%+v", corrupt, runs)
	}
	var total int64
	for _, run := range runs {
		total += run.ReleasedBytes
		if run.State == "started" {
			t.Fatalf("restart must settle every started batch: %+v", run)
		}
	}
	if total != delta {
		t.Fatalf("total released after restart must equal the actual delta %d, got %d: runs=%+v", delta, total, runs)
	}
}

// A recovery that fails keeps the persisted restore copy and the
// interrupted record unsettled: a sweep in that state must not write a
// new batch on top of it (the restore copy is never clobbered), the
// next reconcile retries the recovery, and after a restart the total
// released across all records equals only the real delta of the later
// clean sweep.
func TestCopyRetentionRecoveryFailureKeepsRestoreCopyAndRetries(t *testing.T) {
	t.Parallel()
	s, clock, _, root, project := storageServer(t)
	path := writeTrendPoints(t, root, []trendPoint{crashOldPoint, crashRecentPoint})
	original := crashOriginalBytes(t, root, []trendPoint{crashOldPoint, crashRecentPoint})
	now := clock.Now()
	writeCopyStartedRecord(t, s, now)
	restorePath := s.copyTrendRestorePath()
	if err := os.WriteFile(restorePath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	// The committed rewrite landed corrupt and the process died before
	// the in-process restore: the live history is broken, the restore
	// copy holds the original.
	if err := os.WriteFile(path, []byte("{committed-broken"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Recovery fails: the record stays unsettled, nothing on disk
	// changes, and the restore copy survives.
	recoverFails := true
	s.copyTrendRestoreFault = func() error {
		if recoverFails {
			return errors.New("recovery write failed")
		}
		return nil
	}
	// The failed recovery is recorded on the unsettled record; the
	// reconcile itself still returns the persist result.
	if err := s.reconcileCopyCleanup(); err != nil {
		t.Fatal("reconcile with a failed recovery:", err)
	}
	runs, corrupt := s.CopyRetentionRuns()
	if corrupt || len(runs) != 1 || runs[0].State != "started" || runs[0].Reconciled || runs[0].Failure != copyReasonReconcileFailed {
		t.Fatalf("a failed recovery must leave the batch unsettled with the failure recorded: corrupt=%v runs=%+v", corrupt, runs)
	}
	if got, err := os.ReadFile(restorePath); err != nil || string(got) != string(original) {
		t.Fatalf("a failed recovery must keep the restore copy intact: err=%v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	// A sweep in that state retries the settlement under its lock,
	// fails with it again, and never writes a new batch record over
	// the recovery copy.
	if err := s.sweepCopyRetention(now.Add(time.Hour)); err != nil {
		t.Fatal("sweep with a failing recovery:", err)
	}
	runs2, corrupt := s.CopyRetentionRuns()
	if corrupt || len(runs2) != 1 || runs2[0].State != "started" || runs2[0].ReleasedBytes != 0 {
		t.Fatalf("a failing sweep must not add a new batch: corrupt=%v runs=%+v", corrupt, runs2)
	}
	if got, err := os.ReadFile(restorePath); err != nil || string(got) != string(original) {
		t.Fatalf("a failing sweep must not clobber the restore copy: err=%v", err)
	}

	// The next reconcile retries the recovery and succeeds: the original
	// is back, the restore copy is consumed, and nothing was released.
	recoverFails = false
	if err := s.reconcileCopyCleanup(); err != nil {
		t.Fatal("retry recovery:", err)
	}
	back, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var restored []trendPoint
	if err := json.Unmarshal(back, &restored); err != nil || !reflect.DeepEqual(restored, []trendPoint{crashOldPoint, crashRecentPoint}) {
		t.Fatalf("retry must restore the pre-cleanup original: err=%v points=%+v", err, restored)
	}
	if _, err := os.Stat(restorePath); !os.IsNotExist(err) {
		t.Fatalf("a successful recovery must consume the restore copy: %v", err)
	}

	// A later clean sweep reclaims the old points exactly once; after a
	// restart the total released equals only that real delta.
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.sweepCopyRetention(now.Add(time.Hour)); err != nil {
		t.Fatal("clean sweep after recovery:", err)
	}
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	delta := beforeInfo.Size() - afterInfo.Size()
	if delta <= 0 {
		t.Fatalf("expected a real release, before %d after %d", beforeInfo.Size(), afterInfo.Size())
	}
	f := &fixture{base: seed.base}
	s2, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal("reload:", err)
	}
	runs3, corrupt := s2.CopyRetentionRuns()
	if corrupt || len(runs3) == 0 {
		t.Fatalf("restart must keep readable records: corrupt=%v runs=%+v", corrupt, runs3)
	}
	var total int64
	for _, run := range runs3 {
		total += run.ReleasedBytes
		if run.State == "started" {
			t.Fatalf("restart must settle every started batch: %+v", run)
		}
	}
	if total != delta {
		t.Fatalf("total released after restart must equal the actual delta %d, got %d: runs=%+v", delta, total, runs3)
	}
}
