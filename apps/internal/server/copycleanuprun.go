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
func (s *Server) saveCopyCleanupRun(run p.CleanupBatch) error {
	if err := s.ensureCopyCleanupDir(); err != nil {
		return err
	}
	hist, err := s.loadCopyCleanupHistory()
	if err != nil {
		return err
	}
	found := false
	for i := range hist.Runs {
		if hist.Runs[i].Batch == run.Batch {
			hist.Runs[i] = run
			found = true
			break
		}
	}
	if !found {
		hist.Runs = append(hist.Runs, run)
	}
	if len(hist.Runs) > copyCleanupMaxRun {
		hist.Runs = hist.Runs[len(hist.Runs)-copyCleanupMaxRun:]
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

func recomputeCopyReleased(batch *p.CleanupBatch) {
	var total int64
	for i := range batch.Entries {
		total += batch.Entries[i].ReleasedBytes
	}
	batch.ReleasedBytes = total
}

// reconcileCopyCleanup verifies a write-ahead started batch from an
// interrupted process against the real trend file. It only counts the
// estimated release when the old points are actually gone; a still-present
// old point is left for a later sweep with zero counted, and an unreadable
// history is recorded as a readable failure. Running this twice never
// counts the same release again because the record is marked Reconciled.
func (s *Server) reconcileCopyCleanup() error {
	hist, err := s.loadCopyCleanupHistory()
	if err != nil {
		return err
	}
	changed := false
	for i := range hist.Runs {
		run := &hist.Runs[i]
		if run.State != "started" || run.Reconciled {
			continue
		}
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
			changed = true
			continue
		}
		e := &run.Entries[reclaimIdx]
		st := s.readCopyTrendDisk()
		switch {
		case !st.usable:
			if e.Failure == "" {
				e.Failure = copyReasonReconcileFailed
				run.Failure = copyReasonReconcileFailed
			}
		default:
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
		}
		recomputeCopyReleased(run)
		run.Reconciled = true
		run.State = "reconciled"
		changed = true
	}
	if !changed {
		return nil
	}
	return s.atomicWrite(s.copyCleanupPath(), hist)
}
