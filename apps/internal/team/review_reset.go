package team

// The team side of the design reset: the Lead's operational record that
// opens a systematic rework or states its progress, the boundary checks that
// keep the settlement of a reset in formal reviewers' hands, and the prompt
// views that carry the open resets and the expired settlements — with their
// original tracker IDs — to whoever leads or reviews next. The record
// contract, the settlement replay and the stale-reset query live in the
// protocol package, so the Team and the Server enforce exactly the same
// rules; nothing here duplicates them.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// validateResetHandoff checks the Lead's cv_reset handoff at the tool
// boundary, before any record exists, so the Lead gets the diagnosis and can
// restate it in the same session: every finding is a reset finding — a new
// one without an id, or an existing reset finding restated by its id — and
// a design-reset record never settles the reset; only a formal review lifts
// it. The record binds the current candidate, baseline and issue version,
// which only the program can state.
func (t *team) validateResetHandoff(op *operation) error {
	t.mu.Lock()
	rounds := append([]protocol.Review(nil), t.rounds...)
	t.mu.Unlock()
	tracked := findingState(rounds)
	seen := map[string]bool{}
	for i := range op.Findings {
		f := op.Findings[i]
		if err := f.Validate(); err != nil {
			return fmt.Errorf("finding %d: %v", i+1, err)
		}
		if f.Severity != protocol.SeverityReset {
			return fmt.Errorf("a design reset records the reset finding only; finding %d is a %s", i+1, f.Severity)
		}
		if f.ID != "" {
			if seen[f.ID] {
				return fmt.Errorf("finding %q is stated more than once; state each tracked finding once", f.ID)
			}
			seen[f.ID] = true
			prev, ok := tracked[f.ID]
			if !ok {
				return fmt.Errorf("unknown finding %q: restate a reset finding the history holds, or omit the id for a new one", f.ID)
			}
			if prev.Severity != protocol.SeverityReset {
				return fmt.Errorf("finding %q stays %s: a design reset records the reset finding only", f.ID, prev.Severity)
			}
		}
		if f.Status == protocol.StatusResolved || f.Status == protocol.StatusOverturned {
			return errors.New("a design reset record never settles the reset; only a formal review of the complete candidate — or a formally delegated specialist recheck — lifts it")
		}
	}
	return nil
}

// buildResetRecord assembles the Lead's design-reset record: the trigger
// reason, affected scope and progress in the message, the reset findings it
// opens or maintains, and the facts only the program can bind — the round,
// the built-in lead member and the exact candidate, baseline and issue
// version the record is opened on. New findings get their program-assigned
// tracker IDs; the record states no verdict, so it can never settle the
// reset it organizes around.
func (t *team) buildResetRecord(op operation) (protocol.Review, error) {
	t.mu.Lock()
	rounds := append([]protocol.Review(nil), t.rounds...)
	head, base, digest := t.base, t.job.Base, t.job.Digest
	t.mu.Unlock()
	if head == "" || base == "" {
		return protocol.Review{}, errors.New("a design reset binds the current candidate and baseline; none is recorded yet")
	}
	rec := protocol.Review{
		Decision: protocol.DecisionReset, Message: op.Summary,
		Head: head, Base: base, Digest: digest,
		Round:  len(rounds) + 1,
		Member: "lead",
	}
	tracked := findingState(rounds)
	for i := range op.Findings {
		f := op.Findings[i]
		if f.ID == "" {
			f.ID = protocol.NextFindingID(append(rounds, rec))
		} else if _, ok := tracked[f.ID]; !ok {
			return protocol.Review{}, fmt.Errorf("unknown finding %q", f.ID)
		}
		if f.Status == "" {
			f.Status = protocol.StatusOpen
		}
		rec.Findings = append(rec.Findings, f)
	}
	return rec, rec.Validate()
}

// acceptResetRecord is the acceptance boundary for the Lead's design-reset
// record: the build, Server-confirmed persistence and history update run
// inside the cv_reset tool call, before the Lead is told the handoff was
// accepted. Success means the exact record is durable on the Server (or its
// authoritative history already holds it); a failed or unconfirmed write is
// exposed to the Lead as a visible gap and leaves nothing accepted that the
// next claim would have to recover from local memory. Post-record rotation
// and reporting remain in recordReset once the model turn returns.
func (t *team) acceptResetRecord(ctx context.Context, op *operation) error {
	t.recMu.Lock()
	defer t.recMu.Unlock()
	if gap := t.reconcilePendingLocked(ctx); gap {
		op.recordGap = errors.New("an earlier conclusion of this claim could not be recorded; a design reset must not skip an unwritten round")
		return op.recordGap
	}
	rec, err := t.buildResetRecord(*op)
	if err != nil {
		return fmt.Errorf("design reset: %v", err)
	}
	recovered, perr := t.persistRoundConfirmed(ctx, rec)
	if perr != nil {
		t.markReviewGap(rec, perr)
		t.noteReviewRecordFailure("lead", "reset", "", "", rec, perr)
		op.recordErr = perr
		return perr
	}
	t.trackRound(rec)
	if recovered {
		t.noteRecoveredRecord(ctx, rec)
	}
	cp := rec
	op.recorded = &cp
	return nil
}

// recordReset finishes the Lead's design-reset tool handoff after the model
// turn returns. The record itself was already confirmed at the tool
// boundary; this performs the Lead notification, context rotation and
// decision log, and never re-writes an unconfirmed record.
func (t *team) recordReset(ctx context.Context, out operation) error {
	switch {
	case out.recordGap != nil:
		return t.failf(ctx, "lead", "%v", out.recordGap)
	case out.recordErr != nil:
		return nil
	case out.recorded == nil:
		return t.failf(ctx, "lead", "design reset: the handoff was not recorded")
	}
	rec := *out.recorded
	t.note("lead", fmt.Sprintf("Design reset recorded (round %d): %s. It blocks every delivery until a formal review — the complete candidate's delivery review or a formally delegated specialist recheck — settles it. Organize the rework and request review when the reworked candidate is ready.", rec.Round, protocol.FormatFindings(rec.Findings)))
	// Design-reset rotation: every member's next session starts clean — the
	// Lead reorganizes from facts, and a worker or reviewer still active in
	// a longer session also continues from the persisted facts instead of
	// stale chat memory. The prompt is rebuilt from what is recorded — the
	// latest issue, the applicable spec, the unresolved findings, the reset
	// status and the adopted result versions — never from memory, while
	// identity and task continue unchanged. The generation bump drops any
	// still-finishing call's stale output instead of writing it back.
	t.mu.Lock()
	rotated := make([]*member, 0, len(t.members))
	for _, m := range t.members {
		m.hist = []string{designResetSessionNote}
		m.histGen++
		if m.role == "worker" || m.role == "lead" {
			m.invalidateNativeSession()
		}
		rotated = append(rotated, m)
	}
	t.mu.Unlock()
	for _, m := range rotated {
		_ = t.logf(ctx, m.id, m.role, "context_rotation", "", "design reset")
	}
	return t.logf(ctx, "lead", "lead", "decision", "", "reset: "+out.Summary)
}

// resetStatus renders the design-reset standing for the Lead's prompt: the
// open reset findings — each blocks every delivery until a formal review
// settles it — and, bound to the current candidate, the settled resets whose
// settlement no longer applies, with their original tracker IDs. The review
// history carries the full rounds; this view names what the Lead organizes
// around. The record tool is named only when this Lead owns cv_reset, so a
// narrowed allowlist is never told to record one.
func (t *team) resetStatus(cand string, canRecord bool) string {
	rounds := t.roundsSnapshot()
	formal := protocol.ReplayFindings(protocol.Gating(rounds))
	ids := make([]string, 0, len(formal))
	for id, f := range formal {
		if f.Severity == protocol.SeverityReset && f.Status == protocol.StatusOpen {
			ids = append(ids, id)
		}
	}
	protocol.SortFindingIDs(ids)
	var b strings.Builder
	if len(ids) > 0 {
		b.WriteString("# Design resets\n\nOpen reset findings: each blocks every delivery until a formal review — the complete candidate's delivery review or a formally delegated specialist recheck — settles it with its own basis. ")
		if canRecord {
			b.WriteString("Organize the systematic rework: state the trigger reason, the affected scope and the current progress in a design-reset record, and carry the original finding and its evidence into the next review.\n\n")
		} else {
			b.WriteString("Organize the systematic rework with the members and reviews you have, and carry the original finding and its evidence into the next review.\n\n")
		}
		for _, id := range ids {
			f := formal[id]
			fmt.Fprintf(&b, "- %s (%s): %s\n", f.ID, f.Severity, f.Title)
			if f.Detail != "" {
				fmt.Fprintf(&b, "  detail: %s\n", cutText(f.Detail, 400))
			}
		}
	}
	if cand != "" {
		if sec := t.staleResets(rounds, cand); sec != "" {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(sec)
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return strings.TrimRight(b.String(), "\n")
}

// staleResets renders the design resets whose settlement does not apply to
// the candidate now under review: each was settled, but the settlement binds
// another candidate or issue version, so the next reviewer picks the
// original ID up, states this round's basis, and settles it again on the
// work actually delivered.
func (t *team) staleResets(rounds []protocol.Review, cand string) string {
	base, digest := t.bindingContext()
	stale := protocol.UnsettledResets(rounds, cand, base, digest)
	if len(stale) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Settled resets that no longer apply\n\nThese design resets were settled, but each settlement binds another candidate or issue version — it does not apply to the candidate now under review (%s on %s at %s). Pick each one up by its original ID, re-judge it on this candidate, and settle it again with this round's basis; the delivery stays blocked while a reset stands unsettled here.\n\n", short(cand), short(base), short(digest))
	for _, f := range stale {
		fmt.Fprintf(&b, "- %s (%s): %s\n", f.ID, f.Severity, f.Title)
	}
	b.WriteString("\nEach reset's recording detail and its settlement basis are in the review history above, in the rounds that recorded and settled it.\n")
	return strings.TrimRight(b.String(), "\n")
}
