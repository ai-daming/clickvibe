package server

// #640 artifact cleanup execution records: write-ahead batch persistence,
// restart reconciliation and explicit execution on top of the shared
// planner. Preview never writes; this file owns every mutation record.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func (s *Server) cleanupHistoryPath(project, issue string) string {
	return filepath.Join(s.root, artifactCleanupDir, hash(project, issue)+".json")
}

type cleanupHistory struct {
	Runs []p.CleanupBatch `json:"runs"`
}

func (s *Server) loadCleanupHistory(project, issue string) (cleanupHistory, error) {
	var hist cleanupHistory
	b, err := os.ReadFile(s.cleanupHistoryPath(project, issue))
	if os.IsNotExist(err) {
		return hist, nil
	}
	if err != nil {
		return hist, err
	}
	if err := json.Unmarshal(b, &hist); err != nil {
		return hist, err
	}
	return hist, nil
}

func (s *Server) ensureCleanupDir() error {
	dir := filepath.Join(s.root, artifactCleanupDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		if err == nil {
			err = errors.New("artifact cleanup directory is not a managed directory")
		}
		return err
	}
	return nil
}

// saveCleanupRun upserts one batch execution record by its batch id,
// keeping a bounded history so an old run never grows the server forever.
func (s *Server) saveCleanupRun(run p.CleanupBatch) error {
	if err := s.ensureCleanupDir(); err != nil {
		return err
	}
	hist, err := s.loadCleanupHistory(run.Project, run.Issue)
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
	if len(hist.Runs) > artifactCleanupMaxRun {
		hist.Runs = hist.Runs[len(hist.Runs)-artifactCleanupMaxRun:]
	}
	return s.atomicWrite(s.cleanupHistoryPath(run.Project, run.Issue), hist)
}

// ArtifactRetentionRuns reads the persisted execution records of one
// issue without writing anything. Oldest first, newest last.
func (s *Server) ArtifactRetentionRuns(project, issue string) []p.CleanupBatch {
	hist, err := s.loadCleanupHistory(project, issue)
	if err != nil {
		return nil
	}
	out := make([]p.CleanupBatch, len(hist.Runs))
	copy(out, hist.Runs)
	return out
}

// ArtifactRetentionRunsAll reads every persisted execution record under
// artifactcleanup/ (read-only, newest file order stable by issue hash).
func (s *Server) ArtifactRetentionRunsAll() []p.CleanupBatch {
	out := []p.CleanupBatch{}
	files, err := os.ReadDir(filepath.Join(s.root, artifactCleanupDir))
	if err != nil {
		return out
	}
	names := make([]string, 0, len(files))
	for _, f := range files {
		if strings.HasSuffix(f.Name(), ".json") {
			names = append(names, f.Name())
		}
	}
	sort.Strings(names)
	for _, name := range names {
		b, err := os.ReadFile(filepath.Join(s.root, artifactCleanupDir, name))
		if err != nil {
			continue
		}
		var hist cleanupHistory
		if json.Unmarshal(b, &hist) != nil {
			continue
		}
		out = append(out, hist.Runs...)
	}
	return out
}

// reconcileCleanupRun replays one interrupted batch record against the
// real disk state: only bytes actually gone from the content are counted,
// a completed zero is never counted twice, and an anomaly is recorded as
// a readable failure rather than fabricated success.
func (s *Server) reconcileCleanupRun(run *p.CleanupBatch) bool {
	if run.State != "started" {
		return false
	}
	adir := s.artifactDir(run.Project, run.Issue)
	if run.Reconciled {
		return false
	}
	for i := range run.Entries {
		e := &run.Entries[i]
		if e.Action != "compress" && e.Action != "reclaim" {
			continue
		}
		if e.Failure != "" {
			continue
		}
		status := artifactContentStatus(adir, e.Target)
		cur := digestFileBytes(adir, e.Target)
		switch e.Action {
		case "compress":
			switch status {
			case "compressed":
				if e.EstimatedBytes > cur {
					e.ReleasedBytes = e.EstimatedBytes - cur
				}
				e.Action = ""
				e.Reclaimable = false
			case "online":
				// Still the verified original (perhaps both copies exist):
				// nothing was lost and the next sweep retries cleanly.
			case "missing":
				e.Failure = "reconcile: content missing after interrupted compression"
			case "corrupt":
				e.Failure = "reconcile: artifact corrupt after interrupted compression"
			}
		case "reclaim":
			switch status {
			case "expired":
				if cur > 0 {
					if e.EstimatedBytes > cur {
						e.ReleasedBytes = e.EstimatedBytes - cur
					}
				} else {
					e.ReleasedBytes = e.EstimatedBytes
				}
				e.Action = ""
				e.Reclaimable = false
			case "online", "compressed":
				// A partial action may already have removed bytes (for
				// example the original after compression succeeded before
				// expiry failed). Count only the observed content delta;
				// the next sweep plans from the current bytes and never
				// counts them again.
				if e.EstimatedBytes > cur {
					e.ReleasedBytes = e.EstimatedBytes - cur
				}
			case "missing":
				e.Failure = "reconcile: content missing without a verified tombstone"
			case "corrupt":
				e.Failure = "reconcile: artifact corrupt"
			}
		}
	}
	run.Reconciled = true
	run.State = "reconciled"
	recomputeBatchReleased(run)
	for i := range run.Entries {
		if run.Entries[i].Failure != "" {
			run.Failure = run.Entries[i].Failure
			break
		}
	}
	return true
}

// reconcileArtifactCleanup scans persisted execution records once after a
// restart and reconciles every interrupted batch from observed disk state.
func (s *Server) reconcileArtifactCleanup() error {
	files, err := os.ReadDir(filepath.Join(s.root, artifactCleanupDir))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var firstErr error
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		path := filepath.Join(s.root, artifactCleanupDir, f.Name())
		b, err := os.ReadFile(path)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		var hist cleanupHistory
		if err := json.Unmarshal(b, &hist); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		changed := false
		for i := range hist.Runs {
			if hist.Runs[i].State == "started" && !hist.Runs[i].Reconciled {
				s.reconcileCleanupRun(&hist.Runs[i])
				changed = true
			}
		}
		if !changed {
			continue
		}
		if err := s.ensureCleanupDir(); err == nil {
			err = s.atomicWrite(path, hist)
			if err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// executeArtifactPlan runs one planned batch under the per-issue reflock:
// the pending/keep re-check, the verified action and its byte accounting
// commit per digest. The write-ahead record exists before the first
// action, is updated after every item, and a failure records both the
// bounded cause and the bytes actually released while keeping every
// recoverable original in place.
func (s *Server) executeArtifactPlan(plan artifactPlan, now time.Time) error {
	run := plan.batch
	run.State = "started"
	run.Failure = ""
	for i := range run.Entries {
		run.Entries[i].ReleasedBytes = 0
	}
	if plan.err != nil {
		run.State = "failed"
		run.Failure = Safe(plan.err)
		if err := s.saveCleanupRun(run); err != nil {
			return fmt.Errorf("%v; recording cleanup failure: %w", Safe(plan.err), err)
		}
		return plan.err
	}
	if err := s.saveCleanupRun(run); err != nil {
		return fmt.Errorf("recording cleanup start: %w", err)
	}
	adir := s.artifactDir(run.Project, run.Issue)
	fail := func(idx int, err error) error {
		e := &run.Entries[idx]
		e.Failure = Safe(err)
		e.Action = ""
		recomputeBatchReleased(&run)
		run.State = "failed"
		run.Failure = Safe(err)
		if serr := s.saveCleanupRun(run); serr != nil {
			return fmt.Errorf("%s; recording cleanup failure: %w", Safe(err), serr)
		}
		return err
	}
	for i := range run.Entries {
		act := plan.actions[i]
		if act.action == "" {
			continue
		}
		entry := &run.Entries[i]
		digest := act.digest
		unlock, err := holdReflock(adir)
		if err != nil {
			return fail(i, fmt.Errorf("artifact %s protection: %w", digest, err))
		}
		pending, perr := hasArtifactPendingLocked(adir, digest)
		if perr != nil {
			unlock.Close()
			return fail(i, fmt.Errorf("artifact %s pending check: %w", digest, perr))
		}
		if pending {
			unlock.Close()
			entry.Reason = "unconfirmed_pending"
			entry.Action = ""
			entry.Reclaimable = false
			entry.EligibleAt = nil
			recomputeBatchReleased(&run)
			if err := s.saveCleanupRun(run); err != nil {
				return fmt.Errorf("recording cleanup state: %w", err)
			}
			continue
		}
		if artifactKept(adir, digest) {
			unlock.Close()
			entry.Reason = "pinned"
			entry.Action = ""
			entry.Reclaimable = false
			entry.EligibleAt = nil
			entry.Failure = ""
			recomputeBatchReleased(&run)
			if err := s.saveCleanupRun(run); err != nil {
				return fmt.Errorf("recording cleanup state: %w", err)
			}
			continue
		}
		entry.Failure = ""
		before := digestFileBytes(adir, digest)
		switch act.action {
		case "compress":
			err = s.compressOne(adir, digest)
		case "reclaim":
			err = s.reclaimOne(adir, filepath.Join(adir, digest), digest, act.category)
		}
		after := digestFileBytes(adir, digest)
		unlock.Close()
		if err != nil {
			if before > after {
				entry.ReleasedBytes = before - after
			}
			entry.Reclaimable = false
			return fail(i, err)
		}
		if before > after {
			entry.ReleasedBytes = before - after
		}
		entry.Action = ""
		entry.Reclaimable = false
		recomputeBatchReleased(&run)
		if err := s.saveCleanupRun(run); err != nil {
			return fmt.Errorf("recording cleanup result: %w", err)
		}
	}
	run.State = "completed"
	run.Failure = ""
	recomputeBatchReleased(&run)
	if err := s.saveCleanupRun(run); err != nil {
		return fmt.Errorf("recording cleanup completion: %w", err)
	}
	return nil
}

// ExecuteArtifactCleanup is the explicit execution entry for one ended
// issue: it performs the same host/terminal/lock checks as the periodic
// sweep, executes the shared planner and returns the persisted batch
// record. A reopened, active or non-terminal issue is refused without
// touching any artifact.
func (s *Server) ExecuteArtifactCleanup(ctx context.Context, project, issue string) (p.CleanupBatch, error) {
	pr, ok := s.projects[project]
	if !ok || issue == "" {
		return p.CleanupBatch{}, os.ErrNotExist
	}
	unlock := s.pl(project)
	unlock.Lock()
	defer unlock.Unlock()
	m, have := s.readIssueEnd(project, issue)
	if !have {
		preview, _ := s.ArtifactRetentionPreview(ctx, project, issue)
		return preview, errors.New("issue has no confirmed terminal time")
	}
	if m.EndedAt.IsZero() {
		preview, _ := s.ArtifactRetentionPreview(ctx, project, issue)
		return preview, errors.New("issue end time is unknown; nothing reclaimed")
	}
	if l, active := s.activeLease(project, issue); active && l.Job.Claim != "" {
		preview, _ := s.ArtifactRetentionPreview(ctx, project, issue)
		return preview, errors.New("issue is active; nothing reclaimed")
	}
	// One bounded host read catches an external reopen before any plan or
	// reclaim, the same protection the periodic sweep applies.
	hctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	fresh, herr := s.hosts[project].Get(hctx, issue)
	cancel()
	if herr != nil {
		preview, _ := s.ArtifactRetentionPreview(ctx, project, issue)
		return preview, fmt.Errorf("verify issue state: %s", Safe(herr))
	}
	if !fresh.Closed {
		s.clearIssueEnd(project, issue)
		preview, _ := s.ArtifactRetentionPreview(ctx, project, issue)
		return preview, errors.New("issue was reopened; nothing reclaimed")
	}
	d, err := readDecision(ctx, pr, issue)
	if err != nil {
		return p.CleanupBatch{}, err
	}
	if !terminalDecision(d) {
		preview, _ := s.ArtifactRetentionPreview(ctx, project, issue)
		return preview, errors.New("issue is not terminal; nothing reclaimed")
	}
	s.archive.Lock()
	a, have, err := loadArchive(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	if err == nil && !have {
		a = issueArchive{Project: project, Issue: issue, EndedAt: m.EndedAt, Phase: "compressed", Prints: map[string]string{}}
	}
	if err == nil {
		err = s.reclaimArtifacts(ctx, m, &a, &d)
	}
	s.archive.Unlock()
	runs := s.ArtifactRetentionRuns(project, issue)
	if len(runs) == 0 {
		return p.CleanupBatch{}, err
	}
	return runs[len(runs)-1], err
}
