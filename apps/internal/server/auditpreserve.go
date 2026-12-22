package server

// Shared durable audit preservation and recovery (#706, first wave).
//
// One audit fact is first written to the authoritative archive (the
// issue's event directory or the unrouted auditlog) with the existing
// attribution, redaction, archive and idempotency semantics. When that
// write does not confirm for a non-conflict reason, the canonical event
// (same ID, time and redacted payload) is durably kept under auditspool/
// so a later restart or recovery replays exactly that fact once the
// archive is writable again. Replaying only ever writes the audit record
// itself; it never repeats an external action. A bounded status view
// exposes pending gaps without inventing a project or issue for unrouted
// facts.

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
// fact. It never performs an external action.
func (s *Server) PreserveAudit(_ context.Context, e p.Event) p.AuditWriteResult {
	prepared, err := s.prepareAudit(e)
	if err != nil {
		id := ""
		if e.ID != "" && validAuditID(e.ID) {
			id = e.ID
		}
		return p.AuditWriteResult{Outcome: p.AuditUnpreserved, EventID: id, Diagnostic: Safe(err)}
	}
	if err := s.writeAudit(prepared); err == nil {
		return p.AuditWriteResult{Outcome: p.AuditArchived, EventID: prepared.ID}
	} else if errors.Is(err, errAuditConflict) {
		return p.AuditWriteResult{Outcome: p.AuditUnpreserved, EventID: prepared.ID, Diagnostic: Safe(err)}
	} else {
		cause := Safe(err)
		if perr := s.preserveAuditPending(prepared, cause); perr != nil {
			return p.AuditWriteResult{
				Outcome:    p.AuditUnpreserved,
				EventID:    prepared.ID,
				Diagnostic: auditJoinCause("归档写入未确认: "+cause, "保全失败: "+Safe(perr)),
			}
		}
		return p.AuditWriteResult{Outcome: p.AuditPreservedPending, EventID: prepared.ID, Diagnostic: cause}
	}
}

// preserveAuditPending stores the canonical event under auditspool/,
// idempotent on the exact authored fact and refusing a same-ID conflict
// without overwriting the first preserved fact.
func (s *Server) preserveAuditPending(e p.Event, cause string) error {
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	if err := os.MkdirAll(s.auditSpoolDir(), 0700); err != nil {
		return err
	}
	path := s.auditSpoolPath(e.ID)
	if b, err := os.ReadFile(path); err == nil {
		var old preservedAudit
		if err = json.Unmarshal(b, &old); err != nil {
			return errors.New("审计保全记录损坏")
		}
		if !sameAuditEvent(old.Event, e) {
			return errAuditConflict
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	rec := preservedAudit{
		Event:       e,
		PreservedAt: s.now().UTC().Format(time.RFC3339Nano),
		Cause:       clipRunes(p.Diagnostic(cause), auditGapReasonRunes),
	}
	return s.atomicWrite(path, rec)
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
			return p.AuditPreservationStatus{Complete: true}
		}
		return p.AuditPreservationStatus{
			Complete:   false,
			Diagnostic: p.Diagnostic("审计保全目录不可读: " + Safe(err)),
		}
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
			s.updatePreservedCauseLocked(path, rec, Safe(err))
			continue
		}
		if err := s.writeAudit(prepared); err != nil {
			s.updatePreservedCauseLocked(path, rec, Safe(err))
			continue
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			s.updatePreservedCauseLocked(path, rec, Safe(err))
		}
	}
	return s.auditPreservationStatusLocked()
}

// updatePreservedCauseLocked refreshes the bounded cause of one pending
// record when recovery still cannot archive it, so the public gap keeps
// the current reason without ever rewriting the preserved event fact.
func (s *Server) updatePreservedCauseLocked(path string, rec preservedAudit, cause string) {
	cause = clipRunes(p.Diagnostic(cause), auditGapReasonRunes)
	if cause == "" || cause == rec.Cause {
		return
	}
	rec.Cause = cause
	_ = s.atomicWrite(path, rec)
}

// AuditPreservationStatus returns the bounded public gap view of audit
// facts still held for supplement.
func (s *Server) AuditPreservationStatus(ctx context.Context) p.AuditPreservationStatus {
	_ = ctx
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	return s.auditPreservationStatusLocked()
}

func (s *Server) auditPreservationStatusLocked() p.AuditPreservationStatus {
	st := p.AuditPreservationStatus{}
	ents, err := os.ReadDir(s.auditSpoolDir())
	if os.IsNotExist(err) {
		st.Complete = true
		return st
	}
	if err != nil {
		st.Diagnostic = p.Diagnostic("审计保全目录不可读: " + Safe(err))
		return st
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
	st.Complete = st.Pending == 0 && st.Diagnostic == ""
	return st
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
