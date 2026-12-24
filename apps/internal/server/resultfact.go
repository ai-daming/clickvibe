package server

import (
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// resultFact records a finished run's verified execution result (#876). A
// wait identity is filled only when the run verifiably ended on the ask
// that carries an open proposal: Kind alone never proves a concrete
// question exists, and failed or no-change results carry no question at
// all.
func resultFact(d *decision, kind p.ResultKind, detail string) *p.ResultFact {
	f := &p.ResultFact{Kind: kind, Detail: detail}
	if wait := proposalWaitID(d); wait != "" && kind == p.ResultNeedsInput {
		f.WaitID = wait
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

// itemResult renders the stored structured result fact for display. A
// stored identity is re-verified against the current proposal wait: once
// the proposal was decided or replaced, the stale identity is dropped and
// the verified kind and detail remain. A legacy record without a stored
// fact derives its kind from the prefixed detail line the old finish path
// wrote.
func itemResult(d *decision) *p.ResultFact {
	if d.Result != nil {
		f := *d.Result
		if f.Kind == p.ResultNeedsInput && f.WaitID != "" && f.WaitID != proposalWaitID(d) {
			f.WaitID = ""
		}
		return &f
	}
	if d.Hold != "needs_input" {
		return nil
	}
	for _, k := range []p.ResultKind{p.ResultFailed, p.ResultNeedsInput, p.ResultNoChanges} {
		prefix := string(k) + ": "
		if rest, ok := strings.CutPrefix(d.Detail, prefix); ok {
			return &p.ResultFact{Kind: k, Detail: rest}
		}
	}
	return nil
}

// currentWaitID names the waiting instance a caller's expected_wait_id must
// match: a needs_input hold's verified proposal ask, otherwise the running
// Lead's verified question (the same identity Item exposes as QuestionID).
// An empty result means no current wait identity — distinct from a missing
// field.
func (s *Server) currentWaitID(pr p.Project, id string, d *decision) string {
	if w := proposalWaitID(d); w != "" {
		return w
	}
	if _, started, q := s.ownership(pr.Name, id); started && q != "" {
		return q
	}
	return ""
}

// checkWaitIdentity binds an action carrying expected_wait_id to the
// waiting instance the caller saw (#876). A replaced or unverifiable
// identity refuses the action before any external effect; a nil expectation
// keeps the existing behavior unchanged.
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
