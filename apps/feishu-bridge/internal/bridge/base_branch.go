package bridge

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
)

const branchDisplayBudget = 120

// validTaskTarget screens display data locally. The daemon owns validation,
// remote existence checks and binding.
func validTaskTarget(branch string) bool {
	if branch == "" || branch == "@" || !utf8.ValidString(branch) || strings.HasPrefix(branch, "-") ||
		strings.HasPrefix(strings.ToLower(branch), "refs/") || strings.HasSuffix(branch, ".") ||
		strings.Contains(branch, "..") || strings.Contains(branch, "@{") ||
		strings.ContainsAny(branch, "~^:?*[\\") ||
		strings.ContainsFunc(branch, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
		}) {
		return false
	}
	for part := range strings.SplitSeq(branch, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

func (s *Service) taskBranchHighlight(task daemonclient.Task) string {
	branch, label := string(task.EffectiveBaseBranch), "🎯 非默认目标分支"
	if !task.HasBranchBinding() {
		branch, label = string(task.BaseBranch), "🎯 声明的非默认目标分支（待验证）"
	}
	defaultBranch := string(task.DefaultBaseBranch)
	if branch == defaultBranch || !validTaskTarget(defaultBranch) || !validTaskTarget(branch) {
		return ""
	}
	return label + "：" + s.recoveryDiagnostic(branch, branchDisplayBudget)
}

// The daemon redacts the protected target before storing the current approval
// reason. Preserve that evidence even for legacy tasks without branch fields.
func (s *Service) protectedApprovalTarget(attention daemonclient.Attention) string {
	branch := attention.ExternalRefs["protected_branch"]
	check := strings.ReplaceAll(branch, "[REDACTED]", "redacted")
	// The daemon's diagnostic summarizer may append "..." to a long name.
	if !validTaskTarget(strings.TrimSuffix(check, "...")) {
		return ""
	}
	return s.recoveryDiagnostic(branch, branchDisplayBudget)
}
