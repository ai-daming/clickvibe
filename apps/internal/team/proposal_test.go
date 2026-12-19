package team

import (
	"context"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A body correction is proposed through cv_needs_input's optional fields:
// the proposal is recorded on the claim bound to the issue version, and the
// posted question shows the proposed title and body with the explicit
// confirmation note. Ordinary words never authorize the change.
func TestNeedsInputRecordsBodyProposalBeforeAsking(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/proposal"
	lead := fakeModel(t, dir, "lead", "", []string{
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
}

// A plain progress question never records a proposal.
func TestPlainNeedsInputRecordsNoProposal(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/plain"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_needs_input","arguments":{"summary":"测试账号还没有提供"}}`,
	})
	sink := &memSink{repo: repo}
	models := p.Models{Lead: lead, TimeoutSeconds: 30}
	_, err := Run(context.Background(), j, models, dir, sink)
	assertAsked(t, sink, p.Result{}, err, "测试账号还没有提供")
	if len(sink.proposals) != 0 {
		t.Fatalf("a plain question must not propose: %+v", sink.proposals)
	}
}

// The proposal is recorded before the question: a failed record stops the
// run with a bounded cause and posts nothing the proposer could mistake for
// a pending proposal.
func TestProposalRecordFailureStopsBeforeAsking(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/proposal-fail"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_needs_input","arguments":{"summary":"改验收","proposed_body":"new body"}}`,
	})
	sink := &memSink{repo: repo, proposeErr: true}
	models := p.Models{Lead: lead, TimeoutSeconds: 30}
	_, err := Run(context.Background(), j, models, dir, sink)
	if err == nil || !strings.Contains(err.Error(), "propose body") || strings.Contains(err.Error(), "\n") {
		t.Fatalf("run must stop with a bounded propose failure: %v", err)
	}
	if len(sink.comments) != 0 {
		t.Fatalf("no question may be posted without a recorded proposal: %+v", sink.comments)
	}
	if len(sink.proposals) != 0 {
		t.Fatalf("nothing may be recorded: %+v", sink.proposals)
	}
}
