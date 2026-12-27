package server

// Resume-time verification of an external merge (#992).
//
// A paused round keeps its handoff material and review history; the
// delivery and queue records are gone. When the human resumes and the
// prior PR turns out to be already merged, the claim path used to park
// the issue on a generic needs_input hold — merged and merely closed
// looked the same. This verification judges the hosted truth against the
// exact facts the recorded round held: the reviewed candidate head, the
// reviewed baseline, the requirement version the review judged and the
// project's actual target branch. Only a complete, verifiable match
// completes the delivery through the same afterMerge chain a lane
// candidate uses; anything less shows the concrete missing fact and the
// issue stays open. A legacy record without verifiable evidence is never
// completed by assumption, and a failed verification read propagates as
// a transient failure — it never manufactures a close.
//
// The round binds to its exact PR before any generic branch lookup is
// consulted — including before the claim's own Lookup: the hosted
// lookup filters by the project target branch and picks the first
// match, so a retargeted bound PR or an open replacement can hide or
// masquerade the original entirely. For a resumed CI-paused round the
// bound exact-number read drives the recovery on its own; the generic
// lookup is only ever consulted afterwards, for the ordinary claim.
// The identity comes from the retained handoff receipt, or — for a
// handoff recorded before that field existed — the issue's own audited
// publish history with the persisted hosted-CI diagnosis it names,
// never an unscoped log scan. The exact PR is read back by number
// (PRReader), so a PR that was retargeted, replaced or moved onto the
// branch can never stand in for the reviewed round, and the merge is
// confirmed only over the platform's own recorded merge-result commit
// sitting in the current target history — never inferred from the PR's
// base or the reviewed head.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// publishConfirmedMark is the deterministic text the delivery audit
// writes when a publish is confirmed: the only historical record that
// names the exact hosted PR reference a round published.
const publishConfirmedMark = "发布已确认：PR "

// bindPriorPRHistory is the bounded result of reading the issue's audit
// history for the round's publish evidence.
type bindPriorPRHistory struct {
	prID  string // the unambiguous PR reference the history names
	stage string // the concrete missing fact, when nothing binds
}

// resumeExternalMerge verifies, from the actual resume/claim entry, that
// the hosted platform's merged PR is the exact PR the recorded round
// published, carrying the exact reviewed candidate into the project's
// target branch, with the reviewed requirement version unchanged and the
// recorded approval still standing.
//
// The returned flags separate three outcomes. done: the delivery was
// completed (the close chain ran). driven: the issue's record was decided
// one way or the other — completed, or parked with the concrete missing
// fact in d.Detail — so the caller persists it; only a driven false hands
// the decision back to the caller's ordinary claim path (preLookup: the
// bound read did not implicate a delivery, so the generic branch lookup
// and the ordinary claim follow). A transient read failure returns an
// error and never decides.
func (s *Server) resumeExternalMerge(ctx context.Context, pr p.Project, i p.Issue, d *decision, base string, preLookup bool) (done, driven bool, err error) {
	h := d.Handoff
	// The recorded history still has to support this exact round: a
	// superseded approval can never complete a delivery. The readiness
	// record also names the round the binding filters against; an
	// unsupported round binds with no round filter and, once the bound PR
	// proves merged, parks below instead of completing.
	complete := h != nil && h.Head != "" && h.Base != "" && h.Digest != "" && h.Decision == "approve"
	var rec p.Review
	reasons := []string(nil)
	round := 0
	if complete {
		rec, reasons = p.DeliveryReadiness(d.Rounds, h.Head, h.Base, h.Digest)
		if len(reasons) == 0 {
			round = rec.Round
		}
	}
	// Bind the round to its exact PR before anything else looks at the
	// branch: the retained receipt from the pause itself, or — for a
	// record paused before that field existed — the issue's own audited
	// publish history with the persisted hosted-CI diagnosis, validated
	// for metadata and the actual CI pause transition. A generic branch
	// lookup never supplies this identity.
	bound, err := s.bindPriorPR(ctx, pr, i, h, round)
	if err != nil {
		return false, false, err
	}
	// Read the exact PR back by number: a retargeted, replaced or moved
	// PR on the same branch can never stand in for the reviewed round,
	// because identity comes from the platform's own record of this one
	// number, never from what the branch lookup happens to return.
	var read p.PR
	if bound.prID != "" {
		host, ok := s.hosts[pr.Name].(p.PRReader)
		if !ok {
			if preLookup {
				return false, false, nil
			}
			return false, true, s.parkResumeHold(d, "Prior PR is merged, but the project host cannot read a PR back by its exact reference; the external delivery cannot be verified.")
		}
		read, err = host.ReadPR(ctx, i.ID, bound.prID)
		if err != nil {
			// A lost verification read decides nothing: the claim arms the
			// persisted backoff and a due pass reads again.
			return false, false, err
		}
		// The merged facts are used only over the exact reference asked for:
		// a host that answers with a different PR's record can never stand
		// in for the bound original.
		if read.ID != "" && read.ID != bound.prID {
			return false, true, s.parkResumeHold(d, "Prior PR "+bound.prID+" read back as a different pull request ("+read.ID+") on the platform; the exact reference cannot be verified. Confirm the external delivery manually.")
		}
	}
	switch {
	case bound.prID == "":
		if preLookup {
			// No verified reference: the generic branch lookup keeps the
			// existing holds for whatever it reports.
			return false, false, nil
		}
		return false, true, s.parkResumeHold(d, "Prior PR is merged, but the original PR reference cannot be verified for this round ("+bound.stage+"); confirm the external delivery manually.")
	case read.ID == "":
		// A known bound reference that reads as nothing on its own is
		// missing evidence, whatever the generic lookup would report: an
		// ordinary claim here could silently dispatch over a possibly
		// already delivered issue, so the fact surfaces instead.
		return false, true, s.parkResumeHold(d, "Prior PR "+bound.prID+" no longer reads back as this issue's pull request on the platform (it may be deleted, closed elsewhere or from another repository); verify the external delivery manually.")
	case read.Closed && !read.Merged:
		// Only closed, never merged — before any generic lookup, so a
		// retargeted closed PR still shows it. The platform has ruled out a
		// merge of this exact PR: the hold states that recorded fact instead
		// of pointing at an external delivery it already excludes. Legacy
		// records without a bound read keep the original generic hold.
		return false, true, s.parkResumeHold(d, "Prior PR "+bound.prID+" is recorded by the platform as closed without a merge; it did not deliver the reviewed candidate. Confirm how to continue.")
	case !read.Merged:
		if preLookup {
			// The bound PR still stands open: nothing delivered externally,
			// the ordinary claim continues.
			return false, false, nil
		}
		// The bound PR still stands while the branch lookup reported a
		// merged or closed record: a replacement PR appeared. Park with
		// the concrete conflict instead of guessing which one delivered.
		return false, true, s.parkResumeHold(d, "Prior PR "+bound.prID+" is still open while the candidate branch reports a merged or closed pull request; the branch PR was likely replaced. Verify externally which PR delivered.")
	}
	// The bound PR is merged. From here the record is decided: every
	// missing fact parks, a full match completes.
	if !complete {
		return false, true, s.parkResumeHold(d, "Prior PR is merged, but no verifiable reviewed delivery evidence is retained (reviewed candidate, baseline and requirement version); confirm the external delivery manually.")
	}
	if len(reasons) > 0 {
		return false, true, s.parkResumeHold(d, "Prior PR is merged, but the recorded review no longer supports it: "+Safe(fmt.Errorf("%s", reasons[0])))
	}
	if rec.Decision != "approve" {
		return false, true, s.parkResumeHold(d, "Prior PR is merged, but the standing recorded review is not an approval; confirm the external delivery manually.")
	}
	// The requirement version the review judged is the only one this merge
	// can settle: an edited issue needs a fresh answer, not a close.
	if digest(i) != h.Digest {
		return false, true, s.parkResumeHold(d, "Prior PR is merged, but the requirement changed after the recorded review (judged "+h.Digest+", current "+digest(i)+"); it does not settle this version.")
	}
	// The merged PR must name the exact reviewed candidate — any other
	// head is a different delivery, whoever merged it.
	if read.Head != h.Head {
		return false, true, s.parkResumeHold(d, "Prior PR is merged with a different commit (merged "+p.Diagnostic(read.Head)+", reviewed "+p.Diagnostic(h.Head)+"); it does not confirm the reviewed candidate.")
	}
	// The platform itself must say the PR targeted the project's target
	// branch: a base SHA alone can be shared across branches.
	if read.BaseBranch == "" {
		return false, true, s.parkResumeHold(d, "Prior PR is merged, but the hosted record names no target branch; the merge destination cannot be verified.")
	}
	if read.BaseBranch != pr.Base {
		return false, true, s.parkResumeHold(d, "Prior PR is merged into branch "+read.BaseBranch+", not the project target "+pr.Base+"; it does not confirm delivery of this issue.")
	}
	// The merge is confirmed only over the merge-result commit the
	// platform itself recorded — never inferred from the PR's base or the
	// reviewed head — and it has to sit in the current target tip's
	// history: squash merges and a target that advanced afterwards both
	// pass this check; a merge into another branch does not.
	if read.MergeCommit == "" {
		return false, true, s.parkResumeHold(d, "Prior PR is merged, but the platform records no merge-result commit for it; where the merge landed cannot be verified.")
	}
	inTarget, err := isAncestorSHA(ctx, pr, read.MergeCommit, base)
	if err != nil {
		return false, false, err
	}
	if !inTarget {
		return false, true, s.parkResumeHold(d, "Prior PR's recorded merge result is outside the project target branch's current history, so it cannot confirm delivery; verify the branch externally.")
	}
	// Every fact verified: rebuild the delivery the merge completed — with
	// the exact reviewed facts and evidence the round kept — and finish
	// through the same post-merge chain (close readback, receipt
	// reconciliation, terminal save) a lane candidate uses. The original
	// CI failure, review history and approvals stay recorded as they were:
	// an externally failed check is never rewritten as passing.
	replacement := &delivery{Issue: i.ID, Policy: policy(pr), Review: rec,
		Summary: h.Summary, Evidence: h.Evidence, IssueTitle: h.Title, IssueBody: h.Body}
	replacement.PR = p.PR{ID: read.ID, Branch: read.Branch, Head: h.Head, Base: read.Base, Merged: true}
	replacement.Summary = "External merge (verified on resume): " + replacement.Summary
	d.Delivery = replacement
	s.auditConfirmed(pr, i, d, "merge", "恢复核对：原 PR "+read.ID+" 已在外部将受审候选（head "+p.Diagnostic(h.Head)+"，合入结果 "+p.Diagnostic(read.MergeCommit)+"）合入目标分支，依据记录的审查结论完成交付")
	if err := s.afterMerge(ctx, pr, i, d); err != nil {
		return false, true, err
	}
	return true, true, nil
}

// parkResumeHold parks the resumed issue on needs_input with one concrete
// missing fact. The save stays with the caller.
func (s *Server) parkResumeHold(d *decision, detail string) error {
	d.Hold = "needs_input"
	d.clearResult()
	d.Detail = detail
	return nil
}

// bindPriorPR binds the paused round to its exact hosted PR reference.
// A retained handoff receipt is authoritative as recorded. A legacy
// handoff binds only through the issue's own audit history: publish
// events that name the reviewed candidate, validated for scope and
// metadata, and the actual hosted-CI pause transition after them. The
// returned stage names the concrete missing fact when nothing binds.
func (s *Server) bindPriorPR(ctx context.Context, pr p.Project, i p.Issue, h *p.Handoff, round int) (bindPriorPRHistory, error) {
	if h.PR != "" {
		return bindPriorPRHistory{prID: h.PR}, nil
	}
	bound, stage, err := s.bindPriorPRFromHistory(ctx, pr, i, h, round)
	if err != nil {
		return bindPriorPRHistory{}, err
	}
	return bindPriorPRHistory{prID: bound, stage: stage}, nil
}

// bindPriorPRFromHistory reads this project-and-issue's delivery audit
// events — never an unscoped log scan — and reconstructs the PR
// reference the reviewed round published, requiring the actual pause
// transition the issue records: the persisted hosted-CI diagnosis binding
// the reviewed candidate, a publish event confirmed for that same
// candidate, then the hosted-CI failure of it after the publish. The cap
// pause itself writes no pause audit event, so none is required — the
// diagnosis and the matching trusted records are the transition.
// Ambiguous or missing evidence refuses the binding.
func (s *Server) bindPriorPRFromHistory(ctx context.Context, pr p.Project, i p.Issue, h *p.Handoff, round int) (string, string, error) {
	// The query is scoped to the project and the issue; the kind narrows
	// the scan to the delivery audit's own records.
	es, err := s.LogsQuery(ctx, p.LogQuery{Project: pr.Name, Issue: i.ID, Kind: deliveryKind})
	if err != nil {
		return "", "", err
	}
	// Valid metadata only: the trusted server writer, the confirmed
	// outcome, this exact project and issue. Events sort chronologically
	// so the pause transition can be inspected in order.
	valid := make([]p.Event, 0, len(es))
	for _, e := range es {
		if e.Project != pr.Name || e.Issue != i.ID || e.Kind != deliveryKind ||
			e.Agent != "server" || e.Role != "server" || e.Audit == nil || e.Audit.Source != "server" {
			continue
		}
		valid = append(valid, e)
	}
	sort.SliceStable(valid, func(a, b int) bool {
		ta, _ := time.Parse(time.RFC3339Nano, valid[a].Time)
		tb, _ := time.Parse(time.RFC3339Nano, valid[b].Time)
		return ta.Before(tb)
	})
	// The persisted CI diagnosis the cap pause itself retained must bind
	// the same candidate the history names: a diagnosis of another head is
	// an ambiguity that never binds.
	if h.CI == nil || h.CI.Head == "" {
		return "", "the paused round keeps no hosted-CI diagnosis binding the reviewed candidate", nil
	}
	if h.CI.Head != h.Head {
		return "", "the retained hosted-CI diagnosis names candidate " + p.Diagnostic(h.CI.Head) + ", not the reviewed " + p.Diagnostic(h.Head), nil
	}
	// The publish confirmations of the exact reviewed candidate. A
	// recorded review round must match the round the history claims.
	prIDs := map[string]bool{}
	var publishedAt time.Time
	for _, e := range valid {
		if e.To != "publish/"+attemptConfirmed || e.Candidate != h.Head || e.Audit.Outcome != attemptConfirmed {
			continue
		}
		if e.ReviewRound != 0 && round != 0 && e.ReviewRound != round {
			continue
		}
		id := publishPRID(e)
		if id == "" {
			continue
		}
		prIDs[id] = true
		if t, err := time.Parse(time.RFC3339Nano, e.Time); err == nil && t.After(publishedAt) {
			publishedAt = t
		}
	}
	switch {
	case len(prIDs) == 0:
		return "", "the audited publish history records no confirmed publish of the reviewed candidate", nil
	case len(prIDs) > 1:
		return "", "the audited publish history names several different pull requests for the same reviewed candidate", nil
	}
	prID := ""
	for id := range prIDs {
		prID = id
	}
	// The actual pause transition: the hosted-CI failure of this exact
	// candidate — the one the persisted diagnosis binds — after its
	// publish. The cap pause itself writes no pause event, so no separate
	// pause record is required; a different pause stage after the failure
	// still refuses.
	failed := false
	var failedAt time.Time
	pausedAfter := ""
	for _, e := range valid {
		t, err := time.Parse(time.RFC3339Nano, e.Time)
		if err != nil || t.Before(publishedAt) {
			continue
		}
		if e.To == "checks/"+attemptFailed && e.Candidate == h.CI.Head && e.Audit.Outcome == attemptFailed {
			failed = true
			failedAt = t
			continue
		}
		if failed && strings.HasSuffix(e.To, "/"+attemptPaused) && !t.Before(failedAt) {
			pausedAfter = e.To
		}
	}
	if !failed {
		return "", "the audited history shows no hosted-CI failure of the reviewed candidate after its publish", nil
	}
	if pausedAfter != "" && pausedAfter != "checks/"+attemptPaused {
		return "", "the audited history shows the round paused at " + pausedAfter + ", not the hosted-CI pause", nil
	}
	return prID, "", nil
}

// publishPRID extracts the hosted PR reference from a publish-confirmed
// audit event's deterministic record text: "发布已确认：PR <id>（head …）".
// An event whose record does not carry the reference yields "".
func publishPRID(e p.Event) string {
	text := e.Text
	if text == "" && e.Audit != nil {
		text = e.Audit.Effect
	}
	i := strings.Index(text, publishConfirmedMark)
	if i < 0 {
		return ""
	}
	rest := text[i+len(publishConfirmedMark):]
	if j := strings.Index(rest, "（"); j > 0 {
		rest = rest[:j]
	}
	rest = strings.TrimSpace(rest)
	if rest == "" || strings.ContainsAny(rest, " \t\n") {
		return ""
	}
	return rest
}
