package github

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Check every reported job and commit status, including non-required
// ones. A failed sibling wins over a pending or green entry of any name.
func reportedChecks(checks []ghCheck) error {
	var failed, interrupted, pending []string
	var reason string
	seen := make(map[[2]string]bool)
	for _, c := range checks {
		name, state := c.checkName(), c.verdict()
		key := [2]string{name, state}
		if seen[key] {
			continue
		}
		seen[key] = true
		switch state {
		case "failed":
			failed = append(failed, name)
		case "interrupted":
			interrupted = append(interrupted, name)
			if len(interrupted) == 1 {
				reason = c.Conclusion
			}
		case "pending":
			pending = append(pending, name)
		}
	}
	switch {
	case len(failed) > 0:
		return &ciStateError{job: failed[0], jobs: failed, state: "failed", cause: "completed unsuccessfully"}
	case len(interrupted) > 0:
		return &ciStateError{job: interrupted[0], jobs: interrupted, state: "interrupted", cause: "did not succeed (" + reason + ")"}
	case len(pending) > 0:
		return &ciStateError{job: pending[0], jobs: pending, state: "pending", cause: "is still running"}
	}
	return nil
}

// The merge and pre-approval gates share one check policy. An empty
// first snapshot is not proof that no checks will be scheduled.
func (h *Host) hostedChecks(ctx context.Context, pr protocol.PR, view mergeView, approval bool) error {
	checks := view.StatusCheckRollup
	blocked := approval && view.MergeStateStatus == "BLOCKED"
	// gh pr view can truncate the rollup at a page boundary. Read all
	// pages, verifying the candidate on each. BLOCKED approvals also need
	// GitHub's per-entry requiredness to identify missing requirements.
	var roll prRollup
	if len(checks) >= 100 || blocked {
		if len(checks) < 100 {
			if err := reportedChecks(checks); err != nil {
				return err
			}
		}
		var err error
		roll, err = h.prCheckRollup(ctx, pr)
		if err != nil {
			return err
		}
		if len(roll.checks) < len(checks) {
			return &failure{phase: "read pr required checks", cause: "incomplete status check rollup"}
		}
		checks = make([]ghCheck, len(roll.checks))
		for i, c := range roll.checks {
			checks[i] = c.ghCheck
		}
	}
	if err := reportedChecks(checks); err != nil {
		return err
	}
	if blocked {
		if err := h.missingRequirements(ctx, roll); err != nil {
			return err
		}
	}
	if len(checks) == 0 && !pr.CIRecheck && (approval || view.MergeStateStatus != "BLOCKED") {
		return &ciStateError{job: "merge state", state: "pending", cause: "waiting for initial check reports", waitText: "暂未收到 GitHub 检查，稍后复查是否触发 CI"}
	}
	return nil
}
