package team

import (
	"strings"
	"testing"
)

// TestMemberInstructionsNameEnvPaths: the shared prompt names TMPDIR and
// CV_ARTIFACT_DIR as environment variables that resolve to absolute paths
// outside the Git checkout, each in its own sentence, and explicitly forbids
// literal directory names in the workspace — never bare names a model can
// misread as relative paths (issue #676).
func TestMemberInstructionsNameEnvPaths(t *testing.T) {
	t.Parallel()
	const tmpBinding = "$TMPDIR, an environment variable that resolves to an absolute path outside the Git checkout"
	const artifactBinding = "$CV_ARTIFACT_DIR, an environment variable that also resolves to an absolute path outside the Git checkout"
	for _, role := range []string{"lead", "worker", "review"} {
		text := memberInstructions(&team{}, &member{id: role, role: role})
		for _, want := range []string{tmpBinding, artifactBinding, "Never create literal TMPDIR/ or CV_ARTIFACT_DIR/ directories inside the workspace"} {
			if !strings.Contains(text, want) {
				t.Fatalf("%s instructions miss %q:\n%s", role, want, text)
			}
		}
		// Both bindings must be independent sentences naming each variable.
		if n := strings.Count(text, tmpBinding); n != 1 || strings.Count(text, artifactBinding) != 1 {
			t.Fatalf("%s instructions must bind each variable exactly once", role)
		}
		for _, banned := range []string{"Put temporary files in TMPDIR", "in CV_ARTIFACT_DIR (", "checkout) (also", "checkout; never create literal"} {
			if strings.Contains(text, banned) {
				t.Fatalf("%s instructions keep the bare-name or duplicated wording %q", role, banned)
			}
		}
	}
}
