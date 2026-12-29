package server

// Bounded single-line diagnostics for the cross-platform verification
// protocol (#828). The failure classes an operator later has to tell apart
// each leave their own trail: a lease the Runner never returned (it went
// silent mid-execution or its receipt never arrived), a bounded wait that
// ended without any accepted result (no Runner ever matched, or a match
// without a result), a receipt that answered a dead or superseded attempt,
// and an accepted non-passing result. Every field written here is
// protocol-validated bounded single-line text, so a managed path filling
// the line never displaces the trailing cause.

import (
	"log/slog"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// verifyStep advances one record's wait state, persists the change and
// emits its diagnostic. The caller holds the table lock; the transitions
// are one-shot per record, so the log cannot fire in a loop.
func (s *Server) verifyStep(rec *verifyRecord) error {
	before := verifySnapshot(rec)
	from := rec.State
	if !verifyNormalize(rec, s.now()) {
		return nil
	}
	if err := s.verifySave(rec); err != nil {
		// A normalization that failed to persist leaves the record exactly
		// as the disk holds it; the next read or retry re-derives the same
		// transition from the restored state.
		*rec = before
		return err
	}
	args := []any{"project", rec.Request.Binding.Project, "issue", rec.Request.Binding.Issue,
		"request", rec.Request.RequestID, "attempt", rec.Attempt}
	switch {
	case rec.State == p.PlatformVerifyUntested:
		slog.Warn("platform verify wait ended without a result", append(args, "reason", rec.Reason)...)
	case from == p.PlatformVerifyClaimed:
		slog.Warn("platform verify lease expired unreturned", args...)
	}
	return nil
}

// verifyReopenNote records why an untested conclusion was reopened for a
// fresh bounded attempt, preserving the prior absence cause in the audit
// trail with the bounded, already-redacted fields the protocol allows.
func verifyReopenNote(rec *verifyRecord, cause string) {
	args := []any{"project", rec.Request.Binding.Project, "issue", rec.Request.Binding.Issue,
		"request", rec.Request.RequestID, "prior_attempt", rec.Attempt}
	if cause != "" {
		args = append(args, "prior_cause", cause)
	}
	slog.Info("platform verify untested conclusion reopened for a fresh attempt", args...)
}

// verifyUnknownNote records that an identical status requery declined to
// reopen a claimed attempt whose result never arrived: the outcome is
// unknown — the command may have started — so the record, its binding and
// its conclusion stay exactly as they are.
func verifyUnknownNote(rec *verifyRecord) {
	slog.Info("platform verify unknown claimed run not reopened on requery",
		"project", rec.Request.Binding.Project, "issue", rec.Request.Binding.Issue,
		"request", rec.Request.RequestID, "attempt", rec.Attempt, "reason", rec.Reason)
}

// verifyNote writes one receipt decision's diagnostic. cause is already a
// bounded single line (an acknowledgement reason or a validated receipt
// cause); the receipt's own names carry what it claimed to answer.
func verifyNote(event string, r p.PlatformVerifyReceipt, cause string) {
	args := []any{"project", r.Binding.Project, "issue", r.Binding.Issue,
		"request", r.RequestID, "attempt", r.Attempt}
	if cause != "" {
		args = append(args, "cause", cause)
	}
	slog.Warn(event, args...)
}
