package server

// #640: Server-owned non-artifact independent copies. The only qualified
// copy on the Server is the repeated storage observation history under
// storage/trend.json — ordinary heartbeats and Team snapshots stay in
// memory, lease files are live coordination state with their existing
// expiry policy, and tool/check/diagnostic events live in the canonical
// issue ledger or the Runner's own runtime. The trend history is a
// rebuildable seven-day preview: points older than the current UTC day
// plus the previous six days are reclaimable, while unknown-time, future,
// corrupt or unreadable history is conservatively retained.
//
// The preview and the sweep share one grouping plan. A sweep persists a
// write-ahead execution record under storage/copycleanup.json before
// rewriting the history, verifies the rewritten file, and records the
// actual file-size delta; an already clean repeat reports nothing, and a
// crash-interrupted batch is reconciled against the real disk state on
// the next start without counting bytes twice.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	copyCleanupScope      = "server_copy"
	copyCleanupOwner      = "server"
	copyTrendTargetPrefix = "trend_history"
	copyTrendKind         = "trend_snapshot"
	copyTrendPathLabel    = "storage/trend.json"

	copyReasonSnapshotExpired      = "snapshot_expired"
	copyReasonSnapshotRetained     = "snapshot_retention"
	copyReasonTimeUnknown          = "time_unknown"
	copyReasonHistoryCorrupt       = "history_corrupt"
	copyReasonHistoryUnreadable    = "history_unreadable"
	copyReasonRewriteFailed        = "history_rewrite_failed"
	copyReasonVerifyFailed         = "history_verify_failed"
	copyReasonRestoreFailed        = "history_restore_failed"
	copyReasonRestoreCleanupFailed = "history_restore_cleanup_failed"
	copyReasonReconcileFailed      = "history_reconcile_failed"
)

type copyTrendDiskState struct {
	exists  bool
	regular bool
	usable  bool
	bytes   int64
	points  []trendPoint
	reason  string
}

func (s *Server) copyTrendPath() string {
	return filepath.Join(s.root, "storage", "trend.json")
}

// copyTrendRestorePath is the pre-cleanup original kept on disk for the
// whole rewrite window: from before the staged history is committed
// until the rewritten history has verified, it lets both a live sweep
// and a restart reconcile recover the original points without trusting
// process memory.
func (s *Server) copyTrendRestorePath() string {
	return filepath.Join(s.root, "storage", "trend.json.restore")
}

// copyTrendWindowStart is the existing UTC calendar window: today and the
// previous six days.
func copyTrendWindowStart(now time.Time) time.Time {
	return storageDayStart(now).AddDate(0, 0, -6)
}

// copyTrendEligibleAt is when a point on at's UTC day leaves the window:
// the start of that day plus seven calendar days.
func copyTrendEligibleAt(at time.Time) time.Time {
	return storageDayStart(at).AddDate(0, 0, 7)
}

// copyTrendReliable reports whether a recorded point time is trustworthy:
// a real positive timestamp that is not in the future. An unknown or
// future timestamp is preserved, never used to age a point out.
func copyTrendReliable(at, now time.Time) bool {
	return !at.IsZero() && at.Unix() > 0 && !at.After(now.Add(storageClockSkew))
}

// readTrendFileAt reads one on-disk history file without following a
// link or blocking on a special file. A missing file is absent (not
// corrupt); a non-regular object, an unreadable/oversized file or
// malformed JSON is retained and described by a fixed reason, never
// treated as empty.
func readTrendFileAt(path string) copyTrendDiskState {
	dir := filepath.Dir(path)
	if info, err := os.Lstat(dir); err != nil {
		if os.IsNotExist(err) {
			return copyTrendDiskState{}
		}
		return copyTrendDiskState{exists: true, reason: copyReasonHistoryUnreadable}
	} else if !info.IsDir() || !plainDirChain(dir) {
		return copyTrendDiskState{exists: true, reason: copyReasonHistoryUnreadable}
	}
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return copyTrendDiskState{}
		}
		return copyTrendDiskState{exists: true, reason: copyReasonHistoryUnreadable}
	}
	st := copyTrendDiskState{exists: true, bytes: info.Size()}
	if !info.Mode().IsRegular() {
		st.reason = copyReasonHistoryUnreadable
		return st
	}
	st.regular = true
	data, ok := readFactFile(path)
	if !ok {
		st.reason = copyReasonHistoryUnreadable
		return st
	}
	st.bytes = int64(len(data))
	var points []trendPoint
	if err := json.Unmarshal(data, &points); err != nil {
		st.reason = copyReasonHistoryCorrupt
		return st
	}
	st.usable = true
	st.points = points
	return st
}

func (s *Server) readCopyTrendDisk() copyTrendDiskState {
	return readTrendFileAt(s.copyTrendPath())
}

// readCopyTrendRestore reads the persisted pre-cleanup original, if one
// is present and usable.
func (s *Server) readCopyTrendRestore() (copyTrendDiskState, bool) {
	st := readTrendFileAt(s.copyTrendRestorePath())
	return st, st.usable
}

// restoreCopyTrendFromRestore rewrites the live history from the
// persisted pre-cleanup original and verifies the result by reading it
// back; a failed recovery is reported, never silently accepted.
func (s *Server) restoreCopyTrendFromRestore(points []trendPoint) error {
	if s.copyTrendRestoreFault != nil {
		if err := s.copyTrendRestoreFault(); err != nil {
			return err
		}
	}
	if err := s.atomicWrite(s.copyTrendPath(), points); err != nil {
		return err
	}
	if back := s.readCopyTrendDisk(); !back.usable || !reflect.DeepEqual(back.points, points) {
		return errors.New(copyReasonVerifyFailed)
	}
	return nil
}

// copyTrendPointsBytes is the compact JSON size of a group of points.
// Estimates use the same storage-bytes basis as the persisted history.
func copyTrendPointsBytes(points []trendPoint) int64 {
	if len(points) == 0 {
		return 0
	}
	b, err := json.Marshal(points)
	if err != nil {
		return 0
	}
	return int64(len(b))
}

// copyTrendProjectedFileBytes is the exact compact file size our
// atomicWrite would persist for points (JSON encoder newline included).
func copyTrendProjectedFileBytes(points []trendPoint) int64 {
	b, err := json.Marshal(points)
	if err != nil {
		return 0
	}
	return int64(len(b)) + 1
}

// copyTrendParts splits reliable old points (outside the window),
// reliable retained points grouped by UTC day, and points whose time is
// unknown or in the future (kept).
func copyTrendParts(points []trendPoint, now time.Time) (old []trendPoint, keptByDay map[string][]trendPoint, unknown []trendPoint) {
	windowStart := copyTrendWindowStart(now)
	keptByDay = map[string][]trendPoint{}
	for _, tp := range points {
		if !copyTrendReliable(tp.At, now) {
			unknown = append(unknown, tp)
			continue
		}
		if tp.At.Before(windowStart) {
			old = append(old, tp)
			continue
		}
		day := tp.At.UTC().Format("2006-01-02")
		keptByDay[day] = append(keptByDay[day], tp)
	}
	return old, keptByDay, unknown
}

// copyTrendBatch derives the read-only preview batch from one disk read.
// Unknown, corrupt and unreadable history is listed as retained with no
// eligibility time; an old expired group is reclaimable once all its
// points have left the seven-day window.
func (s *Server) copyTrendBatch(st copyTrendDiskState, now time.Time) (p.CleanupBatch, bool) {
	if !st.exists {
		return p.CleanupBatch{}, false
	}
	at := now.UTC()
	batch := p.CleanupBatch{
		Batch:   hash(copyCleanupScope, copyCleanupOwner, at.Format(time.RFC3339Nano)),
		Scope:   copyCleanupScope,
		Owner:   copyCleanupOwner,
		At:      at,
		Entries: []p.CleanupEntry{},
	}
	base := p.CleanupEntry{
		Scope: copyCleanupScope,
		Owner: copyCleanupOwner,
		Kind:  copyTrendKind,
		Path:  copyTrendPathLabel,
	}
	if !st.usable {
		e := base
		e.Target = copyTrendTargetPrefix
		e.Reason = st.reason
		if e.Reason == "" {
			e.Reason = copyReasonHistoryUnreadable
		}
		if st.regular && st.bytes > 0 {
			e.EstimatedBytes = st.bytes
		}
		batch.Entries = append(batch.Entries, e)
		batch.Failure = e.Reason
		return batch, true
	}
	old, keptByDay, unknown := copyTrendParts(st.points, now)
	if len(old) > 0 {
		// The batch becomes wholly reclaimable when its newest old point
		// leaves the window; every old point is already eligible now.
		var eligible time.Time
		for _, tp := range old {
			if t := copyTrendEligibleAt(tp.At); t.After(eligible) {
				eligible = t
			}
		}
		kept := make([]trendPoint, 0, len(st.points)-len(old))
		for _, day := range sortedDays(keptByDay) {
			kept = append(kept, keptByDay[day]...)
		}
		kept = append(kept, unknown...)
		// Estimate the storage bytes actually released by the compact
		// rewrite; the sweep's actual released bytes use the same basis.
		est := st.bytes - copyTrendProjectedFileBytes(kept)
		if est < 0 {
			est = 0
		}
		e := base
		e.Target = copyTrendTargetPrefix + "/expired"
		e.Reason = copyReasonSnapshotExpired
		e.Action = "reclaim"
		e.Reclaimable = true
		t := eligible
		e.EligibleAt = &t
		e.EstimatedBytes = est
		e.EstimatedAllocatedBytes = physicalRewriteEstimate(s.copyTrendPath(), copyTrendProjectedFileBytes(kept))
		batch.EstimatedAllocatedBytes = e.EstimatedAllocatedBytes
		batch.Entries = append(batch.Entries, e)
		batch.EstimatedBytes += est
	}
	for _, day := range sortedDays(keptByDay) {
		pts := keptByDay[day]
		eligible := copyTrendEligibleAt(pts[0].At)
		e := base
		e.Target = copyTrendTargetPrefix + "/" + day
		e.Reason = copyReasonSnapshotRetained
		t := eligible
		e.EligibleAt = &t
		e.EstimatedBytes = copyTrendPointsBytes(pts)
		batch.Entries = append(batch.Entries, e)
	}
	if len(unknown) > 0 {
		e := base
		e.Target = copyTrendTargetPrefix + "/unknown"
		e.Reason = copyReasonTimeUnknown
		e.EstimatedBytes = copyTrendPointsBytes(unknown)
		batch.Entries = append(batch.Entries, e)
	}
	return batch, true
}

func sortedDays(m map[string][]trendPoint) []string {
	out := make([]string, 0, len(m))
	for day := range m {
		out = append(out, day)
	}
	sort.Strings(out)
	return out
}

// CopyRetentionPreview returns the current read-only preview batch for
// the Server's non-artifact copy, if the trend history exists.
func (s *Server) CopyRetentionPreview(now time.Time) (p.CleanupBatch, bool) {
	return s.copyTrendBatch(s.readCopyTrendDisk(), now)
}

// copyRetentionBatch is an internal convenience for storageSnapshot: an
// empty history contributes no preview batch.
func (s *Server) copyRetentionBatch(now time.Time) (p.CleanupBatch, bool) {
	b, ok := s.CopyRetentionPreview(now)
	if !ok || len(b.Entries) == 0 {
		return p.CleanupBatch{}, false
	}
	return b, true
}

// removeCopyTrendRestore clears the persisted pre-cleanup original;
// a missing file is already clear. A removal failure is returned for a
// bounded diagnostic and never changes a recorded accounting outcome.
func (s *Server) removeCopyTrendRestore() error {
	if err := os.Remove(s.copyTrendRestorePath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// sweepCopyRetention runs one trend cleanup round. It writes nothing when
// the history is absent or already inside its window; a corrupt, unreadable
// or symlinked history is retained with no rewrite. A real cleanup saves a
// write-ahead started record, persists the pre-cleanup original to a
// restore file, writes the replacement to a staged copy that is verified
// in place before the commit rename, verifies the committed history by
// reading it back, and records the actual on-disk size delta. A failure
// restores the persisted original and records a bounded, redacted failure;
// an interruption after the commit is recovered from the restore file on
// the next start.
func (s *Server) sweepCopyRetention(now time.Time) error {
	s.storageMu.Lock()
	defer s.storageMu.Unlock()
	// Settle any interrupted earlier batch under this same lock before
	// this round can write: its release is attributed against the
	// pre-write disk state, so a later batch can never overwrite or
	// double-count it.
	if err := s.reconcileCopyCleanup(); err != nil {
		return fmt.Errorf("settling an interrupted copy cleanup batch before write: %w", err)
	}
	st := s.readCopyTrendDisk()
	if !st.exists || !st.usable {
		return nil
	}
	windowStart := copyTrendWindowStart(now)
	oldCount := 0
	kept := make([]trendPoint, 0, len(st.points))
	for _, tp := range st.points {
		if copyTrendReliable(tp.At, now) && tp.At.Before(windowStart) {
			oldCount++
			continue
		}
		kept = append(kept, tp)
	}
	if oldCount == 0 {
		return nil
	}
	// Any recovery original left by an earlier run is stale before this
	// sweep writes its own: clear it first so a started record is never
	// paired with a previous run's original on a restart.
	if err := os.Remove(s.copyTrendRestorePath()); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("clearing stale copy recovery original: %w", err)
	}
	batch, ok := s.copyTrendBatch(st, now)
	if !ok {
		return nil
	}
	run := batch
	run.State = "started"
	run.Failure = ""
	for i := range run.Entries {
		run.Entries[i].ReleasedBytes = 0
		if run.Entries[i].Action == "" {
			run.Entries[i].ReleasedAllocatedBytes = new(int64)
		}
	}
	if err := s.saveCopyCleanupRun(run); err != nil {
		return fmt.Errorf("recording copy cleanup start: %w", err)
	}
	fail := func(entryIdx int, reason string, err error) error {
		s.storageTrendLoaded = false
		if entryIdx >= 0 && entryIdx < len(run.Entries) {
			run.Entries[entryIdx].Failure = reason
			run.Entries[entryIdx].Action = ""
		}
		recomputeCleanupReleased(&run)
		run.State = "failed"
		run.Failure = reason
		if serr := s.saveCopyCleanupRun(run); serr != nil {
			return fmt.Errorf("%s; recording copy cleanup failure: %w", reason, serr)
		}
		if err != nil {
			return err
		}
		return errors.New(reason)
	}
	// The reclaim entry is the first/only planned action in this batch.
	reclaimIdx := -1
	for i := range run.Entries {
		if run.Entries[i].Action == "reclaim" {
			reclaimIdx = i
			break
		}
	}
	before := st.bytes
	paths := []string{s.copyTrendPath()}
	allocation := observeAllocation(paths)
	defer allocation.close()
	// Persist the pre-cleanup original before anything can replace the
	// live history: recovery then never depends on this process staying
	// alive, so an interruption after the commit is recoverable on the
	// next start.
	if err := s.atomicWrite(s.copyTrendRestorePath(), st.points); err != nil {
		run.Entries[reclaimIdx].ReleasedAllocatedBytes = new(int64)
		return fail(reclaimIdx, copyReasonRewriteFailed, err)
	}
	// Write the staged replacement and verify it in place, before the
	// commit rename: the live history keeps its old bytes until a fully
	// verified replacement exists, so an unverified write can never
	// become the only copy of the original points.
	staged, err := tempwrite.Stage(s.copyTrendPath(), filepath.Join(s.root, "tmp"), 0o600, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(kept)
	})
	if err != nil {
		run.Entries[reclaimIdx].ReleasedAllocatedBytes = new(int64)
		return fail(reclaimIdx, copyReasonRewriteFailed, err)
	}
	if s.copyTrendStagedPayload != nil {
		s.copyTrendStagedPayload(staged.PayloadPath())
	}
	stagedState := readTrendFileAt(staged.PayloadPath())
	if !stagedState.usable || !reflect.DeepEqual(stagedState.points, kept) {
		if cancelErr := staged.Cancel(); cancelErr != nil {
			fmt.Fprintln(os.Stderr, "copy cleanup:", Safe(cancelErr))
		}
		// The live history was never replaced, so the persisted original
		// is redundant again; a leftover copy would only mislead a later
		// recovery.
		if rmErr := s.removeCopyTrendRestore(); rmErr != nil {
			fmt.Fprintln(os.Stderr, "copy cleanup:", Safe(rmErr))
		}
		run.Entries[reclaimIdx].ReleasedAllocatedBytes = new(int64)
		return fail(reclaimIdx, copyReasonVerifyFailed, errors.New(copyReasonVerifyFailed))
	}
	if err := staged.Commit(); err != nil {
		staged.Cancel()
		return fail(reclaimIdx, copyReasonRewriteFailed, err)
	}
	if s.copyTrendPostWrite != nil {
		s.copyTrendPostWrite(s)
	}
	afterState := s.readCopyTrendDisk()
	if !afterState.usable || !reflect.DeepEqual(afterState.points, kept) {
		// The committed history disagrees with the verified staged copy:
		// restore the persisted pre-cleanup original — read from the
		// restore file, not memory, so the interrupted twin of this path
		// recovers on the next start too — keep the released count at
		// zero and record a bounded fixed failure. Memory reloads from
		// the restored disk on the next read.
		reason := copyReasonVerifyFailed
		if rerr := s.restoreCopyTrendFromRestore(st.points); rerr != nil {
			reason = copyReasonRestoreFailed
		} else if rerr := s.removeCopyTrendRestore(); rerr != nil {
			fmt.Fprintln(os.Stderr, "copy cleanup:", Safe(rerr))
		}
		return fail(reclaimIdx, reason, errors.New(reason))
	}
	// The verified replacement is the only copy now: drop the persisted
	// original before anything is counted or recorded as complete.
	if err := s.removeCopyTrendRestore(); err != nil {
		return fail(reclaimIdx, copyReasonRestoreCleanupFailed, err)
	}
	released := before - afterState.bytes
	if released < 0 {
		released = 0
	}
	if reclaimIdx >= 0 {
		run.Entries[reclaimIdx].ReleasedBytes = released
		run.Entries[reclaimIdx].Action = ""
		run.Entries[reclaimIdx].ReleasedAllocatedBytes = allocation.released(paths)
	}
	allocation.close()
	recomputeCleanupReleased(&run)
	run.State = "completed"
	run.Failure = ""
	// Adopt the verified history into memory before the completed record
	// is saved: a completion-record failure must never leave the stale
	// pre-cleanup trend in memory, or a later observation would write
	// the reclaimed points back to disk.
	s.storageTrend = kept
	s.storageTrendLoaded = true
	s.storageTrendCorrupt = false
	if s.copyTrendCompletionFault != nil {
		s.copyTrendCompletionFault()
	}
	if err := s.saveCopyCleanupRun(run); err != nil {
		return fmt.Errorf("recording copy cleanup completion: %w", err)
	}
	return nil
}

// MaintainCopyRetention runs the Server non-artifact copy maintenance on
// its own lifecycle: one round at startup and then hourly. Failures are
// bounded, redacted diagnostics and never block claims, deliveries or the
// storage view.
func (s *Server) MaintainCopyRetention(ctx context.Context) {
	if err := s.sweepCopyRetention(s.now()); err != nil {
		fmt.Fprintln(os.Stderr, "copy cleanup:", Safe(err))
	}
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.sweepCopyRetention(s.now()); err != nil {
				fmt.Fprintln(os.Stderr, "copy cleanup:", Safe(err))
			}
		}
	}
}
