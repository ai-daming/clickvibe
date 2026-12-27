package team

import (
	"context"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A body correction is proposed through cv_needs_input's optional fields:
// the proposal is recorded on the claim bound to the issue version, and the
// posted question shows the proposed title and body with the explicit
// confirmation note. Ordinary words never authorize the change.
func TestNeedsInputRecordsBodyProposalBeforeAsking(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/proposal"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_needs_input","arguments":{"summary":"验收标准需要修正","proposed_title":"修正后的验收","proposed_body":"## Acceptance Criteria\n- [ ] 修复登录超时"}}`,
	})
	sink := &memSink{repo: repo}
	models := p.Models{Lead: lead, TimeoutSeconds: 30}
	_, err := Run(context.Background(), j, models, dir, sink)
	assertAsked(t, sink, p.Result{}, err, "验收标准需要修正\n\n【正文修改提案 · 待原提出人明确确认】\n提议标题：修正后的验收\n提议正文：\n## Acceptance Criteria\n- [ ] 修复登录超时\n（以上为修改后的完整标题和正文；修改前正文即工单当前内容。请在 Web 工单或飞书卡片的确认入口中明确接受或拒绝；普通回复不会改动正文。）")
	if len(sink.proposals) != 1 {
		t.Fatalf("expected exactly one recorded proposal: %+v", sink.proposals)
	}
	prop := sink.proposals[0]
	if prop.Digest != j.Digest || prop.Title != "修正后的验收" || prop.Body != "## Acceptance Criteria\n- [ ] 修复登录超时" || prop.Reason != "验收标准需要修正" {
		t.Fatalf("proposal must be bound to the claimed version: %+v", prop)
	}
	if len(sink.comments) != 1 || prop.QuestionID == "" || prop.QuestionID != sink.comments[0].RequestID {
		t.Fatalf("proposal must carry the exact ask identity before posting it: proposal=%+v comments=%+v", prop, sink.comments)
	}
}

type withdrawalSink struct {
	*feedbackSink
	pending  p.Proposal
	attempts int
	lost     bool
}

func (s *withdrawalSink) PendingProposal(context.Context) (p.Proposal, error) { return s.pending, nil }
func (s *withdrawalSink) WithdrawProposal(_ context.Context, id string) error {
	s.attempts++
	if id != s.pending.ID {
		return context.Canceled
	}
	s.pending = p.Proposal{}
	if s.lost {
		return context.DeadlineExceeded
	}
	return nil
}

func TestLeadWithdrawProposalTool(t *testing.T) {
	sink := &withdrawalSink{feedbackSink: &feedbackSink{memSink: &memSink{}}, pending: p.Proposal{ID: "seen", Title: "work", Body: "manual"}}
	for _, role := range []string{"dev", "rev", "lead"} {
		tm, s := boardSession(t, sink, role)
		prop := sink.pending
		tm.pendingProposal = &prop
		_, err := s.invoke("cv_withdraw_proposal", []byte("{}"))
		if role != "lead" {
			if err == nil || sink.attempts != 0 {
				t.Fatal("non-Lead withdrew proposal")
			}
			continue
		}
		if err != nil || tm.pendingProposal != nil || sink.attempts != 1 || s.next.Action != "" {
			t.Fatalf("withdrawal should continue this turn: %v", err)
		}
	}
}

func TestLeadWithdrawProposalAfterReply(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/withdraw"
	j.Digest = p.Digest(j.Issue)
	lead := fakeModelIn(t, bin, "lead", `if [ "$n" = 4 ]; then
 grep -q 'keep both changes' "$d.in-2.md" || exit 14
 grep -q 'Pending body proposal' "$d.in-2.md" || exit 15
 curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_withdraw_proposal","arguments":{}}}' "$CLICKVIBE_MCP" | grep -q 'Proposal withdrawn' || exit 16
fi`, []string{
		`{"name":"cv_needs_input","arguments":{"summary":"Drop one?","proposed_title":"work","proposed_body":"drop one"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"keep both changes"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_review","arguments":{"carry":true}}`,
	})
	worker := fakeModelIn(t, bin, "worker", "echo both > result.txt", []string{`{"name":"cv_done","arguments":{"summary":"kept both"}}`})
	reviewer := fakeModelIn(t, bin, "review", "test -f result.txt || exit 17", []string{`{"name":"cv_approve","arguments":{"summary":"both present"}}`})
	sink := &withdrawalSink{feedbackSink: &feedbackSink{memSink: &memSink{repo: repo}}, pending: p.Proposal{ID: "seen", Digest: j.Digest, Title: "work", Body: "drop one"}}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	r, err := Run(ctx, j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer}, dir, sink)
	if err != nil || r.Status != "ready" || len(sink.comments) != 2 || sink.attempts != 1 || sink.pending.ID != "" || len(sink.proposals) != 1 || modelTurns(sink.memSink, "review") != 1 {
		t.Fatalf("status=%s comments=%v attempts=%d err=%v", r.Status, sink.comments, sink.attempts, err)
	}
}

func TestLeadWithdrawProposalLostResponse(t *testing.T) {
	sink := &withdrawalSink{feedbackSink: &feedbackSink{memSink: &memSink{}}, pending: p.Proposal{ID: "seen", Title: "work"}, lost: true}
	tm, s := boardSession(t, sink, "lead")
	prop := sink.pending
	tm.pendingProposal = &prop
	if _, err := tm.withdrawProposal(t.Context()); err == nil {
		t.Fatal("lost receipt reported success")
	}
	if _, err := tm.withdrawProposal(t.Context()); err == nil || sink.attempts != 1 || !tm.hasPendingProposal() {
		t.Fatal("retried without checking Server state")
	}
	tm.refreshProposal(t.Context(), s.me)
	if tm.hasPendingProposal() || sink.attempts != 1 {
		t.Fatal("did not reconcile by reading")
	}
}
