package team

import (
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestReviewerExecutionFactsPrompt keeps the Reviewer's role instructions
// (#824) aligned with the execution-observation contract: platform, version,
// entry and result come from evidence; compile targets, dispatch machines and
// model self-descriptions never prove the executing host; cross-compilation
// is not a host run and remote execution does not inherit the caller's
// platform. #805-style temporary replacements must show original, replaced
// and untested segments, and declared scope stays separate from original
// execution records.
func TestReviewerExecutionFactsPrompt(t *testing.T) {
	t.Parallel()
	text := memberInstructions(&team{}, &member{id: "review", role: "reviewer"})
	for _, want := range []string{
		"through which entry",
		"declared compile target",
		"never proves the executing host",
		"cross-compilation is not a host run",
		"remote execution does not inherit the caller's platform",
		"ran the original implementation",
		"remain untested",
		"declared acceptance scope separately from original execution records",
		"verifiable legacy records remain usable",
		"never credited as passed",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("reviewer prompt missing %q", want)
		}
	}
}

// TestReviewerSpecExecutionFactsPrompt keeps the same execution-facts
// discipline in the Reviewer's professional spec, which a bound custom
// definition replaces wholesale.
func TestReviewerSpecExecutionFactsPrompt(t *testing.T) {
	t.Parallel()
	for _, want := range []string{
		"which candidate, on which platform, through which entry",
		"cross-compilation is not a host run",
		"remote execution does not inherit the caller's platform",
		"which ran replacements, and which were never tested",
		"declared acceptance scope separately from original execution records",
		"verifiable legacy records remain usable",
	} {
		if !strings.Contains(reviewerSpec, want) {
			t.Errorf("reviewer spec missing %q", want)
		}
	}
}

// TestCustomReviewerKeepsExecutionFactsRolePrompt verifies that a member
// with a bound custom professional definition still receives the role-level
// execution-facts guidance: the discipline lives in instructions(), so
// replacing the professional section never drops it.
func TestCustomReviewerKeepsExecutionFactsRolePrompt(t *testing.T) {
	t.Parallel()
	models := p.Models{Specialists: []p.Specialist{{ID: "audit", Name: "Auditor", Prompt: "Audit platforms with your own checklist."}}, Bindings: map[string]string{"reviewer": "audit"}}
	binds, err := bindRoles(models, newSkillCache())
	if err != nil {
		t.Fatal(err)
	}
	text := memberInstructions(&team{}, &member{id: "review", role: "reviewer", prof: binds["reviewer"].prof})
	if strings.Contains(text, "Findings have four severities") {
		t.Errorf("custom professional section leaked the default spec")
	}
	for _, want := range []string{
		"cross-compilation is not a host run",
		"declared acceptance scope separately from original execution records",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("custom-reviewer prompt missing role-level guidance %q", want)
		}
	}
}

// TestWorkerHandoffSeparatesDeclaredScopePrompt keeps the Worker's role
// instructions carrying the same separation duty downstream: the declared
// acceptance scope travels separately from original execution records
// through Worker→Lead→Reviewer, with original/replaced/untested steps,
// build-vs-actual-run, gaps and conflicting sources stated explicitly
// through cv_done.
func TestWorkerHandoffSeparatesDeclaredScopePrompt(t *testing.T) {
	t.Parallel()
	text := memberInstructions(&team{}, &member{id: "w", role: "worker"})
	for _, want := range []string{
		"declared acceptance scope separately from the original execution records",
		"preserved as originals",
		"ran the original implementation",
		"temporary replacements",
		"never tested",
		"not an actual run",
		"evidence gaps and conflicting sources",
		"cv_done",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("worker prompt missing %q", want)
		}
	}
}

// TestLeadExecutionEvidenceRelayPrompt keeps the Lead's role instructions
// faithful when relaying through cv_review and delivery: original records
// and links travel separately from the declared scope, build vs actual run
// is distinguishable, temporary replacements name original, replaced and
// untested steps, and gaps or conflicting sources are reported, not
// smoothed over.
func TestLeadExecutionEvidenceRelayPrompt(t *testing.T) {
	t.Parallel()
	text := memberInstructions(&team{}, &member{id: "lead", role: "lead"})
	for _, want := range []string{
		"cv_review and delivery",
		"separately from the declared acceptance scope",
		"how a build differs from an actual run",
		"ran the original implementation",
		"which were never tested",
		"missing, conflicting, or unverifiable sources as explicit gaps",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("lead prompt missing %q", want)
		}
	}
}

// TestLeadAndWorkerLackReviewerOnlyDiscipline makes sure the execution-facts
// severity discipline stays out of the Worker and Lead role text: only the
// Reviewer is told how to credit or dismiss evidence. The Lead's relay
// guidance may restate execution-facts wording without the crediting rule.
func TestLeadAndWorkerLackReviewerOnlyDiscipline(t *testing.T) {
	t.Parallel()
	for _, role := range []string{"worker", "lead"} {
		text := memberInstructions(&team{}, &member{id: role, role: role})
		if strings.Contains(text, "never credited as passed") {
			t.Errorf("%s prompt contains reviewer-only crediting discipline", role)
		}
	}
	worker := memberInstructions(&team{}, &member{id: "w", role: "worker"})
	if strings.Contains(worker, "cross-compilation is not a host run") {
		t.Errorf("worker prompt contains reviewer-only platform discipline")
	}
}
