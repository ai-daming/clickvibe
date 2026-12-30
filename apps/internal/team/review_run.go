package team

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The review entry flows: what a candidate review and an object review run,
// and how the recorded history turns into one delivery decision through the
// shared readiness rule. The batch itself — the atomic invitation and the
// parallel invited sessions — lives in review_batch.go; the record contract
// and its rendering live in review.go.

// reviewCandidate runs the project checks on the candidate and asks the
// invited reviewers — the single default reviewer or a roster the Lead
// organized — to decide independently and in parallel. It returns (result,
// true) when the job is finished. On failed checks or a changes decision the
// candidate stays as the next assignment base, so already-integrated work is
// never replayed.
func (t *team) reviewCandidate(ctx context.Context, cand, brief string, carry bool, inv []reviewInvite) (protocol.Result, bool, error) {
	// A pure progress inquiry must not cost a second full review: when the
	// Lead confirms the new comments need no rework, the standing approval
	// of the unchanged round is repeated as-is — same candidate, baseline,
	// issue version, plan, check set and integrated work. The carry never
	// replaces an invited roster (the review always runs with reviewers
	// present), never skips an object review, and never publishes over a
	// history that no longer supports delivery — an invited roster added
	// after the approval, or a blocker a later object review opened, is
	// recomputed here and falls through to the full review. Any other
	// mismatch, a later changes or wait decision, or new work falls through
	// too; the carried approval never covers a changed round.
	b := t.binding(cand)
	wt := ""
	carried := false
	if carry && len(inv) == 0 && t.approval != nil && *t.approval == b {
		var err error
		wt, err = t.worktree(ctx, cand, "checks")
		if err != nil {
			return protocol.Result{}, false, t.failf(ctx, "review", "worktree: %v", err)
		}
		msg, rec := t.approvalMsg, *t.approvalRec
		gap := t.reconcileReviewGap(ctx)
		base, digest := t.bindingContext()
		pub, reasons := protocol.DeliveryReadiness(t.roundsSnapshot(), cand, base, digest)
		switch {
		case gap:
			// A record of this claim — the Lead's design reset above all —
			// never confirmed its write, so the local history cannot say
			// what the Server holds: the standing approval is neither
			// carried nor spent on a fresh round. The refusal keeps the
			// earlier diagnosis standing and the next claim reads the
			// Server's records back.
			status := "the round was confirmed not recorded"
			if t.reviewGapUnknown() {
				status = "its write outcome is unknown — it may or may not be recorded"
			}
			t.note("lead", fmt.Sprintf("Not carrying the standing approval of %s: a formal record of this claim could not be confirmed (%s) — nothing publishes or carries over an unwritten round. Keep the diagnosis above; the next claim reads the Server's review records back.", short(cand), status))
			return protocol.Result{}, false, nil
		case len(reasons) > 0:
			t.note("lead", fmt.Sprintf("Not carrying the standing approval of %s: the recorded review history no longer supports delivery on its own (%s). Running checks and independent review.", short(cand), strings.Join(reasons, "; ")))
		case pub.Round != rec.Round:
			t.note("lead", fmt.Sprintf("Not carrying the standing approval of %s: a later recorded conclusion supersedes it. Running checks and independent review.", short(cand)))
		default:
			if missing := t.recoveryMissingFor(cand, rec); len(missing) > 0 {
				// A recovery whose delivery evidence is still missing keeps
				// its approval and reports the gap; carrying it must never
				// publish through the missing material or substitute a
				// fresh review.
				return t.recoveryMissingResult(ctx, rec, cand, missing), true, nil
			}
			carried = true
			// Consume the approval before using it: only the fresh comment
			// gate below may keep it again, and only when the carry itself
			// is interrupted by new human input. The carried publish repeats
			// the original approving round's record — the carry adds no new
			// round.
			t.mu.Lock()
			t.approval, t.approvalMsg, t.approvalRec = nil, "", nil
			t.mu.Unlock()
			t.note("lead", fmt.Sprintf("Carried the standing approval of %s: %s.", short(cand), msg))
			t.passed = &b // the round's check results stay exactly as valid as before
			return t.finishApproval(ctx, wt, cand, rec, false)
		}
	}
	roster := t.resolveReviewers(inv)
	if len(roster) == 0 {
		return protocol.Result{}, false, nil
	}
	if wt == "" {
		var err error
		wt, err = t.worktree(ctx, cand, "checks")
		if err != nil {
			return protocol.Result{}, false, t.failf(ctx, "review", "worktree: %v", err)
		}
	}
	if carry && !carried {
		t.note("lead", fmt.Sprintf("Nothing to carry for %s: no standing approval matches this candidate, baseline, issue version, plan, check set and integrated review state. Running checks and independent review.", short(cand)))
	}
	// A formal review starts: the earlier approval is destroyed here and can
	// never revive — not when this round's checks fail, not when a reviewer
	// turn errors, and not over a later changes or wait.
	t.mu.Lock()
	t.approval, t.approvalMsg, t.approvalRec = nil, "", nil
	t.mu.Unlock()
	// Checks and final verification use the pinned tree. The reviewers can
	// keep experiments in their own copies without changing that tree.
	// The same candidate on the same baseline and issue version already
	// passed these exact checks; repeating them proves nothing new. Any
	// change to the candidate, the target, the requirements or the check
	// list makes the stamp mismatch and the checks run again.
	if t.passed != nil && t.passed.sameWork(b) {
		t.note("lead", fmt.Sprintf("Checks already passed on candidate %s for the same baseline and issue version; reusing their results.", short(cand)))
	} else if err := t.checks(ctx, wt, "review"); err != nil {
		// A proved pre-start missing-tool fact cannot be repaired by another
		// lead turn: the environment wait must reach the lease now, so the
		// typed error propagates to the run's exit conversion. Every ordinary
		// check failure keeps the repair loop.
		if cm, ok := errorsAsCheckMissing(err); ok && t.taskEnvMissingApplies(ctx, cm) {
			return protocol.Result{}, false, err
		}
		t.note("lead", fmt.Sprintf("checks failed on candidate %s: %v", short(cand), err))
		return protocol.Result{}, false, nil
	} else {
		stamp := t.binding(cand)
		t.passed = &stamp
	}
	recs, err := t.runReviewerRoster(ctx, roster, brief, cand, "")
	if err != nil {
		return protocol.Result{}, false, err
	}
	for _, s := range roster {
		rec, ok := conclusionOf(recs, s.id)
		if !ok {
			continue
		}
		t.noteConclusion(ctx, s, rec, cand)
	}
	// A roster with no complete-candidate reviewer — only consult and
	// specialist invitations — never reaches the delivery decision: consult
	// conclusions never gate, a specialist scope alone cannot publish, and
	// only the current complete batch can deliver for the first time. The
	// recorded conclusions stay, the missing reviewer is named to the Lead,
	// and control returns — a standing approval is never revived over such
	// a request.
	if !hasDeliveryReviewer(roster) {
		gap := t.reconcileReviewGap(ctx)
		if gap {
			t.note("lead", "A conclusion of this review could not be recorded for the next claim; check the review records before relying on it.")
			return protocol.Result{}, false, nil
		}
		t.note("lead", "This review roster organized no complete-candidate reviewer: consult and specialist conclusions are recorded, but no delivery runs from this request — consult never gates and a formal scope alone cannot publish. Request a delivery review (a reviewer without a kind, or no reviewers list) when the complete candidate should be judged for delivery.")
		return protocol.Result{}, false, nil
	}
	return t.decideDelivery(ctx, wt, cand)
}

// reviewObject organizes a review of one non-code object — a design, a
// prototype, a report or another archived artifact — without any Git
// candidate: no commits are fabricated, no checks run, and nothing
// publishes. The object's content digest is locked once, at the start of
// the review, and the invitation and every conclusion bind exactly those
// bytes; a replaced object refuses the conclusion instead of silently
// rebinding the review.
func (t *team) reviewObject(ctx context.Context, out operation) (protocol.Result, bool, error) {
	roster := t.resolveReviewers(out.Reviewers)
	if len(roster) == 0 {
		return protocol.Result{}, false, nil
	}
	// An object review has no candidate: the sessions run without one, and
	// the record binds the object digest and the issue version instead. The
	// digest is resolved once here — the review start — and bound into the
	// invitation event and every conclusion.
	recs, err := t.runReviewerRoster(ctx, roster, out.Summary, "", out.Object)
	if err != nil {
		var objectErr *reviewObjectError
		if errors.As(err, &objectErr) {
			t.note("lead", fmt.Sprintf("Object review of %s was not started: %v. No invitation or review record was written; correct the archive reference and request the review again.", out.Object, protocol.Diagnostic(err.Error())))
			return protocol.Result{}, false, nil
		}
		return protocol.Result{}, false, err
	}
	gap := t.reconcileReviewGap(ctx)
	if gap {
		t.note("lead", "A conclusion of this object review could not be recorded for the next claim; check the review records before relying on it.")
		return protocol.Result{}, false, nil
	}
	for _, s := range roster {
		rec, ok := conclusionOf(recs, s.id)
		if !ok {
			continue
		}
		t.noteConclusion(ctx, s, rec, "")
	}
	open := protocol.UnresolvedGating(t.roundsSnapshot(), nil)
	if len(open) > 0 {
		t.note("lead", fmt.Sprintf("Object review of %s recorded; the history still holds unresolved findings %s — they gate any later delivery until resolved or overturned with basis.", out.Object, protocol.FormatFindings(open)))
		return protocol.Result{}, false, nil
	}
	t.note("lead", fmt.Sprintf("Object review of %s recorded. A partial pass of an object never publishes a candidate; request a delivery review when the complete candidate is ready.", out.Object))
	return protocol.Result{}, false, nil
}

// decideDelivery computes the delivery decision from the full recorded
// history with the shared readiness rule, then publishes through the same
// gates as before. A newly requested review must record its own conclusion.
// A verified interrupted delivery resumes at startup, before this path.
// A consult, specialist or object conclusion alone never publishes. A blocked decision
// names every reason — a missing or superseded approval, an approval bound
// to other work, an unmet formal scope, or open formal findings — so the
// Lead can act without the reviewers staying online.
func (t *team) decideDelivery(ctx context.Context, wt, cand string) (protocol.Result, bool, error) {
	if t.reconcileReviewGap(ctx) {
		t.note("lead", fmt.Sprintf("Delivery of %s is blocked: a conclusion of this claim could not be recorded, and nothing publishes over an unwritten round. The next claim reads the Server's records and reviews afresh.", short(cand)))
		return protocol.Result{}, false, nil
	}
	rounds := t.roundsSnapshot()
	base, digest := t.bindingContext()
	rec, reasons := protocol.DeliveryReadiness(rounds, cand, base, digest)
	if len(reasons) == 0 {
		t.mu.Lock()
		snap := len(t.job.Rounds)
		t.mu.Unlock()
		if rec.Round <= snap {
			reasons = []string{fmt.Sprintf("the approval that stands (round %d) is part of the history this claim received; this review must record its own conclusion before delivering", rec.Round)}
		}
	}
	if len(reasons) > 0 {
		t.invalidateLeadNativeSession(ctx, "delivery review returned")
		t.note("lead", fmt.Sprintf("Delivery of %s is blocked: %s. Resolve the blockers — fix, re-review or overturn with evidence — then request review again.", short(cand), strings.Join(reasons, "; ")))
		return protocol.Result{}, false, nil
	}
	return t.finishApproval(ctx, wt, cand, rec, true)
}

// finishApproval holds the gates every approval passes right before
// publication, fresh or carried: a fired hard stop precedes everything —
// a job that reached a breaker pauses for a human decision, and nothing
// publishes in the turns after it — then the pinned tree still holds the
// candidate, nothing else is active or unintegrated, and no human comment
// went unread. The approval travels with its full round record, so the
// published result carries the approving round's contract. An approval
// stays standing only when publication was stopped by a pending proposal or late human
// input; an approval of a partial round — other work still active or
// unintegrated — never does, and a carried approval stays consumed unless
// the same interruption happens.
func (t *team) finishApproval(ctx context.Context, wt, cand string, rec protocol.Review, freshReview bool) (protocol.Result, bool, error) {
	if h := t.firedHalt(); h != nil {
		t.note("lead", fmt.Sprintf("A hard stop has fired (%s); %s is not published. The job pauses for a human decision.", h.detail, short(cand)))
		return protocol.Result{}, false, nil
	}
	summary := rec.Message
	if err := t.verifyCandidate(ctx, wt, cand); err != nil {
		var real *candidateChangedError
		switch {
		case errors.As(err, &real):
			return protocol.Result{}, false, t.failf(ctx, "review", "candidate changed during review: %v", err)
		case protocol.IsTransient(err) && ctx.Err() == nil:
			// The read-only sandbox died transiently with no candidate change
			// behind it: record the typed read-class signal — this is the
			// Team's own sandbox read, not a model-service outage — so the
			// run unwinds to its single auto-wait exit with the real sandbox
			// cause, and the approval is never spent on a hard failure that
			// asks a human to press resume for an outage.
			t.markExtReadWait(err)
			return protocol.Result{}, false, err
		}
		// A permanent sandbox or git failure is this phase's own defect, not
		// a candidate change: fail with an explicit phase while the error
		// keeps whatever typed classification it carried.
		return protocol.Result{}, false, t.failf(ctx, "review", "candidate verify failed: %v", err)
	}
	if t.outstanding() {
		t.note("lead", fmt.Sprintf("Reviewer approved %s: %s. Other work is active or not integrated. Include it or withdraw it with cv_stop before final review.", short(cand), summary))
		return protocol.Result{}, false, nil
	}
	// Never publish over unseen or edited human input: return control
	// to the Lead first so the comments are digested before the final
	// compare-and-swap, avoiding a stale ref after publication. The
	// gate never marks the comments as read; the next Lead turn does.
	fresh, err := t.humanUpdated(ctx)
	if err != nil {
		if protocol.IsTransient(err) {
			// The shared wait decision already fired (humanUpdated marks
			// it); unwinding with the typed error lets the run convert
			// without recording a failure for an auto-wait.
			return protocol.Result{}, false, err
		}
		return protocol.Result{}, false, t.failf(ctx, "lead", "read comments: %s", protocol.Diagnostic(err.Error()))
	}
	// A live proposal would make the Server refuse publication after the
	// Lead has already exited. Keep the Lead and this exact review available.
	if fresh || t.hasPendingProposal() {
		ab := t.binding(cand)
		t.mu.Lock()
		t.approval, t.approvalMsg, t.approvalRec = &ab, summary, &rec
		t.mu.Unlock()
		if !fresh {
			t.note("lead", "The candidate passed review. Resolve the pending body proposal before delivery. Carry this approval if the reviewed work and requirements still apply.")
			return protocol.Result{}, false, nil
		}
		t.note("lead", "New human comments arrived during review; the candidate was not published. Check them against the delivery, including any already answered in discussion. Carry the standing approval if the conversation does not affect delivery. Handle any changes before requesting fresh review.")
		return protocol.Result{}, false, nil
	}
	res, err := t.publish(ctx, t.job.Base, cand, rec)
	if err != nil {
		return protocol.Result{}, false, err
	}
	return res, true, nil
}
