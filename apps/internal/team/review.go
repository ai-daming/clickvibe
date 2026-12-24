package team

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The team side of the review contract: what a formal reviewer conclusion
// records, how findings stay tracked across rounds, reviewers and claims,
// and how the history reaches whoever reviews next. The replay and the
// approval gate live in the protocol package, so the Team and the Server
// enforce exactly the same rules. The program binds the objective facts —
// round, reviewer identity, guidance version, candidate, baseline and issue
// version — so identity and version never depend on the model transcribing
// them; the reviewer states the judgment itself. A minimal decision with
// only a natural summary stays valid.

// findingState reconstructs the tracker from the run's history.
func findingState(rounds []protocol.Review) map[string]protocol.Finding {
	return protocol.ReplayFindings(rounds)
}

// openFindings lists the formal findings a delivery still has to answer
// for: consult conclusions inform the Lead but never gate.
func openFindings(rounds []protocol.Review) []protocol.Finding {
	return protocol.UnresolvedGating(rounds, nil)
}

// validateReviewHandoff checks a reviewer's structured handoff at the tool
// boundary, before any record exists, so the reviewer gets the diagnosis and
// can restate it in the same session: findings must carry their own
// contract, each tracked finding is stated once, referenced IDs must be
// tracked and cannot restate the severity a finding was recorded with, a
// new finding enters open and must state its own severity and title, an
// existing finding referenced by id carries its recorded severity and
// title — the shorthand a re-review uses — unless the reviewer states them
// explicitly (a stated severity that differs from the recorded one is
// refused; a stated title restates the finding's subject), a non-code object must resolve to exactly one
// archived content, and an object-only review is held to its bound object.
// A full approval must answer every open finding its review kind must
// answer after this round's own judgments — silence never closes a finding,
// a restated severity never downgrades one, and a design reset binds the
// complete-candidate delivery review. A conclusion claiming a design reset
// settled is held to the settlement contract here, so a consult, a partial
// object pass and a specialist without its delegation or covered scope
// restate the handoff in this session instead of failing at record build.
// Findings first recorded in consult rounds are advisory: they stay in the
// history but never gate, so an approval need not answer them, and a
// consult round is never gated at all — inviting one must not add a
// delivery gate. An approval naming an object is a partial pass: it is
// recorded, never published, so it is not gated by the candidate's open
// findings.
func (t *team) validateReviewHandoff(m *member, op *operation) error {
	// An invited reviewer judges its invitation-time snapshot: the tracked
	// findings, the severity bindings and the approval gate all read the
	// snapshot, so a co-member's conclusion that landed after the
	// invitation neither blocks this record nor can be referenced from it.
	// A nil view (the default single reviewer, or a direct call) keeps the
	// live history.
	t.mu.Lock()
	rounds := m.view
	if rounds == nil {
		rounds = append([]protocol.Review(nil), t.rounds...)
	}
	t.mu.Unlock()
	// An object-bound invitation already knows the material the reviewer is
	// judging: the program fills the invited object and its archived digest,
	// so the reviewer never repeats them. Every explicit value an older
	// client still supplies is checked against that binding — a wrong name or
	// digest refuses the handoff instead of silently widening it or falling
	// back to the complete candidate.
	if m.mustObject != "" && op.Object == "" {
		op.Object = m.mustObject
	}
	if op.ObjectDigest != "" && op.Object == "" {
		return fmt.Errorf("an object digest needs the object it digests")
	}
	if m.mustObject != "" && op.Object != m.mustObject {
		return fmt.Errorf("this review is bound to object %q, not %q: a bound review cannot be restated as another object or as the whole candidate", m.mustObject, op.Object)
	}
	if op.Object != "" {
		archived, err := t.resolveArtifact(op.Object)
		if err != nil {
			return err
		}
		if m.mustObjectDigest != "" && archived != m.mustObjectDigest {
			return fmt.Errorf("object %s: the archived content changed since this review was invited (invited digest %s, now %s); the invited conclusions must bind the invited content", op.Object, short(m.mustObjectDigest), short(archived))
		}
		if op.ObjectDigest != "" && op.ObjectDigest != archived {
			return fmt.Errorf("object %s: the stated digest does not match the archived content", op.Object)
		}
		// Lock the program-resolved digest into the accepted handoff: the
		// record is built only from exactly this content, so a same-named
		// object republished before the record is built is refused instead
		// of silently rebinding the review to different bytes.
		op.lockedDigest = archived
	}
	if err := protocol.ValidateFindingRefs(rounds, op.Findings); err != nil {
		return err
	}
	tracked := findingState(rounds)
	seen := map[string]bool{}
	for i := range op.Findings {
		f := op.Findings[i]
		if f.ID == "" && (f.Status == protocol.StatusResolved || f.Status == protocol.StatusOverturned) {
			return fmt.Errorf("finding %d (%s): a new finding enters the tracker open; a judged finding needs its recorded id with this round's basis, and never-filed fixed background belongs in the evidence, not a %s finding without an id", i+1, f.Title, f.Status)
		}
		if f.ID != "" {
			if seen[f.ID] {
				return fmt.Errorf("finding %q is stated more than once; state each tracked finding once", f.ID)
			}
			seen[f.ID] = true
			if prev, ok := tracked[f.ID]; ok {
				// The shorthand a re-review uses: an existing finding referenced
				// by id carries its recorded severity and title from the history
				// this review can see, so the formal record stays complete
				// without the reviewer transcribing them again. A stated title
				// restates the subject; a stated severity that differs from the
				// recorded one is refused — no restatement downgrades a blocker.
				switch {
				case f.Severity == "":
					f.Severity = prev.Severity
				case prev.Severity != f.Severity:
					return fmt.Errorf("finding %q stays %s: a restatement cannot change the severity it was recorded with", f.ID, prev.Severity)
				}
				if strings.TrimSpace(f.Title) == "" {
					f.Title = prev.Title
				}
				op.Findings[i] = f
			}
		}
		if err := f.Validate(); err != nil {
			return fmt.Errorf("finding %d (%s): %v", i+1, f.Title, err)
		}
	}
	// A design reset is settled only by a formal review — the same shared
	// shape judgment the record contract and the settlement replay run, so
	// a consult, a partial object pass and a specialist without its
	// delegation or covered scope restate the handoff in this session
	// instead of failing at record build.
	for i := range op.Findings {
		f := op.Findings[i]
		if f.Severity != protocol.SeverityReset || (f.Status != protocol.StatusResolved && f.Status != protocol.StatusOverturned) {
			continue
		}
		if msg := protocol.SettleResetRefusal(m.kind, op.Object, m.assigned, op.Scope); msg != "" {
			return fmt.Errorf("finding %q: %s", f.ID, msg)
		}
	}
	if op.Action != "approve" {
		return nil
	}
	if open := protocol.UnresolvedForReview(m.kind, op.Object, rounds, op.Findings); len(open) > 0 {
		return fmt.Errorf("approval over unresolved findings %s: state each one's fate — resolved or overturned with this round's basis", protocol.FormatFindings(open))
	}
	return nil
}

// resolveArtifact resolves a shared artifact name to its archived content
// digest, so a non-code review object binds the bytes actually published
// instead of the model's transcription. The name must match exactly one
// archived content across members: an unknown name and a name published
// with conflicting contents are both refused — the program binds the
// object, never the model's word.
func (t *team) resolveArtifact(name string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	digest := ""
	conflict := false
	for _, m := range t.members {
		if m.archived == nil {
			continue
		}
		if d, ok := m.archived[name]; ok {
			if digest != "" && digest != d {
				conflict = true
			}
			digest = d
		}
	}
	switch {
	case digest == "":
		// A redispatched Team can re-review the last recorded version of
		// an object even though the publishing member's workspace is gone.
		for i := len(t.rounds) - 1; i >= 0; i-- {
			r := t.rounds[i]
			if r.Object == name && protocol.ArtifactDigest(r.ObjectDigest) {
				return r.ObjectDigest, nil
			}
		}
		return "", fmt.Errorf("object %q is not in the shared archive; name a file a member published through CV_ARTIFACT_DIR", name)
	case conflict:
		return "", fmt.Errorf("object %q matches several archived contents; name the exact file", name)
	}
	return digest, nil
}

// buildReviewRecord assembles one formal conclusion's record: the
// reviewer's judgment plus the facts only the program can bind — including
// the invitation round and the assigned formal scope when the reviewer was
// invited. Tracked references are validated, new findings get their
// program-assigned IDs, and a stated non-code object is bound to the
// archived content digest.
func (t *team) buildReviewRecord(rev *member, op operation, cand, decision string) (protocol.Review, error) {
	t.mu.Lock()
	rounds := append([]protocol.Review(nil), t.rounds...)
	digest, base := t.job.Digest, t.job.Base
	t.mu.Unlock()
	rec := protocol.Review{
		Decision: decision, Message: op.Summary,
		Head: cand, Base: base, Digest: digest,
		Round:  len(rounds) + 1,
		Kind:   rev.kind,
		Invite: rev.invite, Assigned: rev.assigned,
		Scope: op.Scope, Acceptance: op.Acceptance,
		Evidence: op.Evidence, Architecture: op.Architecture,
	}
	if rev.prof != nil {
		rec.Reviewer = rev.prof.def.ID
		rec.Guidance = rev.prof.version
	} else {
		rec.Reviewer = "builtin"
		rec.Guidance = defaultVersion(rev.role, rev.argv)
	}
	// The actual team member is bound explicitly; Reviewer stays the
	// definition the judgment ran under.
	rec.Member = rev.id
	if rev.mustObject != "" && op.Object == "" {
		// A bound review's accepted handoff carries the invited object the
		// program filled in; an operation without it never passed the tool
		// boundary and must not enter the record as a complete-candidate one.
		return protocol.Review{}, fmt.Errorf("this review is bound to object %s: the handoff was never accepted at the tool boundary; a record binds only the digest the accepted handoff locked", rev.mustObject)
	}
	if rev.mustObject != "" && op.Object != rev.mustObject {
		return protocol.Review{}, fmt.Errorf("this review is bound to object %q, not %q: a record never binds another object or the whole candidate", rev.mustObject, op.Object)
	}
	if op.Object != "" {
		archived, err := t.resolveArtifact(op.Object)
		if err != nil {
			return protocol.Review{}, err
		}
		if op.lockedDigest == "" {
			return protocol.Review{}, fmt.Errorf("object %s: the handoff was never accepted at the tool boundary; a record binds only the digest the accepted handoff locked", op.Object)
		}
		if archived != op.lockedDigest {
			return protocol.Review{}, fmt.Errorf("object %s: the archived content changed after the handoff was accepted (%s → %s); restate the handoff over the current object — a record never silently rebinds new content", op.Object, op.lockedDigest, archived)
		}
		if rev.mustObjectDigest != "" && archived != rev.mustObjectDigest {
			return protocol.Review{}, fmt.Errorf("object %s: the archived content changed since this review was invited (invited digest %s, now %s); the record must bind the invited content", op.Object, short(rev.mustObjectDigest), short(archived))
		}
		rec.Object = op.Object
		rec.ObjectDigest = archived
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

// trackRound appends one recorded conclusion to the run's history and
// evaluates the independent hard breakers against it. A breaker fires only
// when this record's own round pushes its streak to the bound: a streak
// inherited from earlier claims — restored with the recorded history after
// a human unlock — may already stand at or over the bound, and a record
// that adds no counted round (the Lead restating a standing reset's
// progress, an unrelated specialist pass) must never re-stop the job on
// that history; a formal reviewer's changes or wait that opens a design
// reset still counts toward the reset breaker immediately, so this claim's
// own attempt fires the moment it crosses. It runs only after the Server
// accepted the record: the run's numbering, tracker and prompts mirror
// what the Server actually holds, so a failed or ambiguous write cannot
// desynchronize the next round number or silently reuse a finding's fate.
func (t *team) trackRound(r protocol.Review) {
	t.mu.Lock()
	t.rounds = append(t.rounds, r)
	if t.halt == nil && r.Kind != protocol.KindConsult && r.Decision != protocol.DecisionInvite {
		history := t.rounds[:len(t.rounds)-1]
		beforeReviews, beforeResets := consecNoApprove(history), consecResets(history)
		if t.guard.maxReviews > 0 {
			if n := consecNoApprove(t.rounds); n >= t.guard.maxReviews && n > beforeReviews {
				t.halt = &haltReason{kind: "reviews", detail: fmt.Sprintf("连续 %d 轮正式评审未通过（上限 %d）", n, t.guard.maxReviews)}
			}
		}
		if t.halt == nil && t.guard.maxResets > 0 {
			if n := consecResets(t.rounds); n >= t.guard.maxResets && n > beforeResets {
				t.halt = &haltReason{kind: "resets", detail: fmt.Sprintf("连续 %d 轮设计重置未获正式评审解除（上限 %d）", n, t.guard.maxResets)}
			}
		}
	}
	t.mu.Unlock()
}

// reviewRecordState says what a failed formal record write established:
// either the Server confirmed the round is not recorded, or the outcome is
// still unknown because the write may have landed before its result was
// lost. A missing recorder is always the former: nothing could have been
// written.
type reviewRecordState int

const (
	reviewRecordNotWritten reviewRecordState = iota
	reviewRecordUnknown
)

// reviewRecordError is the bounded diagnosis of a formal record that was not
// confirmed. It always names the affected round and whether the round is
// known unwritten or its write outcome remains unknown.
type reviewRecordError struct {
	round int
	state reviewRecordState
	cause error
}

func (e *reviewRecordError) Error() string {
	if e.state == reviewRecordUnknown {
		return fmt.Sprintf("review round %d was not confirmed: the write outcome is unknown — the Server may or may not hold it (%v)", e.round, e.cause)
	}
	return fmt.Sprintf("review round %d was not recorded (%v)", e.round, e.cause)
}

func (e *reviewRecordError) Unwrap() error { return e.cause }

// reviewOutcomeUnknown reports whether a failed record write's outcome is
// still unknown rather than confirmed not to have landed.
func reviewErrorOutcomeUnknown(err error) bool {
	var re *reviewRecordError
	return errors.As(err, &re) && re.state == reviewRecordUnknown
}

// reviewGapUnknown reports whether this claim's pending record may have
// landed but could not be confirmed from authoritative facts.
func (t *team) reviewGapUnknown() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pendingErr == nil {
		return true
	}
	return reviewErrorOutcomeUnknown(t.pendingErr)
}

func reviewWriteRejected(err error) bool {
	var rejected protocol.WriteRejectedError
	return errors.As(err, &rejected) && rejected.WriteRejected()
}

// reviewOutcome is the Server's authoritative answer to whether one exact
// record is part of the issue's recorded history.
type reviewOutcome int

const (
	reviewOutcomeAbsent reviewOutcome = iota
	reviewOutcomePresent
	reviewOutcomeUnknown
	reviewOutcomeConflict
)

func sameReview(a, b protocol.Review) bool { return reflect.DeepEqual(a, b) }

// checkRecordOutcome compares one record with the Server's authoritative
// history under the live claim. The confirmed local history must be a prefix
// of the Server history and the record must be the next consecutive round;
// anything else is a conflict and is never retried or adopted.
func (t *team) checkRecordOutcome(ctx context.Context, reader protocol.ReviewHistoryReader, r protocol.Review) (reviewOutcome, error) {
	rounds, err := reader.ReviewRounds(ctx)
	if err != nil {
		return reviewOutcomeUnknown, err
	}
	local := t.roundsSnapshot()
	if len(rounds) < len(local) {
		return reviewOutcomeConflict, fmt.Errorf("the Server holds %d recorded rounds but this claim already confirmed %d", len(rounds), len(local))
	}
	for i := range local {
		if !sameReview(rounds[i], local[i]) {
			return reviewOutcomeConflict, fmt.Errorf("recorded round %d differs from the history this claim confirmed", local[i].Round)
		}
	}
	if r.Round != len(local)+1 {
		return reviewOutcomeConflict, fmt.Errorf("round %d is not the next consecutive round after %d confirmed rounds", r.Round, len(local))
	}
	if len(rounds) == len(local) {
		return reviewOutcomeAbsent, nil
	}
	if len(rounds) == len(local)+1 && sameReview(rounds[len(local)], r) {
		return reviewOutcomePresent, nil
	}
	return reviewOutcomeConflict, fmt.Errorf("the Server history at round %d does not match this exact record", r.Round)
}

// persistRound records one formal review round and confirms it while the run
// continues, returning the bounded failure when it is not confirmed.
func (t *team) persistRound(ctx context.Context, r protocol.Review) error {
	_, err := t.persistRoundConfirmed(ctx, r)
	return err
}

// persistRoundConfirmed is persistRound's implementation: missing recording
// capability fails closed. On an unknown write outcome the Server's recorded
// history is checked before anything else: an exact record that already
// landed is adopted, and only after the Server is confirmed not to hold it
// and to still be at the next consecutive round is the exact same record
// re-submitted once. The returned recovered flag says the round was confirmed
// after that check rather than on the first write.
func (t *team) persistRoundConfirmed(ctx context.Context, r protocol.Review) (recovered bool, err error) {
	rec, ok := t.sink.(protocol.ReviewRecorder)
	if !ok || rec == nil {
		return false, &reviewRecordError{round: r.Round, state: reviewRecordNotWritten,
			cause: errors.New("formal review recording is unavailable: the sink provides no review recorder")}
	}
	writeErr := rec.RecordReview(ctx, r)
	if writeErr == nil {
		return false, nil
	}
	if reviewWriteRejected(writeErr) {
		return false, &reviewRecordError{round: r.Round, state: reviewRecordNotWritten, cause: writeErr}
	}
	reader, ok := t.sink.(protocol.ReviewHistoryReader)
	if !ok || reader == nil {
		return false, &reviewRecordError{round: r.Round, state: reviewRecordUnknown, cause: writeErr}
	}
	outcome, checkErr := t.checkRecordOutcome(ctx, reader, r)
	switch outcome {
	case reviewOutcomePresent:
		return true, nil
	case reviewOutcomeAbsent:
		retryErr := rec.RecordReview(ctx, r)
		if retryErr == nil {
			return true, nil
		}
		if reviewWriteRejected(retryErr) {
			return false, &reviewRecordError{round: r.Round, state: reviewRecordNotWritten, cause: retryErr}
		}
		outcome2, checkErr2 := t.checkRecordOutcome(ctx, reader, r)
		switch outcome2 {
		case reviewOutcomePresent:
			return true, nil
		case reviewOutcomeAbsent:
			return false, &reviewRecordError{round: r.Round, state: reviewRecordNotWritten, cause: retryErr}
		case reviewOutcomeConflict:
			return false, &reviewRecordError{round: r.Round, state: reviewRecordNotWritten,
				cause: fmt.Errorf("%v; after retrying the exact record: %v", retryErr, checkErr2)}
		default:
			return false, &reviewRecordError{round: r.Round, state: reviewRecordUnknown,
				cause: fmt.Errorf("%v; checking the recorded history after retry: %v", retryErr, checkErr2)}
		}
	case reviewOutcomeConflict:
		return false, &reviewRecordError{round: r.Round, state: reviewRecordNotWritten,
			cause: fmt.Errorf("%v; recorded history conflict: %v", writeErr, checkErr)}
	default:
		return false, &reviewRecordError{round: r.Round, state: reviewRecordUnknown,
			cause: fmt.Errorf("%v; checking the recorded history: %v", writeErr, checkErr)}
	}
}

// noteReviewRecordFailure exposes an unconfirmed conclusion to the Lead with
// its affected round and whether the round is known unwritten or the write
// outcome is unknown. It is the one diagnosis shared by the reviewer tool
// boundary and the Lead's reset boundary.
func (t *team) noteReviewRecordFailure(member, action, object, cand string, rec protocol.Review, err error) {
	switch {
	case action == "approve" && object == "" && cand != "":
		t.note("lead", fmt.Sprintf("Approval of %s (round %d, reviewer %s) could not be recorded: %s. It is not published and cannot be carried; the next claim reads the Server's review records and a fresh review decides.", short(cand), rec.Round, member, protocol.Diagnostic(err.Error())))
	case action == "approve" && object != "":
		t.note("lead", fmt.Sprintf("Partial approval of %s (round %d, reviewer %s) could not be recorded for the next claim: %s", object, rec.Round, member, protocol.Diagnostic(err.Error())))
	case action == "reset":
		status := "The round was confirmed not recorded."
		if reviewErrorOutcomeUnknown(err) {
			status = "Treat it as possibly recorded: the write outcome is unknown."
		}
		t.note("lead", fmt.Sprintf("The design reset (round %d) could not be recorded: %s. %s Nothing publishes over an unwritten round, and the next claim reads the Server's review records back.", rec.Round, protocol.Diagnostic(err.Error()), status))
	default:
		t.note("lead", fmt.Sprintf("Review round %d (%s, reviewer %s) could not be recorded for the next claim: %s", rec.Round, action, member, protocol.Diagnostic(err.Error())))
	}
}

// acceptReviewConclusion is the acceptance boundary for a reviewer's formal
// conclusion: the build, Server-confirmed persistence, and history update run
// inside the tool call that the Reviewer is waiting on, under the same serial
// section as every other round. Success means the exact record is durable on
// the Server (or its authoritative history already holds it), so an
// acknowledged accepted conclusion survives an interruption anywhere else; a
// failure returns an error to the Reviewer and leaves no accepted record in
// Team memory as a cross-claim recovery source. A later conclusion never
// skips an unconfirmed earlier round.
func (t *team) acceptReviewConclusion(ctx context.Context, m *member, op *operation, cand string, concl EvidenceIdent) error {
	t.recMu.Lock()
	defer t.recMu.Unlock()
	if gap := t.reconcilePendingLocked(ctx); gap {
		op.recordGap = errors.New("an earlier conclusion of this claim could not be recorded; a later conclusion must not skip an unwritten round")
		return op.recordGap
	}
	rec, err := t.buildReviewRecord(m, *op, cand, op.Action)
	if err != nil {
		return fmt.Errorf("record %s: %v", op.Action, err)
	}
	if rec.Decision == "approve" {
		basis, berr := t.approvalBasis(ctx, cand, concl)
		if berr != nil {
			fail := fmt.Errorf("record approve: review basis: %v", berr)
			t.note("lead", fmt.Sprintf("%s's formal approve did not record: the review basis or mandatory-evidence snapshot could not be fixed (%s). Nothing was recorded; correct the cause and restate the handoff.", m.id, protocol.Diagnostic(fail.Error())))
			op.recordErr = fail
			return fail
		}
		rec.Basis = basis
		if verr := rec.Validate(); verr != nil {
			fail := fmt.Errorf("record approve: %v", verr)
			t.note("lead", fmt.Sprintf("%s's formal approve did not record: %s. Nothing was recorded.", m.id, protocol.Diagnostic(fail.Error())))
			op.recordErr = fail
			return fail
		}
	}
	recovered, perr := t.persistRoundConfirmed(ctx, rec)
	if perr != nil {
		t.markReviewGap(rec, perr)
		t.noteReviewRecordFailure(m.id, op.Action, op.Object, cand, rec, perr)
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

// markReviewGap preserves an unconfirmed formal record for reconciliation
// within this live claim and exposes the gap. The record is not accepted for
// history, delivery or cross-claim recovery until the Server confirms it.
// Later rounds must not skip it, and delivery or carry never proceeds over
// it.
func (t *team) markReviewGap(r protocol.Review, err error) {
	t.mu.Lock()
	t.unrecorded = true
	if t.pendingReview == nil || t.pendingReview.Round <= r.Round {
		cp := r
		t.pendingReview = &cp
		t.pendingErr = err
	}
	t.mu.Unlock()
}

func (t *team) noteRecoveredRecord(ctx context.Context, r protocol.Review) {
	text := fmt.Sprintf("Review round %d (%s) was confirmed recorded on the Server after an uncertain write outcome.", r.Round, r.Decision)
	if t.sink != nil {
		t.logBestEffort(ctx, "system", "system", "note", "lead", oneLine(text))
	}
	t.mu.Lock()
	if t.inbox != nil {
		t.inbox["lead"] = append(t.inbox["lead"], msg{From: "system", Text: text})
	}
	t.mu.Unlock()
}

func (t *team) confirmPendingLocked(ctx context.Context, r protocol.Review) {
	t.trackRound(r)
	t.mu.Lock()
	t.unrecorded = false
	t.pendingReview = nil
	t.pendingErr = nil
	t.mu.Unlock()
	t.noteRecoveredRecord(ctx, r)
	if r.Decision == "approve" || r.Decision == "changes" || r.Decision == "wait" {
		slot := reviewerSlot{id: r.Member, kind: r.Kind}
		if slot.id == "" {
			slot.id = "review"
		}
		t.noteConclusion(ctx, slot, r, r.Head)
	}
}

// reconcilePendingLocked checks the Server's authoritative facts for a formal
// record whose write was not confirmed, adopting it when it landed
// and re-submitting the exact same record only after the Server confirms it
// is absent at the next consecutive round under the live claim. It returns
// whether the claim still has an unresolved record gap. The caller holds
// recMu.
func (t *team) reconcilePendingLocked(ctx context.Context) bool {
	t.mu.Lock()
	gap := t.unrecorded
	var pending *protocol.Review
	pendingErr := t.pendingErr
	if t.pendingReview != nil {
		cp := *t.pendingReview
		pending = &cp
	}
	t.mu.Unlock()
	if !gap && pending == nil {
		return false
	}
	if pending == nil {
		return gap
	}
	if reviewWriteRejected(pendingErr) {
		// The last checked write was definitively refused before applying:
		// repeating the same record would only repeat the refusal.
		return true
	}
	rec, ok := t.sink.(protocol.ReviewRecorder)
	if !ok || rec == nil {
		return true
	}
	reader, ok := t.sink.(protocol.ReviewHistoryReader)
	if !ok || reader == nil {
		return true
	}
	outcome, checkErr := t.checkRecordOutcome(ctx, reader, *pending)
	switch outcome {
	case reviewOutcomePresent:
		t.confirmPendingLocked(ctx, *pending)
		return false
	case reviewOutcomeAbsent:
		retryErr := rec.RecordReview(ctx, *pending)
		if retryErr == nil {
			t.confirmPendingLocked(ctx, *pending)
			return false
		}
		failure := &reviewRecordError{round: pending.Round, state: reviewRecordNotWritten, cause: retryErr}
		if !reviewWriteRejected(retryErr) {
			outcome2, checkErr2 := t.checkRecordOutcome(ctx, reader, *pending)
			switch outcome2 {
			case reviewOutcomePresent:
				t.confirmPendingLocked(ctx, *pending)
				return false
			case reviewOutcomeUnknown:
				failure = &reviewRecordError{round: pending.Round, state: reviewRecordUnknown,
					cause: fmt.Errorf("%v; checking the recorded history after retry: %v", retryErr, checkErr2)}
			case reviewOutcomeConflict:
				failure = &reviewRecordError{round: pending.Round, state: reviewRecordNotWritten,
					cause: fmt.Errorf("%v; after retrying the exact record: %v", retryErr, checkErr2)}
			}
		}
		t.mu.Lock()
		if t.pendingReview != nil {
			t.pendingErr = failure
		}
		t.mu.Unlock()
		return true
	case reviewOutcomeUnknown:
		t.mu.Lock()
		if t.pendingReview != nil {
			t.pendingErr = &reviewRecordError{round: pending.Round, state: reviewRecordUnknown, cause: checkErr}
		}
		t.mu.Unlock()
		return true
	default:
		t.mu.Lock()
		if t.pendingReview != nil {
			t.pendingErr = &reviewRecordError{round: pending.Round, state: reviewRecordNotWritten,
				cause: fmt.Errorf("recorded history conflict: %v", checkErr)}
		}
		t.mu.Unlock()
		return true
	}
}

// reconcileReviewGap takes the serial section and reconciles any pending
// record before the caller decides whether the claim still has a gap.
func (t *team) reconcileReviewGap(ctx context.Context) bool {
	t.recMu.Lock()
	defer t.recMu.Unlock()
	return t.reconcilePendingLocked(ctx)
}

// cutText bounds one rendered text on rune boundaries and marks the cut,
// so findings in any language stay valid UTF-8 in the prompts.
func cutText(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	cut := 0
	for i := range s {
		if i > max {
			break
		}
		cut = i
	}
	return s[:cut] + " …"
}

// renderRound renders one recorded record for the prompts of whoever
// reviews or leads next: the program-bound facts, the stated judgment, and
// the findings this round dealt with. When hand is the exact handoff this
// round represents (#878), the round's conclusion and verified evidence
// render uncut — the "Previous round" section omits them as already carried
// by the history, so the full texts must stay readable exactly here, once.
// Other bounded fields keep their cut. An invitation event renders as the
// registered review organization — each reviewer's role and formal scope —
// never as a judgment, and states that an invitation whose reviewers never
// all concluded can be re-invited.
func renderRound(r protocol.Review, hand *protocol.Handoff) string {
	full := handoffRound(r, hand)
	evidence := cutText(r.Evidence, 800)
	if full {
		evidence = r.Evidence
	}
	var b strings.Builder
	if r.Decision == protocol.DecisionInvite {
		fmt.Fprintf(&b, "Round %d — invitation: the Lead opened one review batch; every conclusion of the batch answers this round\n", r.Round)
		if r.Head != "" {
			fmt.Fprintf(&b, "Candidate: %s\n", short(r.Head))
		}
		if r.Object != "" {
			fmt.Fprintf(&b, "Object: %s\n", renderObject(r))
		}
		for _, a := range r.Assignments {
			fmt.Fprintf(&b, "- member %s: %s reviewer (definition %s, guidance %s)", a.Member, renderKind(a.Kind), a.Reviewer, a.Guidance)
			if a.Scope != "" {
				fmt.Fprintf(&b, " for formal scope %q", a.Scope)
			}
			b.WriteString("\n")
		}
		b.WriteString("The reviewers judge the same invitation-time snapshot independently and do not see each other's conclusions of this batch; if a member never concluded — the review was interrupted — the Lead can re-invite the review, and a fresh invitation supersedes this one.\n")
		if r.Message != "" {
			fmt.Fprintf(&b, "Brief: %s\n", cutText(r.Message, 800))
		}
		return b.String()
	}
	if r.Decision == protocol.DecisionReset {
		fmt.Fprintf(&b, "Round %d — design reset by the Lead", r.Round)
		if r.Head != "" {
			fmt.Fprintf(&b, ", candidate %s", short(r.Head))
		}
		if r.Base != "" {
			fmt.Fprintf(&b, ", baseline %s", short(r.Base))
		}
		if r.Digest != "" {
			fmt.Fprintf(&b, ", issue version %s", short(r.Digest))
		}
		b.WriteString("\n")
		writeFindings(&b, r.Findings)
		fmt.Fprintf(&b, "Trigger, scope and progress: %s\n", cutText(r.Message, 800))
		b.WriteString("This record opens or maintains the reset; it never settles one. The reset blocks every delivery until a formal review — the complete candidate's delivery review or a formally delegated specialist recheck — resolves or overturns the finding with its own basis.\n")
		return b.String()
	}
	kind := ""
	if r.Kind != "" {
		kind = " [" + r.Kind + "]"
	}
	who := r.Reviewer
	if r.Member != "" {
		who = "member " + r.Member + " as " + r.Reviewer
	}
	fmt.Fprintf(&b, "Round %d — %s%s by %s (guidance %s)", r.Round, r.Decision, kind, who, r.Guidance)
	if r.Invite > 0 {
		fmt.Fprintf(&b, ", answering invitation round %d", r.Invite)
	}
	if r.Head != "" {
		fmt.Fprintf(&b, ", candidate %s", short(r.Head))
	}
	if r.Base != "" {
		fmt.Fprintf(&b, ", baseline %s", short(r.Base))
	}
	if r.Digest != "" {
		fmt.Fprintf(&b, ", issue version %s", short(r.Digest))
	}
	b.WriteString("\n")
	for _, pair := range [][2]string{
		{"Scope", cutText(r.Scope, 800)}, {"Assigned", cutText(r.Assigned, 800)},
		{"Acceptance", cutText(r.Acceptance, 800)}, {"Object", cutText(renderObject(r), 800)},
		{"Evidence", evidence}, {"Architecture", cutText(r.Architecture, 800)},
	} {
		if pair[1] != "" {
			fmt.Fprintf(&b, "%s: %s\n", pair[0], pair[1])
		}
	}
	writeFindings(&b, r.Findings)
	if r.Message != "" {
		if full {
			fmt.Fprintf(&b, "Conclusion: %s\n", r.Message)
		} else {
			fmt.Fprintf(&b, "Conclusion: %s\n", cutText(r.Message, 800))
		}
	}
	return b.String()
}

// writeFindings renders one record's findings for the prompts: the tracker
// ID and severity, the latest judgment, and the detail and basis behind it.
func writeFindings(b *strings.Builder, fs []protocol.Finding) {
	for _, f := range fs {
		fmt.Fprintf(b, "- %s (%s", f.ID, f.Severity)
		if f.Status != "" && f.Status != protocol.StatusOpen {
			fmt.Fprintf(b, ", %s", f.Status)
		} else {
			b.WriteString(", open")
		}
		fmt.Fprintf(b, "): %s\n", f.Title)
		if f.Detail != "" {
			fmt.Fprintf(b, "  detail: %s\n", cutText(f.Detail, 400))
		}
		if f.Basis != "" {
			fmt.Fprintf(b, "  basis: %s\n", cutText(f.Basis, 400))
		}
	}
}

func renderObject(r protocol.Review) string {
	if r.Object == "" {
		return ""
	}
	if r.ObjectDigest != "" {
		return fmt.Sprintf("%s (digest %s)", r.Object, short(r.ObjectDigest))
	}
	return r.Object
}

// renderKind names an organizational review kind for the prompts: an empty
// kind is the delivery review that can publish the candidate.
func renderKind(kind string) string {
	switch kind {
	case protocol.KindSpecialist:
		return "specialist"
	case protocol.KindConsult:
		return "consult"
	}
	return "delivery"
}

// reviewHistory renders the issue's formal review history for the Lead and
// the Reviewer: every recorded conclusion with its scope, findings and
// basis, so any change of reviewer keeps the other reviewers' findings and
// how to re-check them. A reviewer session passes its own invitation-time
// snapshot; a nil view reads the live history (the Lead's view).
func (t *team) reviewHistory(view []protocol.Review, hand *protocol.Handoff) string {
	rounds := t.roundsFor(view)
	if len(rounds) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("# Review history\n\nEvery formal conclusion recorded for this issue, oldest first. Findings nobody mentioned again stay open; resolved and overturned judgments carry the basis they were judged on.\n\n")
	for _, r := range rounds {
		b.WriteString(renderRound(r, hand))
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// roundsFor resolves a reviewer session's invitation-time snapshot, or a
// copy of the live history when the caller passes no view.
func (t *team) roundsFor(view []protocol.Review) []protocol.Review {
	if view != nil {
		return view
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]protocol.Review(nil), t.rounds...)
}

// handoffRoundInHistory reports whether the review history already
// represents the handoff's complete formal round (#878): a recorded
// whole-delivery conclusion — an invitation or a reset never concludes,
// and a specialist, consult or object record is another round — bound to
// the same candidate, baseline, issue version, decision and conclusion
// body, with the handoff's evidence either identical to the record's own
// verified facts or recognized as the publish-generated delivery evidence
// of that exact round.
func handoffRoundInHistory(rounds []protocol.Review, hand *protocol.Handoff) bool {
	_, ok := handoffMatchedRound(rounds, hand)
	return ok
}

// handoffMatchedRound returns the recorded round handoffRound accepts, if
// any, so the caller can distinguish the handoff's publish-generated
// delivery evidence from the record's own verified facts.
func handoffMatchedRound(rounds []protocol.Review, hand *protocol.Handoff) (protocol.Review, bool) {
	for _, r := range rounds {
		if handoffRound(r, hand) {
			return r, true
		}
	}
	return protocol.Review{}, false
}

// handoffRound reports whether one recorded round is the handoff's exact
// formal round under the same match rule as handoffRoundInHistory: a
// recorded whole-delivery conclusion — an invitation or a reset never
// concludes, and only the kind-less, object-less round reviews the complete
// candidate — bound to the same candidate, baseline, issue version,
// decision, conclusion body and verified facts. Only an exact match counts: a history that is absent,
// incomplete or names another round — including one that diverges on or
// lacks the handoff's evidence — keeps the handoff's full review, verified
// facts and summary, so missing evidence is never rendered as already
// recorded. The handoff's delivery summary has no counterpart on a review
// record at all, so it is preserved beside the history pointer unless it is
// itself the generated copy of the conclusion (publishDeliveryEvidence).
// The evidence comparison accepts two proven shapes (#878): identical
// texts, or a handoff evidence recognized by publishDeliveryEvidence as the
// publish result's generated delivery evidence of this exact round — the
// real publish→handoff path never copies the reviewer's own verified facts
// into the handoff, it joins worker, candidate, changed-files, check and
// conclusion lines instead. Anything else keeps the full handback.
func handoffRound(r protocol.Review, hand *protocol.Handoff) bool {
	if hand == nil || hand.Decision == "" {
		return false
	}
	if r.Decision == protocol.DecisionInvite || r.Decision == protocol.DecisionReset {
		return false
	}
	// The handoff is a whole-delivery handoff, so only the complete
	// candidate's own delivery round can be its recorded match: a
	// specialist, consult or object record that happens to bind the same
	// candidate, baseline, issue version, decision and conclusion is
	// another round with its own scope — it never carries the handoff's
	// whole-order review, and matching it would present a scoped or
	// advisory conclusion as the returned delivery round.
	if r.Kind != "" || r.Object != "" {
		return false
	}
	if r.Head != hand.Head || r.Base != hand.Base || r.Digest != hand.Digest ||
		r.Decision != hand.Decision || r.Message != hand.Message {
		return false
	}
	if r.Evidence == hand.Evidence {
		return true
	}
	_, ok := publishDeliveryEvidence(r, hand)
	return ok
}

// publishDeliveryEvidence recognizes the delivery evidence a publish result
// generates for one approving round (#878) and returns it without the one
// generated conclusion line: publishWithWorkers joins the integrated worker
// evidence lines, a "reviewer: <conclusion>" segment, the candidate and
// changed-files lines and the check outcomes into one evidence string, and
// the Server's round snapshots copy it verbatim — so that line is provably
// the recorded round's own conclusion, while every other line (workers,
// candidate, changed files, checks) is a machine fact the review record does
// not carry. Recognition is structural and exact (#878): the whole
// evidence follows the producer's fixed line order — the conclusion
// segment, which can span several lines, is followed immediately by the
// candidate line, then the changed-files line, then the checks start line
// ("checks: none configured" or the first "check 0 passed (...)"), each
// binding line occurring exactly once and naming exactly this round's
// conclusion and candidate, and the conclusion segment is the only text
// removed. Any other evidence — absent, opaque, reordered, non-adjacent or
// missing the checks block — reports false, so the handback keeps its
// conservative full rendering and no opaque evidence is ever cut by a
// substring guess.
func publishDeliveryEvidence(r protocol.Review, hand *protocol.Handoff) (string, bool) {
	if hand == nil || hand.Evidence == "" || r.Message == "" || hand.Head == "" {
		return "", false
	}
	// The producer's fixed line order: the integrated worker evidence
	// lines, then the whole conclusion segment ("reviewer: " + each line of
	// the message), then the candidate line, the changed-files line and the
	// checks start line, all adjacent. Locate the conclusion segment as
	// whole lines; twice is ambiguous, absent is not the shape.
	msg := strings.Split(r.Message, "\n")
	lines := strings.Split(hand.Evidence, "\n")
	at := -1
	for i := 0; i+len(msg) <= len(lines); i++ {
		if lines[i] != "reviewer: "+msg[0] {
			continue
		}
		whole := true
		for k := 1; k < len(msg); k++ {
			if lines[i+k] != msg[k] {
				whole = false
				break
			}
		}
		if !whole {
			continue
		}
		if at >= 0 {
			return "", false
		}
		at = i
	}
	if at < 0 {
		return "", false
	}
	end := at + len(msg)
	// The candidate, changed-files and checks-start lines must follow the
	// conclusion segment immediately, in this order; anything between them,
	// an absent line or a missing checks block is not the producer's shape.
	if end+2 >= len(lines) {
		return "", false
	}
	if lines[end] != "candidate "+hand.Head ||
		!strings.HasPrefix(lines[end+1], "changed files: ") {
		return "", false
	}
	switch start := lines[end+2]; {
	case start == "checks: none configured":
	case strings.HasPrefix(start, "check 0 passed (") && strings.HasSuffix(start, ")"):
	default:
		return "", false
	}
	// Each binding machine line occurs exactly once across the whole
	// evidence; a second occurrence is ambiguous and keeps the full text.
	candidate, files := 0, 0
	for _, line := range lines {
		switch {
		case line == "candidate "+hand.Head:
			candidate++
		case strings.HasPrefix(line, "changed files: "):
			files++
		}
	}
	if candidate != 1 || files != 1 {
		return "", false
	}
	// Return exactly the evidence without the one conclusion segment; the
	// worker lines — multi-line included — and every machine line stay.
	rest := append([]string(nil), lines[:at]...)
	rest = append(rest, lines[end:]...)
	return strings.Join(rest, "\n"), true
}

// previousFindings renders the tracked findings for the Reviewer: each
// formal finding's latest state, with what a re-review must state about
// each one — and the advisory consult findings separately, clearly marked
// as context that never gates. Only the tracker state (id, severity,
// status, title) is rendered here: each finding's latest detail and basis
// are the body of the round that judged it, already rendered once in the
// review history above, so re-expanding them would duplicate the same
// conclusion body in the same input. cand binds the settled design resets
// that no longer apply to the candidate under review; an object review
// passes none. A reviewer session passes its own invitation-time
// snapshot; a nil view reads the live history.
func (t *team) previousFindings(view []protocol.Review, cand string) string {
	rounds := t.roundsFor(view)
	formal := protocol.ReplayFindings(protocol.Gating(rounds))
	all := protocol.ReplayFindings(rounds)
	var b strings.Builder
	if len(formal) > 0 {
		ids := make([]string, 0, len(formal))
		for id := range formal {
			ids = append(ids, id)
		}
		protocol.SortFindingIDs(ids)
		b.WriteString("# Previous findings\n\nThese findings are tracked across rounds. Re-judge each one on this candidate: reference it by ID with status open, resolved or overturned and this round's basis. A finding you do not mention stays open. An approval of the complete candidate must answer for every open blocker, evidence gap and design reset; a specialist approval answers its own formal scope. Each finding's latest detail and basis are in the review history above, in the round that last judged it.\n\n")
		for _, id := range ids {
			f := formal[id]
			fmt.Fprintf(&b, "- %s (%s, %s): %s\n", f.ID, f.Severity, f.Status, f.Title)
		}
	}
	var adv []string
	for id := range all {
		if _, gated := formal[id]; gated {
			continue
		}
		if f := all[id]; f.Status == protocol.StatusOpen && (f.Severity == protocol.SeverityBlocker || f.Severity == protocol.SeverityGap) {
			adv = append(adv, id)
		}
	}
	if len(adv) > 0 {
		protocol.SortFindingIDs(adv)
		b.WriteString("\n# Advisory findings\n\nThese findings were first recorded in consult rounds: they inform the Lead but never gate approvals or delivery, and you do not have to answer them. Mention one only when your own judgment confirms or overturns it. Their recording detail is in the review history above.\n\n")
		for _, id := range adv {
			f := all[id]
			fmt.Fprintf(&b, "- %s (%s): %s\n", f.ID, f.Severity, f.Title)
		}
	}
	if cand != "" {
		if sec := t.staleResets(rounds, cand); sec != "" {
			b.WriteString("\n" + sec)
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return strings.TrimRight(b.String(), "\n")
}

// workerFindings renders the still-open formal blockers for a reworking
// Worker, so rework knows which tracked findings its round has to address.
// Consult conclusions are advisory context for the Lead, not work items.
func (t *team) workerFindings() string {
	t.mu.Lock()
	rounds := append([]protocol.Review(nil), t.rounds...)
	t.mu.Unlock()
	open := openFindings(rounds)
	if len(open) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Open tracked findings:\n")
	for _, f := range open {
		fmt.Fprintf(&b, "- %s (%s): %s\n", f.ID, f.Severity, f.Title)
		if f.Detail != "" {
			fmt.Fprintf(&b, "  detail: %s\n", cutText(f.Detail, 400))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
