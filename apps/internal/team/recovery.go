package team

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The #820 delivery-recovery path. A formal approval records the verifiable
// facts its judgment rested on — plan, handled human feedback, configured
// check fingerprint, published Worker evidence and the mandatory-evidence
// snapshot — so a later claim can reuse that exact approval instead of
// opening another review round over unchanged work. Recovery is always
// checked against the restored real candidate and the current job facts;
// it never turns unreviewed progress into approved work, never publishes
// over missing mandatory material, and never asks the Reviewer to judge
// again merely because delivery evidence is incomplete.

// reviewerLaunchItems lists the journal-summary evidence each involved
// reviewer launch must archive, one deterministic Event reference per
// launch. A launch's summary carries its immutable Files list and is the
// durable closure of that reviewer's raw stream, native session and final
// text originals; the Team records these review items in the approval's
// pending snapshot because the launch is still running when the formal
// conclusion is accepted, and its summary/final evidence lands after the
// tool returns.
func reviewerLaunchItems(claim string, launches []LaunchIdent) []protocol.EvidenceItem {
	seen := map[string]bool{}
	var items []protocol.EvidenceItem
	for _, id := range launches {
		if id.Member == "" || id.Launch < 1 {
			continue
		}
		ref := protocol.ArchiveEventID(claim, evidenceEventID("", id, "summary"))
		if seen[ref] {
			continue
		}
		seen[ref] = true
		note := fmt.Sprintf("reviewer %s launch %d attempt %d journal summary", id.Member, id.Launch, id.Attempt)
		items = append(items, protocol.EvidenceItem{Event: ref, Kind: protocol.EvidenceKindReview, Note: note})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Event < items[j].Event })
	return items
}

// conclusionToolItems names the formal conclusion tool record's own
// journal summary: the reviewer's approve/changes/wait tool call is itself
// review evidence — its redacted arguments, result text and record metadata
// travel as the summary's Files originals — and the approval snapshot must
// know that summary before the record is recorded and emitted. The identity
// is the one preallocated for that tool call, so the snapshot names exactly
// the summary ID the emission uses and the Server's existing verification
// and backfill can confirm its originals without a second review round.
func conclusionToolItems(claim string, id EvidenceIdent) []protocol.EvidenceItem {
	if id.Kind != EvidenceTool || id.Member == "" || id.Seq < 1 {
		return nil
	}
	lid := LaunchIdent{Session: id.Session, Inst: id.Inst, Member: id.Member,
		Deleg: id.Deleg, Launch: id.Seq}
	ref := protocol.ArchiveEventID(claim, evidenceEventID(EvidenceTool, lid, "summary"))
	return []protocol.EvidenceItem{{Event: ref, Kind: protocol.EvidenceKindReview,
		Note: fmt.Sprintf("reviewer %s formal conclusion tool record summary", id.Member)}}
}

// addReviewLaunchLocked records one reviewer launch identity (planned or
// actually started) in run order, deduplicated. The caller holds t.mu.
func (t *team) addReviewLaunchLocked(id LaunchIdent) {
	if id.Member == "" || id.Launch < 1 {
		return
	}
	for _, prev := range t.reviewLaunches {
		if prev == id {
			return
		}
	}
	t.reviewLaunches = append(t.reviewLaunches, id)
}

// journalInstance returns the attached journal's run-instance marker when it
// exposes one, matching the Inst recorded on every launch identity.
func (t *team) journalInstance() string {
	if dj, ok := t.launch.(interface{ journalInstance() string }); ok {
		return dj.journalInstance()
	}
	return ""
}

// approvalBasis snapshots the verifiable facts of one formal approval. The
// PendingEvidenceReader is called once, before the record is written, and
// its returned list is fixed into Basis.Pending; the reviewer launch
// summaries and the conclusion tool call's own record are appended so the
// originals produced during or after the tool returns are part of the same
// delivery-evidence checklist. A snapshot failure refuses the approval
// rather than writing one that cannot be verified.
func (t *team) approvalBasis(ctx context.Context, cand string, concl EvidenceIdent) (*protocol.ReviewBasis, error) {
	t.mu.Lock()
	digest := t.job.Digest
	spec := t.spec
	feedback := t.feedbackHuman
	if feedback == "" {
		feedback = t.job.FeedbackHuman
	}
	claim := t.job.Claim
	checks := t.job.Project.CheckFingerprint()
	checkTestScopes := append([]string(nil), t.checkTestScopes...)
	launches := append([]LaunchIdent(nil), t.reviewLaunches...)
	issueID := t.job.Issue.ID
	t.mu.Unlock()
	if feedback == "" {
		cs, err := t.readCommentsBounded(ctx)
		if err != nil {
			return nil, fmt.Errorf("read human feedback for review basis: %w", err)
		}
		feedback = protocol.HumanFeedbackDigest(issueID, cs)
		if feedback == "" {
			return nil, fmt.Errorf("human feedback digest unavailable for review basis")
		}
	}
	evidence := t.workerEvidence(cand)
	var pending []protocol.EvidenceItem
	collected := false
	if reader, ok := t.sink.(protocol.PendingEvidenceReader); ok && reader != nil {
		items, err := reader.PendingEvidence(ctx)
		if err != nil {
			return nil, fmt.Errorf("pending evidence snapshot: %w", err)
		}
		collected = true
		pending = append([]protocol.EvidenceItem{}, items...)
	}
	// The reviewer launch identities only name the reviewer originals; the
	// collected snapshot is what proves which delivery evidence the round
	// must archive. Without a PendingEvidenceReader there is no snapshot to
	// take, so Pending stays nil (uncollected) even when reviewer launches
	// exist: listing the launches alone would present an uncollected
	// snapshot as collected, and recovery rightly refuses such a basis.
	if collected {
		pending = append(pending, reviewerLaunchItems(claim, launches)...)
		// The conclusion tool record only exists when an attached journal
		// emits it; a run without one (direct tool tests) must not bind a
		// summary event that was never produced.
		if t.evidenceJournalOf() != nil {
			pending = append(pending, conclusionToolItems(claim, concl)...)
		}
		if pending == nil {
			pending = []protocol.EvidenceItem{}
		}
		seen := make(map[string]bool, len(pending))
		unique := pending[:0]
		for _, it := range pending {
			key := it.Key()
			if seen[key] {
				continue
			}
			seen[key] = true
			unique = append(unique, it)
		}
		sort.SliceStable(unique, func(i, j int) bool { return unique[i].Key() < unique[j].Key() })
		pending = unique
	}
	basis := &protocol.ReviewBasis{
		FeedbackHuman:  feedback,
		Checks:         checks,
		WorkerEvidence: evidence,
		Pending:        pending,

		CheckTestScopes: checkTestScopes,
	}
	if spec != "" {
		basis.Spec = spec
		// Real Server issue digests are lowercase 64-hex; a test fixture's
		// non-digest placeholder keeps the plan text without an invalid
		// spec-digest shape (such a record is simply not recoverable).
		if protocol.ArtifactDigest(digest) {
			basis.SpecDigest = digest
		}
	}
	if err := basis.Valid(); err != nil {
		return nil, err
	}
	return basis, nil
}

// recoveryBasisMismatch checks the non-feedback review facts a recovered
// approval binds against the current claim: the exact configured check set
// and implementation plan. Candidate, baseline and issue version are bound
// by the review record's own Head, Base and Digest and checked separately.
func (t *team) recoveryBasisMismatch(rec protocol.Review) string {
	t.mu.Lock()
	spec := t.spec
	digest := t.job.Digest
	checks := t.job.Project.CheckFingerprint()
	t.mu.Unlock()
	b := rec.Basis
	if b.Checks != checks {
		return fmt.Sprintf("Recovery approval round %d is not reused: the configured check set changed (approved %s, now %s). Running the ordinary flow.", rec.Round, short(b.Checks), short(checks))
	}
	hasBasisSpec := b.Spec != "" || b.SpecDigest != ""
	hasCurrentSpec := spec != ""
	if hasBasisSpec != hasCurrentSpec || (hasBasisSpec && (b.SpecDigest != digest || b.Spec != spec)) {
		return fmt.Sprintf("Recovery approval round %d is not reused: the implementation plan changed or no longer binds this issue version. Running the ordinary flow.", rec.Round)
	}
	return ""
}

// validateRecoveryMissing ensures the Server's Missing list is a subset of
// the approval's fixed pending snapshot; an inconsistent recovery block is
// ignored rather than trusted.
func validateRecoveryMissing(r *protocol.DeliveryRecovery, basis *protocol.ReviewBasis) error {
	pending := make(map[string]bool, len(basis.Pending))
	for _, it := range basis.Pending {
		pending[it.Key()] = true
	}
	for i, it := range r.Missing {
		if !pending[it.Key()] {
			return fmt.Errorf("missing item %d (%s) is not part of the approval's pending evidence", i+1, it.Kind)
		}
	}
	return nil
}

// recoveryMissingSummary names the still-missing delivery evidence, the
// reason it blocks, and its effect on delivery, while making clear that the
// formal approval itself remains valid and is not re-reviewed.
func recoveryMissingSummary(rec protocol.Review, cand string, missing []protocol.EvidenceItem, extra string) string {
	parts := make([]string, 0, len(missing))
	for _, it := range missing {
		p := it.Kind
		if it.Digest != "" {
			p += " digest " + it.Digest
		}
		if it.Event != "" {
			p += " event " + it.Event
		}
		if note := strings.TrimSpace(oneLine(it.Note)); note != "" {
			p += " (" + note + ")"
		}
		parts = append(parts, p)
	}
	return oneLine(fmt.Sprintf(
		"Delivery recovery of candidate %s (approval round %d) is blocked: mandatory delivery evidence is missing; the formal approval stays valid and no new review round runs. Missing: %s%s. Impact: the candidate cannot be delivered or published until these archived materials are confirmed by the Server; retry after archival or takeover.",
		cand, rec.Round, strings.Join(parts, "; "), extra))
}

// recoveryMissingFor returns the Server-named missing delivery evidence that
// still applies to this candidate and approval, when a recovered approval is
// being carried after the Lead judged changed feedback. A recovery without
// these gaps returns nil and the normal carry is unchanged.
func (t *team) recoveryMissingFor(cand string, rec protocol.Review) []protocol.EvidenceItem {
	r := t.job.Recovery
	if r == nil || r.Head != cand || len(r.Missing) == 0 || rec.Basis == nil {
		return nil
	}
	if validateRecoveryMissing(r, rec.Basis) != nil {
		return nil
	}
	return append([]protocol.EvidenceItem(nil), r.Missing...)
}

// recoveryMissingResult reports still-missing mandatory delivery evidence as
// a retryable failure: the formal approval stays valid and no review runs,
// and the Server arms its existing backoff on RetryAt. The local pending
// queue is flushed best-effort only as a recovery aid; an empty local queue
// never clears the Server-named gap.
func (t *team) recoveryMissingResult(ctx context.Context, rec protocol.Review, cand string, missing []protocol.EvidenceItem) protocol.Result {
	extra := ""
	if reader, ok := t.sink.(protocol.PendingEvidenceReader); ok && reader != nil {
		if items, err := reader.PendingEvidence(ctx); err != nil {
			extra = "; local pending-evidence flush did not complete: " + protocol.Diagnostic(err.Error())
		} else if len(items) > 0 {
			extra = fmt.Sprintf("; %d archived-material item(s) remain pending in this claim", len(items))
		}
	}
	summary := recoveryMissingSummary(rec, cand, missing, extra)
	_ = t.logf(ctx, "team", "system", "note", "lead", summary)
	return protocol.Result{Status: "failed", Summary: summary, RetryAt: time.Now().UTC().Add(2 * time.Second)}
}

// tryDeliveryRecovery handles a Server-verified Recovery block after the
// real progress candidate has been restored. It returns handled=false to
// continue with the ordinary Lead flow (either no valid recovery, or a
// still-valid approval with changed human feedback for the Lead to judge),
// and handled=true with a ready or failed result when the Team itself
// finishes the recovery decision.
func (t *team) tryDeliveryRecovery(ctx context.Context) (protocol.Result, bool, error) {
	recov := t.job.Recovery
	if recov == nil {
		return protocol.Result{}, false, nil
	}
	if err := recov.Valid(); err != nil {
		t.note("lead", fmt.Sprintf("Ignoring delivery recovery block: %v. Running the ordinary flow.", protocol.Diagnostic(err.Error())))
		return protocol.Result{}, false, nil
	}
	// Reconcile the platform's current issue before reusing a judgment: a
	// direct edit voids the old version exactly as it does during a run.
	changed, err := t.observeIssue(ctx)
	if err != nil {
		t.note("lead", fmt.Sprintf("Delivery recovery could not verify the current issue version (%s); not reusing the approval automatically.", protocol.Diagnostic(err.Error())))
		return protocol.Result{}, false, nil
	}
	if changed {
		return protocol.Result{}, false, nil
	}
	cand := t.base
	if cand == "" || recov.Head != cand {
		t.note("lead", fmt.Sprintf("Not reusing recovered approval for %s: the restored candidate is %s. New or different progress is never approved by the old round.", short(recov.Head), short(cand)))
		return protocol.Result{}, false, nil
	}
	if t.outstanding() {
		t.note("lead", fmt.Sprintf("Not reusing recovered approval for %s: unfinished or unintegrated Worker work is still pending. The old round never judged it.", short(cand)))
		return protocol.Result{}, false, nil
	}
	// A hosted-CI failure bound to this exact candidate — directly or
	// through the handoff's queue derivation — is still owed its Lead
	// repair; the diagnosis travels in the handoff and the Lead starts on
	// it through the ordinary flow (#988). An older Server that could not
	// gate this at dispatch never turns the old approval into a
	// re-delivery of the same failing commit here.
	if t.job.Handoff.BindsCI(cand) {
		t.note("lead", fmt.Sprintf("Not reusing recovered approval for %s: hosted CI failed on this exact candidate and its repair is still owed; the diagnosis travels with the handoff. Running the ordinary flow.", short(cand)))
		return protocol.Result{}, false, nil
	}
	rec, reasons := protocol.DeliveryReadiness(t.rounds, recov.Head, t.job.Base, t.job.Digest)
	if len(reasons) > 0 {
		t.note("lead", fmt.Sprintf("Not reusing recovered approval for %s: the recorded history does not support delivery (%s). Running the ordinary flow.", short(cand), strings.Join(reasons, "; ")))
		return protocol.Result{}, false, nil
	}
	if rec.Validate() != nil || rec.Decision != "approve" || rec.Kind != "" || rec.Object != "" ||
		rec.Head != recov.Head || rec.Base != t.job.Base || rec.Digest != t.job.Digest || rec.Basis == nil {
		t.note("lead", fmt.Sprintf("Not reusing recovered approval for %s: the standing approval carries no verifiable review basis for this exact candidate and version. Running the ordinary flow.", short(cand)))
		return protocol.Result{}, false, nil
	}
	basis := rec.Basis
	if err := basis.Valid(); err != nil || basis.Pending == nil {
		t.note("lead", fmt.Sprintf("Not reusing recovered approval for %s: its review basis or mandatory-evidence snapshot is not verifiable. Running the ordinary flow.", short(cand)))
		return protocol.Result{}, false, nil
	}
	if basis.FeedbackHuman == "" || t.job.FeedbackHuman == "" {
		t.note("lead", fmt.Sprintf("Not reusing recovered approval for %s: the human-feedback basis is unknown and cannot be verified. Running the ordinary flow.", short(cand)))
		return protocol.Result{}, false, nil
	}
	if err := validateRecoveryMissing(recov, basis); err != nil {
		t.note("lead", fmt.Sprintf("Not reusing recovered approval for %s: %v. Running the ordinary flow.", short(cand), err))
		return protocol.Result{}, false, nil
	}
	if msg := t.recoveryBasisMismatch(rec); msg != "" {
		t.note("lead", msg)
		return protocol.Result{}, false, nil
	}
	feedbackChanged := recov.FeedbackChanged || basis.FeedbackHuman != t.job.FeedbackHuman
	if !feedbackChanged {
		cs, cerr := t.readCommentsBounded(ctx)
		if cerr != nil {
			t.note("lead", fmt.Sprintf("Recovery could not verify current human feedback (%s); the Lead judges it before reuse.", protocol.Diagnostic(cerr.Error())))
			feedbackChanged = true
		} else if protocol.HumanFeedbackDigest(t.job.Issue.ID, cs) != basis.FeedbackHuman {
			// Comparing against the digest itself, not only when new comments
			// exist: deleting every comment is a change to the feedback basis
			// too, so it must reach the Lead instead of looking unchanged.
			feedbackChanged = true
		}
	}
	if feedbackChanged {
		b := t.binding(cand)
		t.mu.Lock()
		t.approval, t.approvalMsg, t.approvalRec = &b, rec.Message, &rec
		t.passed = &b
		t.mu.Unlock()
		t.note("lead", fmt.Sprintf("Recovered formal approval round %d of candidate %s is verifiable, but human feedback changed since it was recorded. Read the current feedback and judge whether it changes the review basis: if it does not, call cv_review with carry=true to reuse approval round %d and its passed checks without a new review; if it does, continue normal work and review. The old approval is not published automatically.", rec.Round, short(cand), rec.Round))
		return protocol.Result{}, false, nil
	}
	if len(recov.Missing) > 0 {
		return t.recoveryMissingResult(ctx, rec, cand, recov.Missing), true, nil
	}
	if err := t.ensureNetChange(ctx, cand); err != nil {
		return protocol.Result{}, true, err
	}
	if err := t.logf(ctx, "team", "system", "note", "lead",
		fmt.Sprintf("Reusing formal approval round %d for candidate %s: the candidate, baseline, issue version, plan, feedback and check set are unchanged; only the missing delivery evidence is filled. No new review round runs.", rec.Round, short(cand))); err != nil {
		return protocol.Result{}, true, err
	}
	// The approval fixed the verified Worker evidence it published; keep
	// those exact facts in the recovered result (recovered progress lines
	// spell provenance differently without changing what was verified).
	workers := basis.WorkerEvidence
	if len(workers) == 0 {
		workers = t.workerEvidence(cand)
	}
	res, err := t.publishWithWorkers(ctx, t.job.Base, cand, rec, workers)
	if err != nil {
		return protocol.Result{}, true, err
	}
	return res, true, nil
}
