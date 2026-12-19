package connector

import (
	"context"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// proposerConv returns the caller's original intake conversation bound to
// one issue: Kind web (draft confirmation or direct create), never a reused
// topic binding and never an issue-page development chat. Membership in a
// bound topic grants no proposer rights.
// The caller holds e.mu.
func (e *Engine) proposerConv(user, project, issueID string) *conversation {
	for _, c := range e.st.st.Convs {
		if c.Kind == "web" && c.User == user && c.Project == project && c.IssueID == issueID && !c.Reused {
			return c
		}
	}
	return nil
}

// DecideBody performs the original proposer's explicit accept or reject of
// the open body proposal. Only a conversation whose owner created the issue
// through this connector may decide, and the proposal token binds the
// decision to the exact proposal the user saw, so a stale view cannot act on
// a replacement proposed on the same body version. The desk re-checks the
// token inside its own lock at write time.
func (e *Engine) DecideBody(ctx context.Context, user, project, issueID string, accept bool, digest, text string) error {
	project, issueID = strings.TrimSpace(project), strings.TrimSpace(issueID)
	digest = strings.TrimSpace(digest)
	if digest == "" {
		return failStatus(400, "body", "缺少提案对应的版本标识")
	}
	e.mu.Lock()
	if e.proposerConv(user, project, issueID) == nil {
		e.mu.Unlock()
		return failStatus(403, "body", "仅原提出人可以通过该入口确认正文修改")
	}
	e.mu.Unlock()
	it, err := e.desk.Item(ctx, project, issueID)
	if err != nil {
		return causef("desk", e.secrets, err)
	}
	if it.Proposal == nil {
		return failStatus(409, "body", "当前没有待确认的正文修改提案")
	}
	if digest != it.Proposal.ID {
		return failStatus(409, "body", "提案已更新或已处理，请刷新后以最新提案为准")
	}
	action := "reject_body"
	if accept {
		action = "adopt_body"
	}
	// The dedicated entry, not the generic action path: identity and binding
	// were checked here, and the desk re-checks the binding at write time.
	a := protocol.Action{Project: project, Issue: issueID, Action: action, Text: text, Digest: it.Proposal.ID}
	if err := e.desk.Act(ctx, a); err != nil {
		return causef("操作", e.secrets, err)
	}
	return nil
}
