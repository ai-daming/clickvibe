package team

import (
	"context"
	"testing"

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
