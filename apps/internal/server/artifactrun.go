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
func (s *Server) saveCleanupRun(run p.CleanupBatch) (saveErr error) {
	defer func() { s.noteCleanupPersistence(saveErr, []p.CleanupBatch{run}) }()
	if err := s.ensureCleanupDir(); err != nil {
		return err
	}
	hist, err := s.loadCleanupHistory(run.Project, run.Issue)
	if err != nil {
		return err
	}
	hist.Runs, err = upsertCleanupHistory(hist.Runs, run, artifactCleanupMaxRun, s.recordStorageReclaim)
	if err != nil {
		return err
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

// laterCountedAttribution reports whether a later batch of the same
// issue already acted on the same content and accounted a release for
// it. A settled-in-order history can only produce this for records left
// started by an older build; crediting such a run again would attribute
// the same bytes twice.
func laterCountedAttribution(later []p.CleanupBatch, target string) bool {
	for _, r := range later {
		for _, e := range r.Entries {
			if e.Target == target && e.Failure == "" && e.Action == "" && e.ReleasedBytes > 0 {
				return true
			}
		}
	}
	return false
}

// reconcileCleanupRun replays one interrupted batch record against the
// real disk state: only bytes actually gone from the content are counted,
// a completed zero is never counted twice, a release already attributed
// by a later batch of the same issue is never counted again, and an
// anomaly is recorded as a readable failure rather than fabricated
// success.
func (s *Server) reconcileCleanupRun(run *p.CleanupBatch, later []p.CleanupBatch) bool {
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
		attributed := laterCountedAttribution(later, e.Target)
		status := artifactContentStatus(adir, e.Target)
		cur := digestFileBytes(adir, e.Target)
		switch e.Action {
		case "compress":
			switch status {
			case "compressed":
				if !attributed && e.EstimatedBytes > cur {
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
				if attributed {
					// A later batch already accounted this content's
					// release; the observed empty slot is its doing.
				} else if cur > 0 {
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
				if !attributed && e.EstimatedBytes > cur {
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
	recomputeCleanupReleased(run)
	for i := range run.Entries {
		if run.Entries[i].Failure != "" {
			run.Failure = run.Entries[i].Failure
			break
		}
	}
	return true
}

// settleStartedRuns settles every still-started execution record of one
// issue, oldest first, from the real disk state and persists the result.
// Callers hold the issue's terminal authority (the shared terminal
// gate's held issue lock, for the periodic sweep and the explicit
// execution alike) and the archive lock, so a batch that is being
// settled can never race a batch that is about to act: with settlement
// serialized ahead of every execution entry (periodic sweep and explicit
// execution alike), the disk delta observed while settling a started run
// is that run's own doing and attributing it once is safe. When a started
// record cannot be settled safely — its history is unreadable or the
// settlement cannot be persisted — the error is returned and the caller
// must not advance any related cleanup action.
func (s *Server) settleStartedRuns(project, issue string) error {
	hist, err := s.loadCleanupHistory(project, issue)
	if err != nil {
		return fmt.Errorf("settle previous cleanup records: %w", err)
	}
	changed := []p.CleanupBatch{}
	for i := range hist.Runs {
		if hist.Runs[i].State == "started" && !hist.Runs[i].Reconciled {
			if s.reconcileCleanupRun(&hist.Runs[i], hist.Runs[i+1:]) {
				changed = append(changed, hist.Runs[i])
			}
		}
	}
	if len(changed) == 0 {
		return nil
	}
	err = s.ensureCleanupDir()
	if err == nil {
		err = s.atomicWrite(s.cleanupHistoryPath(project, issue), hist)
	}
	s.noteCleanupPersistence(err, changed)
	if err != nil {
		return fmt.Errorf("settle previous cleanup records: %w", err)
	}
	return nil
}

// reconcileArtifactCleanup scans persisted execution records once after a
// restart and reconciles every interrupted batch from observed disk state.
// Before any execution entry can act, settleStartedRuns applies the same
// reconciliation under the execution locks, so a later batch never runs
// while an older started record is unsettled.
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
		changed := []p.CleanupBatch{}
		for i := range hist.Runs {
			if hist.Runs[i].State == "started" && !hist.Runs[i].Reconciled {
				if s.reconcileCleanupRun(&hist.Runs[i], hist.Runs[i+1:]) {
					changed = append(changed, hist.Runs[i])
				}
			}
		}
		if len(changed) == 0 {
			continue
		}
		err = s.ensureCleanupDir()
		if err == nil {
			err = s.atomicWrite(path, hist)
		}
		s.noteCleanupPersistence(err, changed)
		if err != nil && firstErr == nil {
			firstErr = err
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
		if plan.actions[i].action == "" || plan.err != nil {
			run.Entries[i].ReleasedAllocatedBytes = new(int64)
		}
	}
	if plan.err != nil {
		run.State = "failed"
		run.Failure = Safe(plan.err)
		recomputeCleanupReleased(&run)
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
		for i := idx + 1; i < len(run.Entries); i++ {
			run.Entries[i].ReleasedAllocatedBytes = new(int64)
		}
		recomputeCleanupReleased(&run)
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
			entry.ReleasedAllocatedBytes = new(int64)
			return fail(i, fmt.Errorf("artifact %s protection: %w", digest, err))
		}
		pending, perr := hasArtifactPendingLocked(adir, digest)
		if perr != nil {
			unlock.Close()
			entry.ReleasedAllocatedBytes = new(int64)
			return fail(i, fmt.Errorf("artifact %s pending check: %w", digest, perr))
		}
		if pending {
			unlock.Close()
			entry.Reason = "unconfirmed_pending"
			entry.Action = ""
			entry.Reclaimable = false
			entry.EligibleAt = nil
			entry.ReleasedAllocatedBytes = new(int64)
			recomputeCleanupReleased(&run)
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
			entry.ReleasedAllocatedBytes = new(int64)
			recomputeCleanupReleased(&run)
			if err := s.saveCleanupRun(run); err != nil {
				return fmt.Errorf("recording cleanup state: %w", err)
			}
			continue
		}
		entry.Failure = ""
		before := digestFileBytes(adir, digest)
		paths := artifactAllocationFootprint(adir, digest)
		allocation := observeAllocation(paths)
		switch act.action {
		case "compress":
			err = s.compressOne(adir, digest)
		case "reclaim":
			err = s.reclaimOne(adir, filepath.Join(adir, digest), digest, act.category)
		}
		after := digestFileBytes(adir, digest)
		entry.ReleasedAllocatedBytes = allocation.released(paths)
		allocation.close()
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
		recomputeCleanupReleased(&run)
		if err := s.saveCleanupRun(run); err != nil {
			return fmt.Errorf("recording cleanup result: %w", err)
		}
	}
	run.State = "completed"
	run.Failure = ""
	recomputeCleanupReleased(&run)
	if err := s.saveCleanupRun(run); err != nil {
		return fmt.Errorf("recording cleanup completion: %w", err)
	}
	return nil
}

// ExecuteArtifactCleanup is the explicit execution entry for one ended
// issue. It adopts the shared two-phase terminal gate: both passes
// validate the exact end cycle, the latest decision and the lease under
// the issue's keyed authority, and the one bounded host read between them
// runs with no project or issue lock held, so a slow or failing remote
// never stalls the same project's business writes, claims or maintenance.
// Only a confirmed verdict — with the issue authority still held —
// advances to the shared planner's reclaim under the project and archive
// locks. A reopened, re-claimed, non-terminal, stale-cycle or busy issue
// is refused without touching any artifact, and a failed host or decision
// read keeps every record with a redactable diagnostic.
func (s *Server) ExecuteArtifactCleanup(ctx context.Context, project, issue string) (p.CleanupBatch, error) {
	if _, ok := s.projects[project]; !ok || issue == "" {
		return p.CleanupBatch{}, os.ErrNotExist
	}
	// A mark that exists but cannot be trusted — read error, corrupt
	// document, foreign identity — is never collapsed into an absent one:
	// the round refuses with the redactable cause and keeps every record,
	// exactly like the periodic sweep does.
	m, have, merr := s.readIssueEndTrust(project, issue)
	if merr != nil {
		preview, _ := s.ArtifactRetentionPreview(ctx, project, issue)
		return preview, merr
	}
	if !have {
		preview, _ := s.ArtifactRetentionPreview(ctx, project, issue)
		return preview, errors.New("issue has no confirmed terminal time")
	}
	if m.EndedAt.IsZero() {
		preview, _ := s.ArtifactRetentionPreview(ctx, project, issue)
		return preview, errors.New("issue end time is unknown; nothing reclaimed")
	}
	refuse := func(err error) (p.CleanupBatch, error) {
		preview, _ := s.ArtifactRetentionPreview(ctx, project, issue)
		return preview, err
	}
	// Two validated passes around one lock-free host read; the confirmed
	// verdict carries the held issue authority for the reclaim below.
	res := s.confirmIssueTerminal(ctx, project, issue, m, terminalGateOpts{Hold: true})
	switch res.Verdict {
	case terminalConfirmed:
	case terminalActiveLease:
		return refuse(errors.New("issue is active; nothing reclaimed"))
	case terminalHostError:
		return refuse(fmt.Errorf("verify issue state: %s", Safe(res.Err)))
	case terminalDecisionError:
		return refuse(fmt.Errorf("verify issue state: %s", Safe(res.Err)))
	case terminalMarkUnreadable:
		// The mark that bound this round cannot be trusted any more: the
		// cause is the diagnostic, not a collapsed "changed" verdict.
		return refuse(res.Err)
	case terminalDecisionChanged:
		// The decision's revision moved during the host read while still
		// reading terminal: neither observation is the one the host
		// answered for, so the round refuses and the next one re-plans.
		return refuse(errors.New("issue changed while verifying; nothing reclaimed"))
	case terminalReopened:
		return refuse(errors.New("issue was reopened; nothing reclaimed"))
	case terminalNotTerminal:
		return refuse(errors.New("issue is not terminal; nothing reclaimed"))
	case terminalBusy:
		return refuse(errors.New("issue is busy; nothing reclaimed"))
	default: // mark missing, changed or legacy: the cycle moved under us
		return refuse(errors.New("issue changed while verifying; nothing reclaimed"))
	}
	defer res.Unlock()
	// The reclaim is local, bounded file work under the archive lock, with
	// the held issue authority standing in for a project lock: a concurrent
	// sweep round for the same issue fails its own gate pass as busy, and
	// every legacy project writer stays excluded by the same authority, so
	// only one batch ever runs for one issue. Reference safety stays with
	// the planner's reflock re-checks.
	d := res.Decision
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
