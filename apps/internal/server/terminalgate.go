package server

// Shared two-phase terminal verification for the #768 archive and cleanup
// entry points: the periodic sweep (archiveIssue), the manual artifact
// cleanup (ExecuteArtifactCleanup) and the legacy end import
// (importLegacyEnds) must all coordinate on the same issue authority, so a
// slow or failing remote check can never let one entry point clear, stamp
// or reclaim against a newer local fact.
//
// The contract is two validated passes around one bounded host read:
//
//	phase one   — under the issue's keyed authority (tryLockIssue, the same
//	              continuous authority #767 gives claim admission), the end
//	              mark's cycle, the latest decision and the lease are
//	              validated against the durable state;
//	host read   — one bounded hosts.Get with NO issue or project lock held,
//	              so a slow remote never stalls claims, merges or other
//	              projects;
//	phase two   — the same issue authority is taken again and the cycle,
//	              decision and lease are re-validated against the latest
//	              durable state REGARDLESS of what the host answered. A
//	              stale closed result and a stale open result are treated
//	              alike: only the current local facts decide, so a reopen,
//	              re-claim or new cycle that landed while the host answered
//	              always wins.
//
// Every mutation the gate itself performs — withdrawing a mark on a
// genuinely non-terminal decision, withdrawing it on a confirmed external
// reopen, stamping a first trusted time for a legacy record — happens
// while the phase-two issue authority is held and after that same pass
// re-validated the exact cycle, decision and lease. Nothing is mutated on
// a busy, failed or stale result: every failure verdict retains all data
// and the caller retries on a later round. Host and decision read
// failures keep the mark exactly as they are, with the redacted cause in
// the returned verdict for one bounded diagnostic line (Safe).
//
// The gate coordinates the terminal state only. Artifact reference
// protection stays with the callers' existing reflock and
// collectArtifactRefState checks under the archive lock, so references
// that arrive during the host read still block any reclaim exactly as
// they do today. No persistence is added, no entry point changes in this
// file: the three entry points adopt the gate in their own changes.

import (
	"context"
	"time"
)

// Verdicts. Everything except terminalConfirmed means "do nothing, keep
// all data": the caller skips the issue this round or reports the cause.
const (
	// terminalConfirmed: both passes validated the exact cycle, the
	// terminal decision and no lease, and the host confirmed closed.
	terminalConfirmed = "confirmed"
	// terminalReopened: the host reports the issue open and phase two
	// still held a closed cycle — the mark is withdrawn under the held
	// authority and every record is kept.
	terminalReopened = "reopened"
	// terminalBusy: the issue authority was held elsewhere; nothing read
	// and nothing changed.
	terminalBusy = "busy"
	// terminalNotHosted: the project is not hosted by this server.
	terminalNotHosted = "not_hosted"
	// terminalMarkMissing: the caller's bound cycle no longer has a mark —
	// the issue reactivated or the mark was withdrawn; nothing matches.
	terminalMarkMissing = "mark_missing"
	// terminalMarkChanged: the durable mark's cycle differs from the
	// caller's (a re-delivery opened a new cycle, or an unbound legacy
	// caller found a mark that appeared meanwhile).
	terminalMarkChanged = "mark_changed"
	// terminalLegacyMark: a bound caller met a zero-timed legacy mark;
	// the caller stamps it under its own re-validated authority.
	terminalLegacyMark = "legacy_mark"
	// terminalNotTerminal: the latest decision reads active — the mark is
	// withdrawn under the held authority and every record is kept.
	terminalNotTerminal = "not_terminal"
	// terminalActiveLease: any lease record — live or expired-but-retained
	// — still names this issue; it is active again whatever the mark says.
	terminalActiveLease = "issue_active"
	// terminalDecisionError: the decision could not be read; the mark and
	// every record are kept for the next round.
	terminalDecisionError = "decision_error"
	// terminalHostError: the bounded host read failed; nothing is
	// reclaimed and the mark is kept.
	terminalHostError = "host_error"
	// terminalCancelled: the caller's context ended the check.
	terminalCancelled = "cancelled"
)

// terminalGateOpts tune the shared check for the three entry points.
type terminalGateOpts struct {
	// Hold keeps the phase-two issue authority for the caller's own
	// reclaim work: on terminalConfirmed the result carries Unlock and the
	// caller MUST call it exactly once. Any other verdict never holds.
	Hold bool
	// Stamp lets an unbound legacy caller (m.EndedAt zero) stamp the
	// first trusted time under the phase-two authority after both passes
	// and the host confirmed the closure. A bound caller ignores it.
	Stamp bool
}

// terminalGateResult is the one shared outcome. Mark and Decision carry
// exactly what the last validated pass read; Err is the redacted-ready
// cause for the error verdicts (log it through Safe).
type terminalGateResult struct {
	Verdict    string
	Err        error
	Unlock     func() // non-nil only on terminalConfirmed with Hold
	Mark       endMark
	Decision   decision
	HostClosed bool
}

// confirmIssueTerminal runs the shared two-phase terminal check for one
// issue. m is the caller's observed end cycle; a zero EndedAt runs the
// check unbound (legacy import: any mark that appeared or any timed
// cycle it meets is reported as mark_changed, and Stamp may stamp the
// first trusted time). See the file comment for the full contract.
func (s *Server) confirmIssueTerminal(ctx context.Context, project, issue string, m endMark, opts terminalGateOpts) terminalGateResult {
	if _, hosted := s.projects[project]; !hosted {
		return terminalGateResult{Verdict: terminalNotHosted}
	}
	if err := ctx.Err(); err != nil {
		return terminalGateResult{Verdict: terminalCancelled, Err: err}
	}
	// Phase one: validate the cycle, decision and lease the caller based
	// its round on. A busy or stale result ends the round here — nothing
	// was read from the host and nothing will be touched.
	first := s.issueTerminalPass(ctx, project, issue, m, false)
	if first.Verdict != terminalConfirmed {
		return first
	}
	// One bounded host read with no issue or project lock held: a slow or
	// hung remote delays only this round, never a claim, a merge or
	// another project's work.
	hctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	fresh, herr := s.hosts[project].Get(hctx, issue)
	cancel()
	if herr != nil {
		return terminalGateResult{Verdict: terminalHostError, Err: herr, Mark: first.Mark, Decision: first.Decision}
	}
	// Phase two: the host read may have taken arbitrarily long, so the
	// latest durable authority is validated again — the exact cycle, the
	// current decision and the current lease — regardless of whether the
	// host answered closed or open. A stale closed result cannot act on a
	// reopened or re-claimed issue, and a stale open result cannot act on
	// a mark or decision that has since moved on.
	second := s.issueTerminalPass(ctx, project, issue, m, opts.Hold)
	if second.Verdict != terminalConfirmed {
		return second
	}
	if !fresh.Closed {
		// Externally reopened, confirmed against the still-held authority:
		// withdraw the mark, keep every record, and never hold the lock
		// past a verdict the caller must not act on.
		s.clearIssueEnd(project, issue)
		if second.Unlock != nil {
			second.Unlock()
		}
		return terminalGateResult{Verdict: terminalReopened, Mark: second.Mark, Decision: second.Decision}
	}
	if opts.Stamp && second.Mark.EndedAt.IsZero() {
		// The legacy record's first trusted confirmation: stamped under
		// the same held authority that re-validated decision and lease —
		// never after releasing it.
		now := s.now().UTC()
		s.markIssueEnd(project, issue, now)
		second.Mark = endMark{Project: project, Issue: issue, EndedAt: now}
	}
	second.HostClosed = true
	return second
}

// issueTerminalPass takes the issue's keyed authority nonblockingly and
// re-validates the latest durable state: the end mark's cycle, the
// current decision and the current lease. On terminalConfirmed with Hold
// the result's Unlock releases the authority; every other verdict
// releases it before returning and mutates only what its verdict names.
func (s *Server) issueTerminalPass(ctx context.Context, project, issue string, m endMark, hold bool) terminalGateResult {
	unlock, ok := s.tryLockIssue(ctx, project, issue)
	if !ok {
		// Busy (or a cancelled context, which tryLockIssue reports the
		// same way): skip the round; the next one re-reads.
		return terminalGateResult{Verdict: terminalBusy, Err: ctx.Err()}
	}
	release := func() { unlock() }
	fail := func(v string, err error) terminalGateResult {
		release()
		return terminalGateResult{Verdict: v, Err: err}
	}
	if err := ctx.Err(); err != nil {
		return fail(terminalCancelled, err)
	}
	// Any lease record — live or expired-but-retained — means the issue
	// is active again, whatever the mark says. The latest durable
	// authority decides here, so a claim that completed and released
	// during the host read no longer blocks, and a claim that arrived is
	// never overwritten by a stale closed result.
	s.leases.Lock()
	for _, l := range s.active {
		if l.matchesIssue(project, issue) {
			s.leases.Unlock()
			return fail(terminalActiveLease, nil)
		}
	}
	s.leases.Unlock()
	cur, haveMark := s.readIssueEnd(project, issue)
	if m.EndedAt.IsZero() {
		// Unbound check: a timed mark that appeared meanwhile means the
		// cycle moved — the caller has nothing left to stamp.
		if haveMark && !cur.EndedAt.IsZero() {
			return fail(terminalMarkChanged, nil)
		}
	} else {
		if !haveMark {
			return fail(terminalMarkMissing, nil)
		}
		if cur.EndedAt.IsZero() {
			return fail(terminalLegacyMark, nil)
		}
		if !cur.EndedAt.Equal(m.EndedAt) {
			return fail(terminalMarkChanged, nil)
		}
	}
	// The decision is the authority on terminal state. A read failure
	// keeps the mark for the next round; a record that really reads as
	// active, pending, waiting, holding or partially delivered withdraws
	// it under this same held authority.
	d, err := readDecision(ctx, s.projects[project], issue)
	if err != nil {
		return fail(terminalDecisionError, err)
	}
	if !terminalDecision(d) {
		if haveMark {
			s.clearIssueEnd(project, issue)
		}
		return fail(terminalNotTerminal, nil)
	}
	res := terminalGateResult{Verdict: terminalConfirmed, Mark: cur, Decision: d}
	if hold {
		res.Unlock = release
	} else {
		release()
	}
	return res
}
