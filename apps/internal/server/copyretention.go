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
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	copyCleanupScope      = "server_copy"
	copyCleanupOwner      = "server"
	copyTrendTargetPrefix = "trend_history"
	copyTrendKind         = "trend_snapshot"
	copyTrendPathLabel    = "storage/trend.json"

	copyReasonSnapshotExpired   = "snapshot_expired"
	copyReasonSnapshotRetained  = "snapshot_retention"
	copyReasonTimeUnknown       = "time_unknown"
	copyReasonHistoryCorrupt    = "history_corrupt"
	copyReasonHistoryUnreadable = "history_unreadable"
	copyReasonRewriteFailed     = "history_rewrite_failed"
	copyReasonVerifyFailed      = "history_verify_failed"
	copyReasonRestoreFailed     = "history_restore_failed"
	copyReasonReconcileFailed   = "history_reconcile_failed"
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

// readCopyTrendDisk reads the on-disk history without following a link or
// blocking on a special file. A missing history is absent (not corrupt);
// a non-regular object, an unreadable/oversized file or malformed JSON is
// retained and described by a fixed reason, never treated as empty.
func (s *Server) readCopyTrendDisk() copyTrendDiskState {
	path := s.copyTrendPath()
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

// sweepCopyRetention runs one trend cleanup round. It writes nothing when
// the history is absent or already inside its window; a corrupt, unreadable
// or symlinked history is retained with no rewrite. A real cleanup saves a
// write-ahead started record before the atomic rewrite, verifies the new
// history by reading it back and comparing the decoded points exactly, and
// records the actual on-disk size delta. A failure keeps the old file and
// records a bounded, redacted failure.
func (s *Server) sweepCopyRetention(now time.Time) error {
	s.storageMu.Lock()
	defer s.storageMu.Unlock()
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
	batch, ok := s.copyTrendBatch(st, now)
	if !ok {
		return nil
	}
	run := batch
	run.State = "started"
	run.Failure = ""
	for i := range run.Entries {
		run.Entries[i].ReleasedBytes = 0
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
		recomputeCopyReleased(&run)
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
	if err := s.atomicWrite(s.copyTrendPath(), kept); err != nil {
		return fail(reclaimIdx, copyReasonRewriteFailed, err)
	}
	if s.copyTrendPostWrite != nil {
		s.copyTrendPostWrite(s)
	}
	afterState := s.readCopyTrendDisk()
	if !afterState.usable || !reflect.DeepEqual(afterState.points, kept) {
		// The rewrite landed wrong or the read-back disagrees: restore
		// the pre-cleanup original so no point is ever lost, keep the
		// released count at zero, and record a bounded fixed failure.
		// Memory reloads from the restored disk on the next read.
		reason := copyReasonVerifyFailed
		if rerr := s.atomicWrite(s.copyTrendPath(), st.points); rerr != nil {
			reason = copyReasonRestoreFailed
		} else if back := s.readCopyTrendDisk(); !back.usable || !reflect.DeepEqual(back.points, st.points) {
			reason = copyReasonRestoreFailed
		}
		return fail(reclaimIdx, reason, errors.New(reason))
	}
	released := before - afterState.bytes
	if released < 0 {
		released = 0
	}
	if reclaimIdx >= 0 {
		run.Entries[reclaimIdx].ReleasedBytes = released
		run.Entries[reclaimIdx].Action = ""
	}
	recomputeCopyReleased(&run)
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
