package team

import (
	"strings"
	"testing"
)

// TestMemberInstructionsNameEnvPaths: the shared prompt names TMPDIR and
// CV_ARTIFACT_DIR as shell-expanded environment variables pointing to
// absolute directories outside the Git checkout, and explicitly forbids
// literal directory names in the workspace — never bare names a model can
// misread as relative paths (issue #676).
func TestMemberInstructionsNameEnvPaths(t *testing.T) {
	for _, role := range []string{"lead", "worker", "review"} {
		text := memberInstructions(&team{}, &member{id: role, role: role})
		for _, want := range []string{"$TMPDIR", "$CV_ARTIFACT_DIR", "environment variable", "outside the Git checkout"} {
			if !strings.Contains(text, want) {
				t.Fatalf("%s instructions miss %q:\n%s", role, want, text)
			}
		}
		for _, banned := range []string{"Put temporary files in TMPDIR", "in CV_ARTIFACT_DIR ("} {
			if strings.Contains(text, banned) {
				t.Fatalf("%s instructions keep the bare-name wording %q", role, banned)
			}
		}
	}
}
