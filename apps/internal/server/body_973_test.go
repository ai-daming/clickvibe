package server

import (
	"errors"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A rejected-while-applying refusal is a known conflict, but it must not
// read as an obsolete proposal: the same token stays the explicit recovery
// handle for the adopt/read-back confirmation, and the refusal text keeps
// its exact wording.
func TestRejectBodyWhileApplyingKeepsSameTokenRecovery(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "new body")
	id := openProposalID(t, s, pr, j.Issue.ID)

	// The write lands but both the receipt and the first read-back are lost:
	// the proposal stays applying and the outcome is unverified.
	f.loseEdit, f.failGetAfterEdit = true, true
	if err := adopt(t, s, pr, j.Issue.ID, id, "req-adopt-1"); err == nil || !strings.Contains(err.Error(), "未确认") {
		t.Fatalf("an unresolved outcome must refuse: %v", err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Proposal == nil || d.Proposal.Status != "applying" {
		t.Fatalf("the applying state must survive: %+v", d)
	}

	// A reject with the same token is refused as a known conflict that also
	// carries the narrower applying marker — the error text is exactly the
	// refusal reason, with no English sentinel.
	err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID,
		Action: "reject_body", Digest: id, RequestID: "req-rj"})
	if !errors.Is(err, p.ErrBodyApplying) || !errors.Is(err, p.ErrBodyConflict) {
		t.Fatalf("the applying refusal must match both markers: %v", err)
	}
	if err.Error() != "正文修改正在写入，请先核对写入结果再拒绝" {
		t.Fatalf("the refusal text must stay the reason, got %q", err.Error())
	}
	// The refusal is audited with its bounded effect.
	es, e := s.LogsQuery(ctx, p.LogQuery{Project: pr.Name, Issue: j.Issue.ID, Kind: "reject_body", Result: "rejected"})
	if e != nil || len(es) != 1 {
		t.Fatalf("the refused reject must be audited once: %d %+v %v", len(es), es, e)
	}
	if a := es[0].Audit; a == nil || a.Outcome != "rejected" || a.Effect != "提案仍为 applying，正文未变更" {
		t.Fatalf("refusal audit facts: %+v", es[0].Audit)
	}

	// The same token still recovers: the next explicit confirmation reads
	// the landed body back and finishes without a second write.
	f.loseEdit, f.failGetAfterEdit = false, false
	if err := adopt(t, s, pr, j.Issue.ID, id, "req-adopt-2"); err != nil {
		t.Fatalf("same-token recovery must confirm by read-back: %v", err)
	}
	if f.edits != 1 {
		t.Fatalf("recovery must not rewrite: %d writes", f.edits)
	}
	if prop := openProposal(t, s, pr, j.Issue.ID); prop != nil {
		t.Fatalf("proposal must be consumed after recovery: %+v", prop)
	}
}

// Even when the audit write itself permanently fails, the refusal error
// keeps the audit-failure diagnostic and never grows the English sentinel
// text, while still classifying as a deterministic body conflict.
func TestRefuseBodyApplyingKeepsReasonAndAuditDiagnostic(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "new body")
	id := openProposalID(t, s, pr, j.Issue.ID)
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	d.Proposal.Status = "applying"
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}

	// Pre-place a same-ID different-fact audit event so the rejection audit
	// write hits a permanent conflict.
	a := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reject_body", Digest: id, RequestID: "req-audit-fix"}
	seed, e := s.prepareAudit(p.Event{ID: manualAuditID(a, "rejected"), Project: pr.Name,
		Issue: j.Issue.ID, Kind: "reject_body", Time: time.Now().UTC().Format(time.RFC3339Nano),
		Text: "a different pre-existing fact"})
	if e != nil {
		t.Fatal(e)
	}
	if err := s.writeAudit(seed); err != nil {
		t.Fatal(err)
	}

	err := s.Act(ctx, a)
	if !errors.Is(err, p.ErrBodyConflict) || !errors.Is(err, p.ErrBodyApplying) {
		t.Fatalf("the refusal must stay a known body conflict: %v", err)
	}
	if !strings.Contains(err.Error(), "正文修改正在写入") || !strings.Contains(err.Error(), "审计记录失败") {
		t.Fatalf("the reason and the audit diagnostic must both stay visible: %q", err.Error())
	}
	if strings.Contains(err.Error(), "body proposal conflict") {
		t.Fatalf("the English sentinel must not reach the operator: %q", err.Error())
	}
}
