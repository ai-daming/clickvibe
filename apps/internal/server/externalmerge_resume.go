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

import (
	"context"
	"fmt"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// resumeExternalMerge verifies, from the actual resume/claim entry, that
// the hosted platform's merged PR names the exact reviewed candidate and
// sits in the project target branch's history, with the reviewed
// requirement version unchanged and the recorded approval still standing.
// It returns true when the delivery was completed (the close chain ran);
// false with d.Detail naming the concrete missing fact means the issue
// stays open for the human. A transient read failure returns an error and
// never decides.
func (s *Server) resumeExternalMerge(ctx context.Context, pr p.Project, i p.Issue, d *decision, old p.PR, base string) (bool, error) {
	h := d.Handoff
	if h == nil || h.Head == "" || h.Base == "" || h.Digest == "" || h.Decision != "approve" {
		d.Hold = "needs_input"
		d.clearResult()
		d.Detail = "Prior PR is merged, but no verifiable reviewed delivery evidence is retained (reviewed candidate, baseline and requirement version); confirm the external delivery manually."
		return false, nil
	}
	// The recorded history still has to support this exact round: a
	// superseded approval can never complete a delivery.
	rec, reasons := p.DeliveryReadiness(d.Rounds, h.Head, h.Base, h.Digest)
	if len(reasons) > 0 {
		d.Hold = "needs_input"
		d.clearResult()
		d.Detail = "Prior PR is merged, but the recorded review no longer supports it: " + Safe(fmt.Errorf("%s", reasons[0]))
		return false, nil
	}
	if rec.Decision != "approve" {
		d.Hold = "needs_input"
		d.clearResult()
		d.Detail = "Prior PR is merged, but the standing recorded review is not an approval; confirm the external delivery manually."
		return false, nil
	}
	// The requirement version the review judged is the only one this merge
	// can settle: an edited issue needs a fresh answer, not a close.
	if digest(i) != h.Digest {
		d.Hold = "needs_input"
		d.clearResult()
		d.Detail = "Prior PR is merged, but the requirement changed after the recorded review (judged " + h.Digest + ", current " + digest(i) + "); it does not settle this version."
		return false, nil
	}
	// The merged PR must name the exact reviewed candidate — any other
	// head is a different delivery, whoever merged it.
	if old.Head != h.Head {
		d.Hold = "needs_input"
		d.clearResult()
		d.Detail = "Prior PR is merged with a different commit (merged " + p.Diagnostic(old.Head) + ", reviewed " + p.Diagnostic(h.Head) + "); it does not confirm the reviewed candidate."
		return false, nil
	}
	// The merge must sit in the actual hosted target's history: a base SHA
	// alone can be shared across branches, so both the PR's recorded base
	// and the candidate itself have to descend into the current tip.
	if old.Base == "" {
		d.Hold = "needs_input"
		d.clearResult()
		d.Detail = "Prior PR is merged, but the hosted record names no base commit; the target branch cannot be verified."
		return false, nil
	}
	inTarget, err := isAncestorSHA(ctx, pr, old.Base, base)
	if err != nil {
		return false, err
	}
	if !inTarget {
		d.Hold = "needs_input"
		d.clearResult()
		d.Detail = "Prior PR is merged outside the project target branch's history, so it cannot confirm delivery; verify the branch externally."
		return false, nil
	}
	// Every fact verified: rebuild the delivery the merge completed — with
	// the exact reviewed facts and evidence the round kept — and finish
	// through the same post-merge chain (close readback, receipt
	// reconciliation, terminal save) a lane candidate uses. The original
	// CI failure, review history and approvals stay recorded as they were:
	// an externally failed check is never rewritten as passing.
	replacement := &delivery{Issue: i.ID, Policy: policy(pr), Review: rec,
		Summary: h.Summary, Evidence: h.Evidence, IssueTitle: h.Title, IssueBody: h.Body}
	replacement.PR = p.PR{ID: old.ID, Branch: old.Branch, Head: h.Head, Base: old.Base, Merged: true}
	replacement.Summary = "External merge (verified on resume): " + replacement.Summary
	d.Delivery = replacement
	s.auditConfirmed(pr, i, d, "merge", "恢复核对：原 PR "+old.ID+" 已在外部将受审候选（head "+p.Diagnostic(h.Head)+"）合入目标分支，依据记录的审查结论完成交付")
	if err := s.afterMerge(ctx, pr, i, d); err != nil {
		return false, err
	}
	return true, nil
}
