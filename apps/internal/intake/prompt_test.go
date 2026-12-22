package intake

import (
	"strings"
	"testing"
)

// The Intake prompt must carry the same default acceptance-environment
// rule as docs/issue-contract.md, so drafts do not turn post-deployment
// real-machine checks into pre-merge blockers or report skipped checks as
// passed.
func TestPromptDefaultAcceptanceEnvironment(t *testing.T) {
	raw := buildPrompt("demo", nil, nil, "请整理成 Issue", nil, issueContract)
	for _, want := range []string{
		"no real-machine acceptance environment by default",
		"PR gate requires only objective evidence that can be self-verified in this environment or CI",
		"post-deployment verification",
		"not as a precondition blocking PR submission",
		"post-deployment verification and residual risk, never as passed",
		"user explicitly requires pre-merge real-machine testing and has provided a usable environment",
		"Verification gaps that the authorized environment can close",
		"do not use the default premise to skip them",
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("prompt missing default acceptance environment rule %q", want)
		}
	}
}
