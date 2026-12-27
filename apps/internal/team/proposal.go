package team

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// proposalText renders the Lead's body-change proposal for the public
// comment thread. The before side is the issue's current body — the single
// authoritative copy — so it is referenced, not duplicated.
func proposalText(prop protocol.Proposal) string {
	var b strings.Builder
	fmt.Fprintf(&b, "【正文修改提案 · 待原提出人明确确认】\n提议标题：%s\n提议正文：\n%s\n（以上为修改后的完整标题和正文；修改前正文即工单当前内容。请在 Web 工单或飞书卡片的确认入口中明确接受或拒绝；普通回复不会改动正文。）", prop.Title, prop.Body)
	return b.String()
}

type proposalControl interface {
	PendingProposal(context.Context) (protocol.Proposal, error)
	WithdrawProposal(context.Context, string) error
}

// A reply wakes the Lead without deciding the proposal. Read the current
// record before presenting it, including after a lost withdrawal response.
func (t *team) refreshProposal(ctx context.Context, lead *member) {
	if t.pendingProposal == nil {
		return
	}
	control, ok := t.sink.(proposalControl)
	if !ok || !toolNames(memberTools(t, lead, false))["cv_withdraw_proposal"] {
		t.pendingProposal = nil
		return
	}
	prop, err := control.PendingProposal(ctx)
	if err != nil {
		t.pendingProposal.ID = ""
		t.note("lead", "Could not verify the pending body proposal: "+protocol.Diagnostic(err.Error()))
		return
	}
	if prop.ID == "" {
		t.pendingProposal = nil
		return
	}
	t.pendingProposal = &prop
}

func (t *team) hasPendingProposal() bool {
	return t.pendingProposal != nil && t.pendingProposal.Digest == t.job.Digest
}

func (t *team) withdrawProposal(ctx context.Context) (string, error) {
	control, ok := t.sink.(proposalControl)
	if !ok || !t.hasPendingProposal() || t.pendingProposal.ID == "" {
		return "", errors.New("no verified pending proposal for this Lead")
	}
	if err := control.WithdrawProposal(ctx, t.pendingProposal.ID); err != nil {
		t.pendingProposal.ID = ""
		return "", fmt.Errorf("withdrawal unconfirmed, check the current proposal before retrying: %s", protocol.Diagnostic(err.Error()))
	}
	t.pendingProposal = nil
	return "Proposal withdrawn. Continue with the unchanged Issue.", nil
}
