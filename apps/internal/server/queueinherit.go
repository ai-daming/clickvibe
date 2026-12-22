package server

// The merge queue's approval inheritance (#667): a queue-synthesized
// candidate inherits the carried original human approval only under the
// full safety conditions, and every doubt — a missing trace, an unprovable
// binding, a changed protected-path diff, a failed or unreadable git
// comparison — fails closed to a fresh approval. The refusal reason is
// bounded and redacted so the audit keeps a queryable why.

import (
	"context"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// queueApprovalNeed judges whether the synthesized queue candidate still
// needs a fresh human approval, and whether the carried original approval
// may be inherited instead. Inheritance requires every #667 condition: the
// slot carries an approval trace; the trace binds a commit the carried
// candidate actually stands on and the reviewed baseline the carried diffs
// are measured against; and the protected-path diff the human approved —
// measured from the trace's own base and head, the immutable true human
// origin — equals the synthesized candidate's diff on the current baseline,
// scoped to the project's protected paths, or over the whole tree for a
// globally manual project. The pure mechanical synthesis, the unchanged
// requirement, policy and feedback, and the local checks on the new
// baseline are proven by the queue turn's own checks before this runs.
// The returned why is empty when inheritance holds or when no approval is
// needed at all; otherwise it is a bounded, redacted refusal reason.
func queueApprovalNeed(ctx context.Context, pr p.Project, slot *laneSlot, base, head, reviewedDelta, synthedDelta string) (needs bool, inherited *approvalTrace, why string) {
	needs, err := protected(ctx, pr, base, head)
	if err != nil {
		// The protected-path read failed: no proof, no inheritance —
		// fail closed to a fresh approval, keeping the bounded cause.
		return true, nil, "受保护路径核验失败，安全降级为人工审批：" + Safe(err)
	}
	if !needs {
		// The synthesized candidate touches no protected path and the
		// project is not globally manual: no approval is required at all.
		return false, nil, ""
	}
	t := slot.Approval
	if t == nil {
		// A legacy record or an unauthorized park carries no approval
		// evidence: nothing to inherit, fail closed.
		return true, nil, "原候选未携带人工批准凭据（旧记录或未批准），按未批准处理"
	}
	// The trace must bind the chain it travels with: the approved commit is
	// the carried candidate or one of its ancestors, and its baseline is
	// the reviewed baseline the carried candidate's own patch is measured
	// against. Anything else is an unprovable pairing — fail closed.
	anc, err := isAncestorSHA(ctx, pr, t.Head, slot.Head)
	if err != nil || !anc || t.Base != slot.Review.Base {
		return true, nil, "原批准凭据与队列候选的派生链不符，不可沿用"
	}
	originDelta, err := rawTreeDelta(ctx, pr, t.Base, t.Head)
	if err != nil {
		return true, nil, "原批准候选的差异不可读，安全降级为人工审批：" + Safe(err)
	}
	if pr.Manual {
		// A globally manual project: the whole business change must be
		// exactly the approved one, no new work beyond the baseline merge.
		if synthedDelta != originDelta {
			return true, nil, "业务改动与原批准候选不一致，需重新人工审批"
		}
	} else {
		// Scoped proof: only the protected-path entries must match, byte
		// for byte, between the approved origin and the synthesized head.
		if scopedTreeDelta(pr, synthedDelta) != scopedTreeDelta(pr, originDelta) {
			return true, nil, "受保护路径差异与原批准候选不一致，需重新人工审批"
		}
	}
	return true, t, ""
}

// scopedTreeDelta filters a raw tree delta to the project's protected
// paths, keeping each entry's full metadata so equality stays byte-exact.
func scopedTreeDelta(pr p.Project, delta string) string {
	fields := strings.Split(delta, "\x00")
	kept := make([]string, 0, len(fields))
	for i := 0; i+1 < len(fields); i += 2 {
		if hit, _ := protectedPathHit(pr, fields[i+1]); hit {
			kept = append(kept, fields[i], fields[i+1])
		}
	}
	return strings.Join(kept, "\x00")
}
