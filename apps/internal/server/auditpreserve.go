package server

// Shared durable audit preservation and recovery (#706).
//
// One audit fact is archived in the authoritative archive (the issue's
// event directory or the unrouted auditlog) with the existing attribution,
// redaction, archive and idempotency semantics. A durable copy is written
// ahead of every archive attempt under auditspool/ so a process
// interruption after an archive failure can never drop the fact; the
// pending copy is removed only after the archive confirms the exact event
// (first write or existing-fact dedupe). Replaying only ever writes the
// audit record itself; it never repeats an external action. A bounded
// status view exposes pending gaps and a process-lifetime signal for the
// case where both the archive and the durable copy failed, without
// inventing a project or issue for unrouted facts.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	auditSpoolDirName = "auditspool"
	// auditGapLimit bounds the listed gaps; Pending still carries the true
	// count and Truncated reports the overflow.
	auditGapLimit = 20
	// auditGapReasonRunes bounds each stored/listed cause; the final gap
	// reason is bounded again after composing the prefix.
	auditGapReasonRunes = 240
	auditGapReasonMax   = 300
	// auditRecoveryInterval is the maintenance retry cadence; startup
	// recovery and explicit calls run sooner.
	auditRecoveryInterval = time.Minute
)

// preservedAudit is one durable pending audit record: the canonical event
// plus the bounded, redacted reason its archive write did not confirm.
type preservedAudit struct {
	Event       p.Event `json:"event"`
	PreservedAt string  `json:"preserved_at"`
	Cause       string  `json:"cause,omitempty"`
	RecoveredAt string  `json:"recovered_at,omitempty"`
}

func (s *Server) auditSpoolDir() string {
	return filepath.Join(s.root, auditSpoolDirName)
}

func (s *Server) auditSpoolPath(id string) string {
	return filepath.Join(s.auditSpoolDir(), hash("audit-spool", id)+".json")
}

func auditJoinCause(parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			kept = append(kept, part)
		}
	}
	return p.Diagnostic(strings.Join(kept, "；"))
}

// PreserveAudit persists one audit fact and tells the caller which of
// three outcomes happened: archived, preserved_pending (durably held for
// replay), or unpreserved. Local archive/spool writes ignore request
// cancellation so a canceled request can never silently drop its audit
// fact. The canonical fact is preserved before the archive attempt, so a
// process interruption between an archive failure and its fallback keep
// cannot lose it. It never performs an external action.
func (s *Server) PreserveAudit(_ context.Context, e p.Event) p.AuditWriteResult {
	res, _ := s.preserveAudit(e)
	return res
}

// preserveAudit is PreserveAudit with a permanent-refusal flag: validation
// errors and same-ID conflicts can never be resolved by replay, while a
// both-writes-failed gap is a runtime loss signal that must not turn into
// a business failure for an already accepted manual action.
func (s *Server) preserveAudit(e p.Event) (p.AuditWriteResult, bool) {
	prepared, err := s.prepareAudit(e)
	if err != nil {
		id := ""
		if e.ID != "" && validAuditID(e.ID) {
			id = e.ID
		}
		return p.AuditWriteResult{Outcome: p.AuditUnpreserved, EventID: id, Diagnostic: Safe(err)}, true
	}
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	// Write-ahead: keep the canonical event before touching the archive.
	// A short-lived placeholder cause is refreshed if the archive write
	// fails; a crash before that refresh still recovers the exact fact.
	created, spoolErr := s.preserveAuditPendingLocked(prepared, "归档写入尚未确认")
	spooled := spoolErr == nil
	if archiveErr := s.writeAudit(prepared); archiveErr == nil {
		if spooled {
			// The archive confirmed the exact fact (first write or dedupe);
			// any pending copy is now redundant. A failed removal leaves a
			// visible pending gap that recovery dedupes and clears.
			path := s.auditSpoolPath(prepared.ID)
			if created {
				_ = os.Remove(path)
			} else if data, ok := readFactFile(path); ok {
				var rec preservedAudit
				if json.Unmarshal(data, &rec) == nil && s.recordRecoveredAudit(path, rec) {
					_ = os.Remove(path)
				}
			}
		}
		return p.AuditWriteResult{Outcome: p.AuditArchived, EventID: prepared.ID}, false
	} else if errors.Is(archiveErr, errAuditConflict) {
		if created {
			// This call wrote the conflicting fact ahead; remove only that
			// new copy, never a previously preserved different fact.
			_ = os.Remove(s.auditSpoolPath(prepared.ID))
		}
		return p.AuditWriteResult{Outcome: p.AuditUnpreserved, EventID: prepared.ID, Diagnostic: Safe(archiveErr)}, true
	} else {
		cause := Safe(archiveErr)
		if spooled {
			_ = s.updatePendingCauseLocked(prepared.ID, cause)
			s.recordPendingAuditGap(s.auditSpoolPath(prepared.ID))
			return p.AuditWriteResult{Outcome: p.AuditPreservedPending, EventID: prepared.ID, Diagnostic: cause}, false
		}
		// Both the archive and the durable preservation failed. Nothing can
		// be recovered after a restart, so keep a bounded runtime signal in
		// the status and log-query gap views and return it to the caller.
		diag := auditJoinCause("归档写入未确认: "+cause, "保全失败: "+Safe(spoolErr))
		s.recordAuditUnpreservedLocked(prepared, diag)
		return p.AuditWriteResult{
			Outcome:    p.AuditUnpreserved,
			EventID:    prepared.ID,
			Diagnostic: diag,
		}, false
	}
}

// preserveAuditPendingLocked stores the canonical event under auditspool/,
// idempotent on the exact authored fact and refusing a same-ID conflict
// without overwriting the first preserved fact. It reports whether this
// call created the file (false for an existing exact copy).
func (s *Server) preserveAuditPendingLocked(e p.Event, cause string) (bool, error) {
	if err := os.MkdirAll(s.auditSpoolDir(), 0700); err != nil {
		return false, err
	}
	path := s.auditSpoolPath(e.ID)
	if b, err := os.ReadFile(path); err == nil {
		var old preservedAudit
		if err = json.Unmarshal(b, &old); err != nil {
			return false, errors.New("审计保全记录损坏")
		}
		if !sameAuditEvent(old.Event, e) {
			return false, errAuditConflict
		}
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, err
	}
	rec := preservedAudit{
		Event:       e,
		PreservedAt: s.now().UTC().Format(time.RFC3339Nano),
		Cause:       clipRunes(p.Diagnostic(cause), auditGapReasonRunes),
	}
	if err := s.atomicWrite(path, rec); err != nil {
		return false, err
	}
	return true, nil
}

// updatePendingCauseLocked refreshes the bounded cause of one pending
// record without rewriting the preserved event fact.
func (s *Server) updatePendingCauseLocked(id, cause string) error {
	path := s.auditSpoolPath(id)
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var rec preservedAudit
	if err := json.Unmarshal(b, &rec); err != nil {
		return errors.New("审计保全记录损坏")
	}
	return s.updatePreservedCauseLocked(path, rec, cause)
}

// recordAuditUnpreservedLocked advances the bounded runtime signal for a
// fact that neither the archive nor the spool could hold.
func (s *Server) recordAuditUnpreservedLocked(e p.Event, cause string) {
	s.auditUnpreserved++
	s.auditLastUnpreservedProject = e.Project
	s.auditLastUnpreservedIssue = e.Issue
	s.auditLastUnpreserved = p.AuditGap{
		Scope:   clipRunes(p.Diagnostic(logScope(e.Project, e.Issue)), 200),
		EventID: clipRunes(p.Diagnostic(e.ID), 160),
		At:      s.now().UTC().Format(time.RFC3339Nano),
		Reason:  clipRunes(p.Diagnostic(cause), auditGapReasonMax),
	}
}

// RecoverAuditPreservation replays every durably preserved audit fact
// into the authoritative archive and removes the spool copy only after
// the archive confirms it (first write or existing-fact dedupe). An
// unresolved conflict or still-unavailable archive keeps the preserved
// fact and updates its bounded cause; nothing external is ever repeated.
func (s *Server) RecoverAuditPreservation(ctx context.Context) p.AuditPreservationStatus {
	if ctx == nil {
		ctx = context.Background()
	}
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	ents, err := os.ReadDir(s.auditSpoolDir())
	if err != nil {
		if os.IsNotExist(err) {
			return s.withUnpreservedSignalLocked(p.AuditPreservationStatus{Complete: true})
		}
		return s.withUnpreservedSignalLocked(p.AuditPreservationStatus{
			Complete:   false,
			Diagnostic: p.Diagnostic("审计保全目录不可读: " + Safe(err)),
		})
	}
	for _, ent := range ents {
		if ctx.Err() != nil {
			break
		}
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		path := filepath.Join(s.auditSpoolDir(), ent.Name())
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var rec preservedAudit
		if err := json.Unmarshal(b, &rec); err != nil || rec.Event.ID == "" {
			continue
		}
		prepared, err := s.prepareAudit(rec.Event)
		if err != nil {
			_ = s.updatePreservedCauseLocked(path, rec, Safe(err))
			continue
		}
		if err := s.writeAudit(prepared); err != nil {
			_ = s.updatePreservedCauseLocked(path, rec, Safe(err))
			continue
		}
		// A crash between the archive commit and the index update leaves
		// the online/auditlog original on disk but absent from the
		// projection. Repair that idempotently before dropping the only
		// pending marker that proves recovery still needs the fact.
		s.repairRecoveredAuditIndex(prepared)
		if !s.recordRecoveredAudit(path, rec) {
			continue // the pending copy also keeps the supplement fact retryable
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			_ = s.updatePreservedCauseLocked(path, rec, Safe(err))
		}
	}
	return s.auditPreservationStatusLocked()
}

// repairRecoveredAuditIndex ensures a recovered online/auditlog original
// is present in the log projection before its spool marker is removed.
// It is idempotent and never touches an archived original.
func (s *Server) repairRecoveredAuditIndex(e p.Event) {
	if e.Project != "" && e.Issue != "" {
		path := filepath.Join(s.logdir(e.Project, e.Issue), e.ID+".json")
		if _, err := os.Stat(path); err != nil {
			return
		}
		s.archive.Lock()
		defer s.archive.Unlock()
		if dedup, err := s.lookupArchived(s.iaDir(e.Project, e.Issue), e.ID, e); err != nil || dedup {
			return
		}
		s.indexOnlineEvent(e, "online", filepath.Base(path))
		return
	}
	path := filepath.Join(s.auditLogDir(), e.ID+".json")
	if _, err := os.Stat(path); err != nil {
		return
	}
	s.indexOnlineEvent(e, "auditlog", filepath.Base(path))
}

// updatePreservedCauseLocked refreshes the bounded cause of one pending
// record when recovery still cannot archive it, so the public gap keeps
// the current reason without ever rewriting the preserved event fact.
func (s *Server) updatePreservedCauseLocked(path string, rec preservedAudit, cause string) error {
	cause = clipRunes(p.Diagnostic(cause), auditGapReasonRunes)
	if cause == "" || cause == rec.Cause {
		return nil
	}
	rec.Cause = cause
	return s.atomicWrite(path, rec)
}

// AuditPreservationStatus returns the bounded public gap view of audit
// facts still held for supplement, plus the bounded process-lifetime
// signal for facts whose archive and preservation writes both failed.
func (s *Server) AuditPreservationStatus(ctx context.Context) p.AuditPreservationStatus {
	_ = ctx
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	return s.auditPreservationStatusLocked()
}

func (s *Server) withUnpreservedSignalLocked(st p.AuditPreservationStatus) p.AuditPreservationStatus {
	if s.auditUnpreserved > 0 {
		st.Unpreserved = s.auditUnpreserved
		last := s.auditLastUnpreserved
		st.LastUnpreserved = &last
	}
	st.Complete = st.Pending == 0 && st.Diagnostic == "" && st.Unpreserved == 0
	return st
}

func (s *Server) auditPreservationStatusLocked() p.AuditPreservationStatus {
	st := p.AuditPreservationStatus{}
	ents, err := os.ReadDir(s.auditSpoolDir())
	if os.IsNotExist(err) {
		return s.withUnpreservedSignalLocked(st)
	}
	if err != nil {
		st.Diagnostic = p.Diagnostic("审计保全目录不可读: " + Safe(err))
		return s.withUnpreservedSignalLocked(st)
	}
	for _, ent := range ents {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		st.Pending++
		if len(st.Gaps) >= auditGapLimit {
			st.Truncated = true
			continue
		}
		path := filepath.Join(s.auditSpoolDir(), ent.Name())
		b, err := os.ReadFile(path)
		if err != nil {
			st.Gaps = append(st.Gaps, p.AuditGap{
				Scope:  "*",
				Reason: clipRunes(p.Diagnostic("审计保全记录不可读: "+Safe(err)), auditGapReasonMax),
			})
			continue
		}
		var rec preservedAudit
		if err := json.Unmarshal(b, &rec); err != nil || rec.Event.ID == "" {
			st.Gaps = append(st.Gaps, p.AuditGap{Scope: "*", Reason: "审计保全记录损坏"})
			continue
		}
		reason := "审计已保全待补"
		if c := clipRunes(p.Diagnostic(rec.Cause), auditGapReasonRunes); c != "" {
			reason = "审计已保全待补: " + c
		}
		st.Gaps = append(st.Gaps, p.AuditGap{
			Scope:       clipRunes(p.Diagnostic(logScope(rec.Event.Project, rec.Event.Issue)), 200),
			EventID:     clipRunes(p.Diagnostic(rec.Event.ID), 160),
			PreservedAt: clipRunes(p.Diagnostic(rec.PreservedAt), 64),
			Reason:      clipRunes(p.Diagnostic(reason), auditGapReasonMax),
		})
	}
	return s.withUnpreservedSignalLocked(st)
}

// auditGapMatchesQuery reports whether one pending/unpreserved audit gap
// can belong to the query's scope. Unrouted facts never claim a project or
// issue; a scoped query never reports a gap from another scope.
func auditGapMatchesQuery(project, issue, qProject, qIssue string) bool {
	if qProject == "" && qIssue == "" {
		return true
	}
	if project == "" && issue == "" {
		return false
	}
	if qProject != "" && project != qProject {
		return false
	}
	if qIssue != "" && issue != qIssue {
		return false
	}
	return true
}

// auditGapLogGaps projects the bounded audit preservation gaps that can
// affect one log query. It mirrors the status gap view: redacted reasons,
// unknown attribution kept "*", unrelated scopes omitted, and the list
// bounded with an explicit overflow marker.
func (s *Server) auditGapLogGaps(project, issue string) []logGap {
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	var gaps []logGap
	if s.auditUnpreserved > 0 &&
		auditGapMatchesQuery(s.auditLastUnpreservedProject, s.auditLastUnpreservedIssue, project, issue) {
		gaps = append(gaps, logGap{
			Scope:  s.auditLastUnpreserved.Scope,
			Reason: clipRunes(p.Diagnostic("审计未保全: "+s.auditLastUnpreserved.Reason), auditGapReasonMax),
		})
	}
	ents, err := os.ReadDir(s.auditSpoolDir())
	if err != nil {
		if !os.IsNotExist(err) {
			gaps = append(gaps, logGap{
				Scope:  "*",
				Reason: clipRunes(p.Diagnostic("审计保全目录不可读: "+Safe(err)), auditGapReasonMax),
			})
		}
		return gaps
	}
	overflow := false
	addGap := func(g logGap) {
		if len(gaps) >= auditGapLimit {
			overflow = true
			return
		}
		gaps = append(gaps, g)
	}
	for _, ent := range ents {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		path := filepath.Join(s.auditSpoolDir(), ent.Name())
		b, err := os.ReadFile(path)
		if err != nil {
			addGap(logGap{Scope: "*", Reason: clipRunes(p.Diagnostic("审计保全记录不可读: "+Safe(err)), auditGapReasonMax)})
			continue
		}
		var rec preservedAudit
		if err := json.Unmarshal(b, &rec); err != nil || rec.Event.ID == "" {
			// A damaged record has no trustworthy attribution; keep its
			// unknown scope visible on every query instead of guessing.
			addGap(logGap{Scope: "*", Reason: "审计保全记录损坏"})
			continue
		}
		if !auditGapMatchesQuery(rec.Event.Project, rec.Event.Issue, project, issue) {
			continue
		}
		reason := "审计已保全待补"
		if c := clipRunes(p.Diagnostic(rec.Cause), auditGapReasonRunes); c != "" {
			reason = "审计已保全待补: " + c
		}
		addGap(logGap{
			Scope:  clipRunes(p.Diagnostic(logScope(rec.Event.Project, rec.Event.Issue)), 200),
			Reason: clipRunes(p.Diagnostic(reason), auditGapReasonMax),
		})
	}
	if overflow {
		gaps = append(gaps, logGap{Scope: "*", Reason: "审计保全缺口超过展示上限"})
	}
	return gaps
}

// MaintainAuditPreservation runs one recovery round at startup and then
// retries on a bounded interval until ctx ends. It only replays audit
// records and never repeats any external operation.
func (s *Server) MaintainAuditPreservation(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.RecoverAuditPreservation(ctx)
	t := time.NewTicker(auditRecoveryInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.RecoverAuditPreservation(ctx)
		}
	}
}
