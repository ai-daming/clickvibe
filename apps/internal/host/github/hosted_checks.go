package github

import (
	"context"
	"slices"
	"strings"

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
	blocked := view.MergeStateStatus == "BLOCKED"
	// A complete report's existing failure/wait verdict stands even if
	// fetching the policy would fail. A truncated report needs every page.
	paged := len(checks) >= 100
	if !paged {
		if err := reportedChecks(checks); err != nil {
			return err
		}
	}
	if len(checks) == 0 && !blocked && !pr.CIRecheck {
		return initialCheckWait()
	}
	// GitHub may show a writable state when it accepts a skip as green or
	// permits the credential to bypass protections. Read the target rules
	// before passing either gate, including an empty recheck.
	required, err := h.branchRequiredChecks(ctx)
	if err != nil {
		return err
	}
	// GitHub's per-entry requiredness distinguishes a same-named report
	// from another App. It also tells us when a skipped job is optional.
	var roll prRollup
	if paged || blocked || len(checks) > 0 && len(required.required) > 0 || slices.ContainsFunc(checks, ghCheck.skipped) {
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
			checks[i].WorkflowName = c.CheckSuite.WorkflowRun.Workflow.Name
		}
		if err := reportedChecks(checks); err != nil {
			return err
		}
	}
	if err := requiredChecks(required, roll); err != nil {
		return err
	}
	// For merge, an existing platform block already prevents the write.
	if approval && len(checks) == 0 && !pr.CIRecheck {
		return initialCheckWait()
	}
	return h.repositoryChecks(ctx, pr.Base, checks)
}

// Read the reviewed base, never a policy edited by the candidate itself.
func (h *Host) repositoryChecks(ctx context.Context, base string, checks []ghCheck) error {
	const path = ".github/required-checks"
	const phase = "read repository checks"
	entry, err := h.git(ctx, phase, "ls-tree", "--name-only", base, "--", path)
	if err != nil || entry == "" {
		return err
	}
	policy, err := h.git(ctx, phase, "show", base+":"+path)
	if err != nil {
		return err
	}
	if strings.TrimSpace(policy) == "" {
		return &failure{phase: phase, cause: "empty " + path}
	}
	for line := range strings.Lines(policy) {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		passed := false
		for _, c := range checks {
			if c.WorkflowName == "" || c.WorkflowName+" / "+c.Name != name {
				continue
			}
			if c.skipped() {
				return &ciStateError{job: name, jobs: []string{name}, state: "interrupted", cause: "required repository check did not succeed (" + c.Conclusion + ")"}
			}
			if c.Status == "COMPLETED" && c.Conclusion == "SUCCESS" {
				passed = true
			}
		}
		if !passed {
			return &ciStateError{job: name, jobs: []string{name}, state: "pending", cause: "required repository check has not succeeded"}
		}
	}
	return nil
}

func initialCheckWait() error {
	return &ciStateError{job: "merge state", state: "pending", cause: "waiting for initial check reports", waitText: "暂未收到 GitHub 检查，稍后复查是否触发 CI"}
}

func (c ghCheck) skipped() bool {
	return c.Status == "COMPLETED" && (c.Conclusion == "SKIPPED" || c.Conclusion == "NEUTRAL")
}
