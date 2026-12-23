package server

import (
	"context"
	"errors"
	"fmt"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type humanApproval struct {
	Project string        `json:"project"`
	Trace   approvalTrace `json:"trace"`
	// The exact changed entries selected by the protected-path policy at
	// approval time. JSON encodes the bytes losslessly, including Git
	// paths with non-UTF-8 bytes. The evidence survives Git pruning.
	ProtectedDelta []byte `json:"protected_delta"`
}

type approvalJudgment struct {
	NeedsApproval bool
	Inherited     *approvalTrace
	Reason        string
}

// recordHumanApproval is called under the issue lock after accepting an
// authenticated human action for the current delivery. The caller saves the
// decision with the approval before delivery can replace it. A receipt that
// cannot prove its scope is omitted and the error is available for audit.
// Whole-change approvals continue to travel on their existing queue chain.
func recordHumanApproval(ctx context.Context, pr p.Project, d *decision, a p.Action) error {
	x := d.Delivery
	if a.Action != "approve" || x == nil || d.Hold != "approval" ||
		a.Project != pr.Name || a.Issue == "" || a.Issue != x.Issue || a.Head == "" || a.Head != x.PR.Head ||
		(a.Base != "" && a.Base != x.PR.Base) {
		return errors.New("批准与当前待审候选不符")
	}
	if x.Policy != policy(pr) {
		return errors.New("待审候选的交付策略已变更，无法确认批准范围")
	}
	trace := approvalTrace{
		Head: a.Head, Base: x.PR.Base, Source: a.Source,
		Actor: a.Actor, RequestID: a.RequestID, MessageID: a.MessageID,
	}
	if !validApprovalTraceCredentials(&trace) {
		return errors.New("批准审计凭据不符合渠道契约")
	}
	wide, err := branchApprovalRequirement(pr)
	if err != nil {
		return fmt.Errorf("批准范围核验失败：%s", Safe(err))
	}
	if wide || len(pr.ProtectedPaths) == 0 {
		return nil
	}
	if err := verify(ctx, pr, trace.Head, trace.Base); err != nil {
		return fmt.Errorf("批准候选核验失败：%s", Safe(err))
	}
	delta, err := candidateProtectedDelta(ctx, pr, trace.Base, trace.Head)
	if err != nil {
		return fmt.Errorf("批准范围核验失败：%s", Safe(err))
	}
	if delta == "" {
		return nil
	}
	for _, prior := range d.HumanApprovals {
		if string(prior.ProtectedDelta) == delta && validHumanApproval(pr.Name, prior) {
			return nil
		}
	}
	d.HumanApprovals = append(d.HumanApprovals, humanApproval{Project: pr.Name, Trace: trace, ProtectedDelta: []byte(delta)})
	return nil
}

// judgeHumanApproval takes the decision loaded for this project and issue
// and the current policy, with pr.Path set to the Git repository that can
// read the candidate. Pass d.Lane as queue only after the existing pure
// synthesis, policy, requirement, feedback and local-check proofs succeed.
// The judgment supplies only the human gate outcome. Callers still apply
// independent review, local checks, hosted CI and merge reconciliation.
func judgeHumanApproval(ctx context.Context, pr p.Project, d *decision, base, head string, queue *laneSlot) approvalJudgment {
	wide, err := branchApprovalRequirement(pr)
	if err != nil {
		return approvalRequired("审批策略核验失败：" + Safe(err))
	}
	if wide {
		if queue == nil || queue != d.Lane {
			return approvalRequired("当前策略要求对整份业务改动进行人工审批")
		}
		delta, err := rawTreeDelta(ctx, pr, base, head)
		if err != nil {
			return approvalRequired("整份业务改动核验失败：" + Safe(err))
		}
		// The caller has proved the reviewed and synthesized deltas equal.
		inherited, why := inheritWholeQueueApproval(ctx, pr, queue, delta)
		if inherited == nil {
			return approvalRequired(why)
		}
		return approvalJudgment{Inherited: inherited}
	}

	delta, err := candidateProtectedDelta(ctx, pr, base, head)
	if err != nil {
		return approvalRequired("受保护路径核验失败：" + Safe(err))
	}
	if delta == "" {
		return approvalJudgment{}
	}
	proven := false
	for i := range d.HumanApprovals {
		prior := &d.HumanApprovals[i]
		if !validHumanApproval(pr.Name, *prior) {
			continue
		}
		proven = true
		if string(prior.ProtectedDelta) == delta {
			return approvalJudgment{Inherited: &prior.Trace}
		}
	}
	if !proven {
		return approvalRequired("缺少可核验的原人工批准凭据或保护范围，需重新人工审批")
	}
	return approvalRequired("受保护路径差异与原批准范围不一致，需重新人工审批")
}

func approvalRequired(reason string) approvalJudgment {
	return approvalJudgment{NeedsApproval: true, Reason: p.Diagnostic(reason)}
}

func validHumanApproval(project string, prior humanApproval) bool {
	t := &prior.Trace
	return prior.Project == project && len(prior.ProtectedDelta) != 0 && t.Head != t.Base &&
		validCandidateRevision(t.Head) && validCandidateRevision(t.Base) &&
		validApprovalTraceCredentials(t)
}

func candidateProtectedDelta(ctx context.Context, pr p.Project, base, head string) (string, error) {
	if len(pr.ProtectedPaths) == 0 {
		return "", nil
	}
	if !validCandidateRevision(base) || !validCandidateRevision(head) {
		return "", errors.New("候选提交或基线无效")
	}
	delta, err := rawTreeDelta(ctx, pr, base, head)
	if err != nil {
		return "", err
	}
	return scopedTreeDelta(pr, delta)
}
