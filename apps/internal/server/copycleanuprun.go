package server

// #640 non-artifact copy cleanup execution records: write-ahead history
// persistence, restart reconciliation and the bounded read-only run view.
// The preview and byte decisions stay in copyretention.go; this file owns
// only the traceable record and never deletes anything itself.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// copyCleanupMaxRun bounds the persisted history exactly like the
	// artifact cleanup history, so repeated maintenance never grows it.
	copyCleanupMaxRun = 64
)

type copyCleanupHistory struct {
	Runs []p.CleanupBatch `json:"runs"`
}

func (s *Server) copyCleanupPath() string {
	return filepath.Join(s.root, "storage", "copycleanup.json")
}

// ensureCopyCleanupDir makes sure storage/ is a real managed directory
// before any execution record is written; a symlinked or special path is
// refused, never traversed.
func (s *Server) ensureCopyCleanupDir() error {
	dir := filepath.Join(s.root, "storage")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if !plainDirChain(dir) {
		return errors.New("storage directory is not a managed directory")
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return errors.New("storage directory is not a managed directory")
	}
	return nil
}

// loadCopyCleanupHistory reads the persisted execution history without
// writing. A missing file is an empty history; a non-regular, unreadable
// or malformed file is an explicit error (never silently overwritten).
func (s *Server) loadCopyCleanupHistory() (copyCleanupHistory, error) {
	var hist copyCleanupHistory
	path := s.copyCleanupPath()
	dir := filepath.Dir(path)
	if info, err := os.Lstat(dir); err != nil {
		if os.IsNotExist(err) {
			return hist, nil
		}
		return hist, errors.New("storage directory unreadable")
	} else if !info.IsDir() || !plainDirChain(dir) {
		return hist, errors.New("storage directory is not a managed directory")
	}
	fi, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return hist, nil
		}
		return hist, errors.New("copy cleanup history unreadable")
	}
	if !fi.Mode().IsRegular() {
		return hist, errors.New("copy cleanup history is not a regular file")
	}
	data, ok := readFactFile(path)
	if !ok {
		return hist, errors.New("copy cleanup history unreadable")
	}
	if err := json.Unmarshal(data, &hist); err != nil {
		return hist, errors.New("copy cleanup history is corrupt")
	}
	for _, run := range hist.Runs {
		if run.At.IsZero() || run.State == "" || run.ReleasedBytes < 0 || run.EstimatedBytes < 0 {
			return hist, errors.New("copy cleanup history has an invalid record")
		}
	}
	return hist, nil
}

// saveCopyCleanupRun upserts one batch by its batch id and keeps a bounded
// history, mirroring the artifact cleanup record shape.
func (s *Server) saveCopyCleanupRun(run p.CleanupBatch) (saveErr error) {
	defer func() { s.noteCleanupPersistence(saveErr, []p.CleanupBatch{run}) }()
	if err := s.ensureCopyCleanupDir(); err != nil {
		return err
	}
	hist, err := s.loadCopyCleanupHistory()
	if err != nil {
		return err
	}
	hist.Runs, err = upsertCleanupHistory(hist.Runs, run, copyCleanupMaxRun, s.recordStorageReclaim)
	if err != nil {
		return err
	}
	return s.saveCopyCleanupHistory(hist)
}

// saveCopyCleanupHistory is the only write path for the persisted
// execution history, shared by single-run upserts and restart
// reconciliation, so a record that cannot be written fails every caller
// the same way.
func (s *Server) saveCopyCleanupHistory(hist copyCleanupHistory) error {
	if s.copyCleanupRecordFault != nil {
		if err := s.copyCleanupRecordFault(); err != nil {
			return err
		}
	}
	return s.atomicWrite(s.copyCleanupPath(), hist)
}

// CopyRetentionRuns returns the persisted execution records oldest first.
// The boolean reports a corrupt/unreadable history that must be surfaced
// as a fixed diagnostic note; no write happens here.
func (s *Server) CopyRetentionRuns() ([]p.CleanupBatch, bool) {
	hist, err := s.loadCopyCleanupHistory()
	if err != nil {
		return nil, true
	}
	out := make([]p.CleanupBatch, len(hist.Runs))
	copy(out, hist.Runs)
	return out, false
}

func recomputeCleanupReleased(batch *p.CleanupBatch) {
	var total int64
	var physical int64
	known := len(batch.Entries) > 0
	for i := range batch.Entries {
		total += batch.Entries[i].ReleasedBytes
		if released := batch.Entries[i].ReleasedAllocatedBytes; released != nil {
			physical += *released
		} else {
			known = false
		}
	}
	batch.ReleasedBytes = total
	batch.ReleasedAllocatedBytes = nil
	if known {
		batch.ReleasedAllocatedBytes = &physical
	}
}

// copyCleanupSuperseded reports whether a batch recorded after run
// (a later sweep round) exists in the history. Such a batch already
// wrote the live history this started round planned to write, so the
// older round must never count the same release again.
func copyCleanupSuperseded(hist copyCleanupHistory, idx int) bool {
	for j := idx + 1; j < len(hist.Runs); j++ {
		if hist.Runs[j].At.After(hist.Runs[idx].At) {
			return true
		}
	}
	return false
}

// reconcileCopyCleanup verifies a write-ahead started batch from an
// interrupted process against the real trend file and the persisted
// pre-cleanup original. A usable restore file with an unusable live
// history means the committed rewrite never verified and the process
// died before restoring: the original is recovered from disk now. A
// usable restore file identical to the live history means the process
// died before the commit: nothing was released. It only counts the
// estimated release when the old points are actually gone; a
// still-present old point is left for a later sweep with zero counted,
// and an unreadable history is recorded as a readable failure. Running
// this twice never counts the same release again because the record is
// marked Reconciled.
func (s *Server) reconcileCopyCleanup() error {
	hist, err := s.loadCopyCleanupHistory()
	if err != nil {
		return err
	}
	changed := []p.CleanupBatch{}
	for i := range hist.Runs {
		run := &hist.Runs[i]
		if run.State != "started" || run.Reconciled {
			continue
		}
		settled := true
		reclaimIdx := -1
		for j := range run.Entries {
			if run.Entries[j].Action == "reclaim" {
				reclaimIdx = j
				break
			}
		}
		if reclaimIdx < 0 {
			run.Reconciled = true
			run.State = "reconciled"
			changed = append(changed, *run)
			continue
		}
		e := &run.Entries[reclaimIdx]
		st := s.readCopyTrendDisk()
		restore, haveRestore := s.readCopyTrendRestore()
		switch {
		case haveRestore && !st.usable:
			// The committed rewrite never verified and the process died
			// before restoring: recover the persisted original. The
			// restore file stays behind if the recovery itself fails, so
			// the next start can try again.
			if rerr := s.restoreCopyTrendFromRestore(restore.points); rerr != nil {
				if e.Failure == "" {
					e.Failure = copyReasonReconcileFailed
					run.Failure = copyReasonReconcileFailed
				}
				// The recovery failed and the restore copy stays: keep
				// the record unsettled so the next reconcile (next
				// start, or under the sweep lock before its first
				// write) retries the recovery instead of leaving the
				// original unrecoverable.
				settled = false
			} else {
				if e.Failure == "" {
					e.Failure = copyReasonVerifyFailed
					run.Failure = copyReasonVerifyFailed
				}
				if rerr := s.removeCopyTrendRestore(); rerr != nil && e.Failure == "" {
					e.Failure = copyReasonReconcileFailed
					run.Failure = copyReasonReconcileFailed
				}
			}
		case !st.usable:
			if e.Failure == "" {
				e.Failure = copyReasonReconcileFailed
				run.Failure = copyReasonReconcileFailed
			}
		case haveRestore && reflect.DeepEqual(st.points, restore.points):
			// Interrupted before the staged copy was committed: the live
			// history is still the pre-cleanup original; nothing released.
			if rerr := s.removeCopyTrendRestore(); rerr != nil && e.Failure == "" {
				e.Failure = copyReasonReconcileFailed
				run.Failure = copyReasonReconcileFailed
			}
		default:
			if copyCleanupSuperseded(hist, i) {
				// A later recorded batch already acted on the same live
				// history and owns the release attribution: this older
				// started round settles at zero so the same bytes are
				// never counted twice. A restore copy still on disk
				// belongs to the later round and is left for it.
				e.ReleasedBytes = 0
				e.Action = ""
				break
			}
			windowStart := copyTrendWindowStart(run.At)
			oldLeft := false
			for _, tp := range st.points {
				if copyTrendReliable(tp.At, run.At) && tp.At.Before(windowStart) {
					oldLeft = true
					break
				}
			}
			if !oldLeft {
				e.ReleasedBytes = e.EstimatedBytes
				e.Action = ""
			}
			if !oldLeft || haveRestore {
				// A verified commit is final; the restore copy of an
				// uncommitted or externally changed round is dropped only
				// when it can no longer mislead a later recovery.
				if rerr := s.removeCopyTrendRestore(); rerr != nil && e.Failure == "" {
					e.Failure = copyReasonReconcileFailed
					run.Failure = copyReasonReconcileFailed
				}
			}
		}
		recomputeCleanupReleased(run)
		if settled {
			run.Reconciled = true
			run.State = "reconciled"
		}
		changed = append(changed, *run)
	}
	if len(changed) == 0 {
		return nil
	}
	err = s.saveCopyCleanupHistory(hist)
	s.noteCleanupPersistence(err, changed)
	return err
}
