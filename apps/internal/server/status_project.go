package server

// Read-only project identity and delivery-rule projection for /api/status.
// Both facts come from the same configuration and decision rules that
// govern delivery, never from a second copy of the policy logic.

import (
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// projectApproval projects the effective human-approval rule for a project.
// It reuses the delivery gate's own validators and target-branch matcher:
//   - manual: every change requires approval (project-wide gate);
//   - branch: the target branch matches a protected-branch pattern, so the
//     whole change is gated;
//   - paths: only candidates touching a protected path are gated;
//   - auto: no configured rule gates the project (per-candidate checks and
//     review still apply);
//   - unknown: a rule cannot be validated, so no automatic conclusion is
//     drawn and the configured lists stay visible with the bounded reason.
//
// Configured patterns are returned verbatim in non-null arrays so partial
// knowledge survives a validation failure.
func projectApproval(pr p.Project) approvalView {
	view := approvalView{
		Mode:              "auto",
		ProtectedBranches: patternList(pr.ProtectedBranches),
		ProtectedPaths:    patternList(pr.ProtectedPaths),
	}
	wide, err := branchApprovalRequirement(pr)
	if err != nil {
		view.Mode = "unknown"
		reason := p.Diagnostic("保护分支规则无效：" + err.Error())
		view.Error = &reason
		return view
	}
	switch {
	case pr.Manual:
		view.Mode = "manual"
	case wide:
		view.Mode = "branch"
	case len(pr.ProtectedPaths) > 0:
		if err := validateProtectedPaths(pr); err != nil {
			view.Mode = "unknown"
			reason := p.Diagnostic("保护路径规则无效：" + err.Error())
			view.Error = &reason
			return view
		}
		view.Mode = "paths"
	}
	return view
}

// runtimeCapabilityStatus reads one project's #1085 runtime capability fact
// for /api/status. It returns nil for a project that imposes no resolved
// model requirement — those projects keep the exact old envelope. A failed
// fact read (corrupt or unreadable identity catalog) yields a view with a
// bounded, redacted diagnostic instead of inventing a capability verdict;
// the status read itself never fails because of it.
func (s *Server) runtimeCapabilityStatus(project string) *runtimeCapabilityStatusView {
	fact, err := s.RuntimeCapability(project)
	if err == nil && !fact.Required() {
		return nil
	}
	view := runtimeCapabilityStatusView{RuntimeCapabilityFact: fact}
	if err != nil {
		reason := p.Diagnostic("能力状态不可读：" + Safe(err))
		view.Error = &reason
		view.Runners = []RuntimeCapabilityRunnerFact{}
		view.Requirements = nil
		view.Blocked = false
		view.Signature = ""
	}
	return &view
}

func patternList(patterns []string) []string {
	out := make([]string, len(patterns))
	copy(out, patterns)
	return out
}

// projectRepo returns the safe, verifiable repository identifier: the
// configured owner/name. A project with no configured repo, or an unsafe
// value, yields nil so the response never invents a repository or exposes
// local paths and credentials.
func projectRepo(pr p.Project) *string {
	slug, ok := safeRepoSlug(pr.Repo)
	if !ok {
		return nil
	}
	return &slug
}

// safeRepoSlug accepts exactly the repository identifier shape the console
// displays: owner/name with safe path-segment characters. It rejects local
// paths, URLs, credentials and separators.
func safeRepoSlug(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || s != raw || len(s) > 200 {
		return "", false
	}
	if strings.ContainsAny(s, "\\?#%@: \t\r\n") {
		return "", false
	}
	parts := strings.Split(s, "/")
	if len(parts) != 2 {
		return "", false
	}
	for _, part := range parts {
		if !validRepoPart(part) {
			return "", false
		}
	}
	return s, true
}

func validRepoPart(part string) bool {
	if part == "" || part == "." || part == ".." || len(part) > 100 {
		return false
	}
	for i := 0; i < len(part); i++ {
		c := part[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}
