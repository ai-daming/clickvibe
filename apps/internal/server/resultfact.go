package server

import (
	"context"
	"fmt"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// verifiedLeadQuestion returns the text of the Lead comment bound to one
// waiting instance. A missing or unmatched identity yields no question:
// natural-language text never stands in for a verified wait-bound ask.
func verifiedLeadQuestion(cs []p.Comment, waitID string) string {
	if waitID == "" {
		return ""
	}
	for _, c := range cs {
		if c.Role == "lead" && c.RequestID == waitID {
			return c.Text
		}
	}
	return ""
}

// clearResult drops a stored result fact and its auxiliary capture mark
// whenever a transition rewrites the hold that fact described.
func (d *decision) clearResult() {
	d.Result = nil
	d.ResultQuestionWait = false
}

// resultFact records a finished run's verified execution result (#876). A
// wait identity is filled only when the run verifiably ended on a concrete
// ask: the open proposal's waiting instance or an active Lead question the
// run was stopped on. The question text is taken only from the matching
// verified Lead comment; failed or no-change results carry no question.
func resultFact(kind p.ResultKind, detail, waitID string, comments []p.Comment) *p.ResultFact {
	f := &p.ResultFact{Kind: kind, Detail: detail}
	if kind == p.ResultNeedsInput && waitID != "" {
		f.WaitID = waitID
		f.Question = verifiedLeadQuestion(comments, waitID)
	}
	return f
}

// proposalWaitID names the verified waiting instance of a needs_input hold:
// the ask an open proposal's wait is bound to. An empty result means no
// current wait identity — distinct from a missing field.
func proposalWaitID(d *decision) string {
	if d.Hold == "needs_input" && d.Proposal != nil && d.Proposal.Status == "" && d.Proposal.Waiting && d.Proposal.Question != "" {
		return d.Proposal.Question
	}
	return ""
}

// storedResultCurrent binds a stored fact to the exact hold that wrote it:
// finish records Detail as "<kind>: <summary>" together with Result, so a
// later hold that rewrote Detail cannot expose the earlier outcome as its
// own. Historical records without Result use the legacy derivation below.
func storedResultCurrent(d *decision) bool {
	f := d.Result
	return d.Hold == "needs_input" && f != nil && d.Detail == string(f.Kind)+": "+f.Detail
}

// resultWaitID names the verified current waiting instance of a needs_input
// hold. A live proposal ask is authoritative; otherwise a stored needs_input
// fact bound to this hold may carry the Lead question it stopped on.
func resultWaitID(d *decision) string {
	if d.Hold != "needs_input" {
		return ""
	}
	if w := proposalWaitID(d); w != "" {
		return w
	}
	return persistedQuestionWaitID(d)
}

// persistedQuestionWaitID names the verified persisted ordinary Lead
// question of a needs_input hold: a stored fact bound to this hold whose
// wait identity the finish proved to be the active ask. An open body
// proposal's ask and its auto-wait flag are deliberately excluded: the
// proposal is decided through its own body decision, never by a clicked
// option, so an option answer must never bind to that wait identity.
func persistedQuestionWaitID(d *decision) string {
	if d.Hold != "needs_input" {
		return ""
	}
	if storedResultCurrent(d) && d.Result.Kind == p.ResultNeedsInput && d.Result.WaitID != "" && d.ResultQuestionWait {
		return d.Result.WaitID
	}
	return ""
}

// itemResult renders the stored structured result fact for display. A
// stored fact is exposed only while its hold still owns the detail it was
// stored with, and a needs_input wait identity is re-verified against the
// current wait: once the proposal was decided or replaced, the stale
// identity and question are dropped and the verified kind and detail remain.
// A legacy record without a stored fact derives its kind from the prefixed
// detail line the old finish path wrote; a legacy waiting proposal recovers
// its verified wait identity from the live proposal ask.
func itemResult(d *decision) *p.ResultFact {
	if d.Result != nil {
		if !storedResultCurrent(d) {
			return nil
		}
		f := *d.Result
		f.Detail = p.Diagnostic(f.Detail)
		if f.Kind == p.ResultNeedsInput {
			if f.WaitID == "" || f.WaitID != resultWaitID(d) {
				f.WaitID = ""
				f.Question = ""
			}
		} else {
			f.Question = ""
		}
		return &f
	}
	if d.Hold != "needs_input" {
		return nil
	}
	for _, k := range []p.ResultKind{p.ResultFailed, p.ResultNeedsInput, p.ResultNoChanges} {
		prefix := string(k) + ": "
		if rest, ok := strings.CutPrefix(d.Detail, prefix); ok {
			f := &p.ResultFact{Kind: k, Detail: p.Diagnostic(rest)}
			if k == p.ResultNeedsInput {
				f.WaitID = proposalWaitID(d)
			}
			return f
		}
	}
	return nil
}

// resolveItemQuestion fills a needs_input fact's question only from the
// issue's verified Lead comment bound to its current wait. A read failure or
// missing/replaced comment leaves the question empty rather than presenting
// stale text as the live question; a non-question fact never carries one.
func (s *Server) resolveItemQuestion(ctx context.Context, project string, it *p.Item) {
	if it.Result == nil || it.Result.Kind != p.ResultNeedsInput {
		return
	}
	if it.Result.WaitID == "" {
		it.Result.Question = ""
		return
	}
	h := s.hosts[project]
	if h == nil {
		it.Result.Question = ""
		return
	}
	cs, err := h.Comments(ctx, it.Issue.ID)
	if err != nil {
		it.Result.Question = ""
		return
	}
	it.Result.Question = verifiedLeadQuestion(cs, it.Result.WaitID)
}

// currentWaitID names the waiting instance a caller's expected_wait_id must
// match: a needs_input hold's verified wait identity, otherwise the running
// Lead's verified question (the same identity Item exposes as QuestionID).
// An empty result means no current wait identity — distinct from a missing
// field.
func (s *Server) currentWaitID(pr p.Project, id string, d *decision) string {
	if w := resultWaitID(d); w != "" {
		return w
	}
	if _, started, q := s.ownership(pr.Name, id); started && q != "" {
		return q
	}
	return ""
}

// checkWaitIdentity binds an action carrying expected_wait_id to the
// waiting instance the caller saw (#876). A replaced or unverifiable
// identity refuses the action before any external effect: an explicit empty
// identity never becomes permission to act on a live wait whose replacement
// the caller could not verify. A nil expectation keeps existing behavior
// unchanged; historical waiting proposals expose their verified current ask
// on the item so fresh callers bind it explicitly.
func (s *Server) checkWaitIdentity(a p.Action, pr p.Project, id string, d *decision) error {
	want := *a.ExpectedWaitID
	cur := s.currentWaitID(pr, id, d)
	if want == cur {
		return nil
	}
	if cur == "" {
		return s.refuseEffect(a, "当前没有可核实的待答复问题，工单状态可能已变化，请刷新后重试",
			"expected_wait_id 无法核实：当前无等待身份")
	}
	return s.refuseEffect(a, "问题已更新或已处理，请刷新后以最新问题为准",
		"当前等待身份 "+cur)
}

// checkCommentWaitIdentity binds a user comment carrying expected_wait_id
// (the web talk path reaches Server.Comment as an issue comment, #876) to
// the waiting instance the caller saw, with the same refusal semantics as
// the Action guard. A plain comment carries no auditable Action, so the
// refusal states the verifiable fact directly instead of an audit event.
func (s *Server) checkCommentWaitIdentity(c *p.Comment, pr p.Project, id string, d *decision) error {
	want := *c.ExpectedWaitID
	cur := s.currentWaitID(pr, id, d)
	if want == cur {
		return nil
	}
	// The refusal is a locally decidable conflict (nothing was written), so
	// it carries the reply-guard sentinel: transports distinguish the stale
	// 409 from a 503 unknown outcome and the caller refreshes instead of
	// blindly retrying.
	if cur == "" {
		return fmt.Errorf("%w（当前没有可核实的待答复问题，工单状态可能已变化，请刷新后重试）", p.ErrReplyConflict)
	}
	return fmt.Errorf("%w（问题已更新或已处理，请刷新后以最新问题为准，当前等待身份 %s）", p.ErrReplyConflict, cur)
}
