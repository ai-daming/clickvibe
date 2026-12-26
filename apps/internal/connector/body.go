package connector

import (
	"context"
	"errors"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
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
	return e.DecideBodyWithRequest(ctx, user, project, issueID, accept, digest, text, "")
}

// DecideBodyWithRequest is DecideBody carrying the Web entry's request
// correlation id so the Server audit can tie the decision and its refusals
// to one manual operation.
func (e *Engine) DecideBodyWithRequest(ctx context.Context, user, project, issueID string, accept bool, digest, text, requestID string) error {
	return e.decideBodyEntry(ctx, user, false, project, issueID, accept, digest, text, requestID)
}

// DecideBodyManaged is DecideBodyWithRequest for a caller the Server
// authenticated with its own management credentials. Such a certified admin
// may decide the open proposal of any issue — Feishu-created, Web-created,
// or an existing issue with no original Web session — without the original
// proposer's conversation binding. Everything else is unchanged: the
// decision still binds to the exact proposal token, and the desk re-checks
// version and race rules inside its own lock at write time. The managed
// authority is never inferred from the request itself; it arrives only
// through the Server-stamped context identity.
func (e *Engine) DecideBodyManaged(ctx context.Context, user, project, issueID string, accept bool, digest, text, requestID string) error {
	return e.decideBodyEntry(ctx, user, true, project, issueID, accept, digest, text, requestID)
}

func (e *Engine) decideBodyEntry(ctx context.Context, user string, managed bool, project, issueID string, accept bool, digest, text, requestID string) error {
	project, issueID = strings.TrimSpace(project), strings.TrimSpace(issueID)
	digest = strings.TrimSpace(digest)
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		requestID = newManualRequestID()
	}
	action := "reject_body"
	if accept {
		action = "adopt_body"
	}
	a := protocol.Action{Project: project, Issue: issueID, Action: action, Text: text, Digest: digest,
		RequestID: requestID, Source: "web", Actor: user}
	auditReject := func(reason, effect string) {
		e.recordManualAudit(ctx, manualAuditEvent(a, "rejected", reason, effect))
	}
	if digest == "" {
		auditReject("缺少提案对应的版本标识", "未执行")
		return failStatus(400, "body", "缺少提案对应的版本标识")
	}
	e.mu.Lock()
	// A Server-certified admin decides through the management authority; any
	// other Web identity still needs the original proposer binding.
	if !managed && e.proposerConv(user, project, issueID) == nil {
		e.mu.Unlock()
		auditReject("仅原提出人可以通过该入口确认正文修改", "权限校验未通过，未执行")
		return failStatus(403, "body", "仅原提出人可以通过该入口确认正文修改")
	}
	e.mu.Unlock()
	it, err := e.desk.Item(ctx, project, issueID)
	if err != nil {
		return causef("desk", e.secrets, err)
	}
	if it.Proposal == nil {
		auditReject("当前没有待确认的正文修改提案", "当前没有待确认提案")
		return failStatus(409, "body", "当前没有待确认的正文修改提案")
	}
	if digest != it.Proposal.ID {
		auditReject("提案已更新或已处理，请刷新后以最新提案为准", "当前提案 "+it.Proposal.ID)
		return failStatus(409, "body", "提案已更新或已处理，请刷新后以最新提案为准")
	}
	a.Digest = it.Proposal.ID
	// The dedicated entry, not the generic action path: identity and binding
	// were checked here, and the desk re-checks the binding at write time.
	if err := e.desk.Act(ctx, a); err != nil {
		// A deterministic write-time refusal is a fact the Server knows: the
		// proposal was already handled or replaced while this entry acted on
		// the token it saw. It maps to 409 so the console refreshes and
		// re-decides; the refusal is audited server-side and never reported
		// as an uncertain write. Genuinely unresolved outcomes stay unknown.
		// An applying refusal keeps its own phase: the same token must stay
		// usable for the explicit adopt/read-back recovery, so the console
		// must not treat it as an obsolete proposal.
		if errors.Is(err, protocol.ErrBodyConflict) {
			phase := "body"
			if errors.Is(err, protocol.ErrBodyApplying) {
				phase = "body-applying"
			}
			return failStatus(409, phase, dialog.ErrMessage(err, e.secrets))
		}
		return causef("操作", e.secrets, err)
	}
	return nil
}
