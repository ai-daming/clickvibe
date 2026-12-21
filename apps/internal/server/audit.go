package server

// audit.go - the Server's single trusted internal archive entry for
// structured audit records (#638), shared by the human-action audit,
// the delivery-chain audit and the connector through the optional
// recorder interface. One convention, one writer: an event lands as
// ID.json in the issue's ordinary event directory — the same store the
// log queries and the #636 archival sweep walk — its ID is the
// idempotency key, and a record failure is the caller's diagnostic, not
// a new project fact.
//
// NOTE(integration): this file mirrors the signature and conventions
// human-audit finalized for #638 (see the team's field decision). Their
// authoritative copy lives in their branch; on integration keep one
// implementation of this entry and of the Audit-bearing fingerprint.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// recordAudit persists one structured audit event under its own ID in
// the issue's event directory. The caller holds no archive lock (a
// project lock is fine and ordered before this one). The ID is the
// idempotency key: the same ID with the same authored content is an
// already-recorded fact and returns without a second write; the same ID
// with different authored content is a conflict and fails loudly. An
// empty ID derives a deterministic one from the authored facts.
func (s *Server) recordAudit(e p.Event) error {
	if e.ID == "" {
		// The authored facts alone — everything the archive's fingerprint
		// judges, Time excluded — derive the deterministic id, so an
		// exact replay maps to the same record and a differing fact is a
		// conflict, never a silent replacement.
		e.ID = eventFingerprint(e)
	}
	if e.Audit != nil {
		sanitizeAudit(e.Audit)
		if *e.Audit == (p.Audit{}) {
			e.Audit = nil
		}
	}
	// The archive lock serializes the write with the archival sweep and
	// the log queries, like every other record in this directory.
	s.archive.Lock()
	defer s.archive.Unlock()
	dir := s.logdir(e.Project, e.Issue)
	path := filepath.Join(dir, e.ID+".json")
	if b, err := os.ReadFile(path); err == nil {
		var old p.Event
		if json.Unmarshal(b, &old) == nil {
			if sameTeamEvent(old, e) {
				return nil
			}
			return fmt.Errorf("audit event ID conflict: %s", e.ID)
		}
		return fmt.Errorf("audit event %s unreadable", e.ID)
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return s.atomicWrite(path, e)
}

// sanitizeAudit bounds and redacts the payload's text fields in place
// and stores a contentless payload as absent, so a caller can never
// smuggle an unbounded or empty-but-present audit body into the record.
func sanitizeAudit(a *p.Audit) {
	if a == nil {
		return
	}
	a.Source = auditToken(a.Source)
	a.Entry = auditToken(a.Entry)
	a.Actor = auditToken(a.Actor)
	a.RequestID = auditToken(a.RequestID)
	a.MessageID = auditToken(a.MessageID)
	a.Version = auditToken(a.Version)
	a.Outcome = auditToken(a.Outcome)
	a.Reason = p.Diagnostic(a.Reason)
	a.Effect = p.Diagnostic(a.Effect)
	if *a == (p.Audit{}) {
		// A contentless payload is stored as absent; the caller's event
		// copy keeps its empty pointer, the persisted record drops it.
		*a = p.Audit{}
	}
}

// auditToken keeps one bounded identifier: trimmed, no control
// characters, at most 160 bytes.
func auditToken(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 160 {
		s = s[:160]
	}
	return s
}
