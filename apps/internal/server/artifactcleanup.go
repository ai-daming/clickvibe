package server

// #640: retention preview, execution and reconciliation for issue
// artifacts. The preview and the sweep share ONE planner: every reason,
// earliest reliable reclaim time, action and byte estimate comes from the
// same authoritative state — the recorded references, the terminal end
// mark and the actual content on disk. There is no second policy store.
//
// Every execution persists a write-ahead batch record under
// artifactcleanup/: a crash between an action and its accounting is
// reconciled against the real disk state on startup, a repeated sweep of
// an already reclaimed digest releases zero bytes, and a failed
// verification keeps the recoverable original in place with a bounded,
// redacted failure recorded in the batch.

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

const (
	artifactCleanupScope  = "server_artifact"
	artifactCleanupDir    = "artifactcleanup"
	artifactCleanupMaxRun = 64
)

type artifactPlanAction struct {
	digest   string
	action   string // "", "compress" or "reclaim"
	formal   bool
	category string
}

type artifactPlan struct {
	batch   p.CleanupBatch
	actions []artifactPlanAction
	err     error
}

// buildArtifactPlan is the single authoritative planner shared by the
// preview and the executor. block is non-empty when the issue itself is
// not safely reclaimable (active, not terminal, no reliable end time,
// reopened or an unreadable archive); every artifact is then listed as
// retained with no eligible time. A damaged protection directory is
// reported per entry and returned as the plan error — never silently
// treated as unprotected.
func (s *Server) buildArtifactPlan(m endMark, st artifactRefState, now time.Time, block string) artifactPlan {
	adir := s.artifactDir(m.Project, m.Issue)
	owner := m.Project + "#" + m.Issue
	plan := artifactPlan{batch: p.CleanupBatch{
		Batch:   token(),
		Scope:   artifactCleanupScope,
		Owner:   owner,
		Project: m.Project,
		Issue:   m.Issue,
		At:      now.UTC(),
		Entries: []p.CleanupEntry{},
	}}
	digests := make([]string, 0, len(st.Rels))
	for digest := range st.Rels {
		digests = append(digests, digest)
	}
	sort.Strings(digests)
	for _, digest := range digests {
		rels := append([]string(nil), st.Rels[digest]...)
		sort.Strings(rels)
		entry := p.CleanupEntry{
			Scope:          artifactCleanupScope,
			Owner:          owner,
			Target:         digest,
			Kind:           "artifact",
			Path:           strings.Join(rels, ","),
			EstimatedBytes: artifactContentBytes(adir, digest),
		}
		onlyOriginal := len(rels) > 0
		for _, rel := range rels {
			if !originalDigest(rel, digest) {
				onlyOriginal = false
				break
			}
		}
		if onlyOriginal {
			entry.Kind = "original"
		}
		act := artifactPlanAction{digest: digest}
		switch {
		case artifactKept(adir, digest):
			entry.Reason = "pinned"
		case st.Permanent[digest] != "":
			entry.Reason = st.Permanent[digest]
		case block != "":
			entry.Reason = block
		default:
			pending, err := artifactPendingReadonly(adir, digest)
			if err != nil {
				entry.Reason = "protection_unreadable"
				entry.Failure = Safe(err)
				if plan.err == nil {
					plan.err = fmt.Errorf("artifact %s protection: %w", digest, err)
				}
				break
			}
			if pending {
				entry.Reason = "unconfirmed_pending"
				break
			}
			formal, retention, category := artifactRefsRetention(rels)
			if retention == 0 {
				entry.Reason = "unmanaged_legacy"
				break
			}
			status := artifactContentStatus(adir, digest)
			due := !now.Before(m.EndedAt.Add(retention))
			if formal {
				due = !now.Before(m.EndedAt.Add(artifactFormalKeep))
			}
			switch status {
			case "expired":
				entry.Reason = "already_expired"
			case "missing":
				entry.Reason = "artifact_missing"
				if due {
					entry.Action = "reclaim"
					act.action, act.formal, act.category = "reclaim", formal, category
				}
			case "corrupt":
				entry.Reason = "artifact_corrupt"
				entry.Failure = "artifact archive is corrupt"
				if due {
					entry.Action = "reclaim"
					act.action, act.formal, act.category = "reclaim", formal, category
				}
			default:
				if formal {
					if due {
						entry.Reason = "candidate_formal_expired"
					} else {
						entry.Reason = "candidate_formal_retention"
					}
				} else {
					if due {
						entry.Reason = "temporary_expired"
					} else {
						entry.Reason = "temporary_retention"
					}
				}
				eligible := m.EndedAt.Add(retention)
				if formal {
					eligible = m.EndedAt.Add(artifactFormalKeep)
				}
				e := eligible.UTC()
				entry.EligibleAt = &e
				if status != "expired" {
					if formal {
						if due {
							entry.Action = "reclaim"
							act.action, act.formal, act.category = "reclaim", formal, category
							entry.Reclaimable = status == "online" || status == "compressed"
						} else if !now.Before(m.EndedAt.Add(artifactFormalCompress)) && status == "online" {
							entry.Action = "compress"
							act.action, act.formal, act.category = "compress", formal, category
						}
					} else if due {
						entry.Action = "reclaim"
						act.action, act.formal, act.category = "reclaim", formal, category
						entry.Reclaimable = status == "online" || status == "compressed"
					}
				}
			}
		}
		plan.batch.Entries = append(plan.batch.Entries, entry)
		plan.actions = append(plan.actions, act)
	}
	for _, e := range plan.batch.Entries {
		if e.EligibleAt != nil {
			plan.batch.EstimatedBytes += e.EstimatedBytes
		}
	}
	return plan
}

func recomputeBatchReleased(batch *p.CleanupBatch) {
	var total int64
	for i := range batch.Entries {
		total += batch.Entries[i].ReleasedBytes
	}
	batch.ReleasedBytes = total
}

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

// artifactIssueBlock returns the fixed reason an issue's artifacts must not
// be reclaimed right now, or "" when the terminal clock and decision are
// safe to plan against.
func (s *Server) artifactIssueBlock(project, issue string, m endMark, haveMark bool, d *decision) string {
	if l, ok := s.activeLease(project, issue); ok && l.Job.Claim != "" {
		return "issue_active"
	}
	if !haveMark {
		return "issue_not_terminal"
	}
	if m.EndedAt.IsZero() {
		return "end_time_unknown"
	}
	if d != nil && !terminalDecision(*d) {
		return "issue_not_terminal"
	}
	return ""
}

// ArtifactRetentionPreview builds the read-only preview of one issue's
// artifacts. It writes nothing, creates no lock file, calls no host and
// never changes retention state. The returned batch is derived in one
// pass by the same planner the sweep uses.
func (s *Server) ArtifactRetentionPreview(ctx context.Context, project, issue string) (p.CleanupBatch, error) {
	pr, ok := s.projects[project]
	if !ok || issue == "" {
		return p.CleanupBatch{}, os.ErrNotExist
	}
	m, haveMark := s.readIssueEnd(project, issue)
	now := s.now()
	if m.Project == "" {
		m.Project, m.Issue = project, issue
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return p.CleanupBatch{}, err
	}
	d, dErr := readDecision(ctx, pr, issue)
	if dErr != nil {
		d = decision{}
	}
	s.archive.Lock()
	a, have, archErr := loadArchive(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	if have {
		if a.Project != project || a.Issue != issue {
			archErr = fmt.Errorf("archive scope mismatch")
		}
	}
	if archErr != nil {
		a = issueArchive{Project: project, Issue: issue}
	}
	state, refErr := s.collectArtifactRefState(project, issue, &a, &d)
	s.archive.Unlock()
	if refErr != nil {
		return p.CleanupBatch{}, refErr
	}
	block := s.artifactIssueBlock(project, issue, m, haveMark, &d)
	if archErr != nil {
		block = "archive_corrupt"
	}
	if dErr != nil && block == "" {
		block = "decision_unavailable"
	}
	plan := s.buildArtifactPlan(m, state, now, block)
	if archErr != nil {
		plan.batch.Failure = Safe(archErr)
	}
	if dErr != nil && archErr == nil && block == "" {
		plan.batch.Failure = Safe(dErr)
	}
	return plan.batch, nil
}

// ArtifactRetentionBatches enumerates the issues with local artifact
// state — durable end marks and still-active/reopened origins that own an
// artifact directory — and builds their previews read-only. It is the
// single entry ledger's /api/storage retention section reuses.
func (s *Server) ArtifactRetentionBatches(ctx context.Context) []p.CleanupBatch {
	type key struct{ project, issue string }
	seen := map[key]bool{}
	keys := []key{}
	addKey := func(project, issue string) {
		if project == "" || issue == "" {
			return
		}
		if _, ok := s.projects[project]; !ok {
			return
		}
		k := key{project, issue}
		if seen[k] {
			return
		}
		seen[k] = true
		keys = append(keys, k)
	}
	files, err := os.ReadDir(filepath.Join(s.root, "ends"))
	if err == nil {
		names := make([]string, 0, len(files))
		for _, f := range files {
			if strings.HasSuffix(f.Name(), ".json") {
				names = append(names, f.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			b, err := os.ReadFile(filepath.Join(s.root, "ends", name))
			if err != nil {
				continue
			}
			var m endMark
			if json.Unmarshal(b, &m) != nil {
				continue
			}
			addKey(m.Project, m.Issue)
		}
	}
	// Active and reopened issues still hold protected artifacts: discover
	// them from their durable origin routing, but only when an artifact
	// directory exists so unrelated history adds no preview work.
	if origins, err := os.ReadDir(filepath.Join(s.root, "origins")); err == nil {
		for _, f := range origins {
			b, err := os.ReadFile(filepath.Join(s.root, "origins", f.Name()))
			if err != nil {
				continue
			}
			var o origin
			if json.Unmarshal(b, &o) != nil || o.Project == "" || o.Issue == "" {
				continue
			}
			if _, hosted := s.projects[o.Project]; !hosted {
				continue
			}
			if info, err := os.Lstat(s.artifactDir(o.Project, o.Issue)); err != nil || !info.IsDir() {
				continue
			}
			addKey(o.Project, o.Issue)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].project != keys[j].project {
			return keys[i].project < keys[j].project
		}
		return keys[i].issue < keys[j].issue
	})
	out := make([]p.CleanupBatch, 0, len(keys))
	for _, k := range keys {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		batch, err := s.ArtifactRetentionPreview(ctx, k.project, k.issue)
		if err != nil {
			out = append(out, p.CleanupBatch{
				Scope: artifactCleanupScope, Owner: k.project + "#" + k.issue,
				Project: k.project, Issue: k.issue, At: s.now().UTC(),
				Entries: []p.CleanupEntry{}, Failure: Safe(err),
			})
			continue
		}
		out = append(out, batch)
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
