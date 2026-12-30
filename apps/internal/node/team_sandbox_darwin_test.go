package node

import (
	"path/filepath"
	"testing"
	_ "unsafe" // Required by go:linkname.

	"github.com/ai-daming/clickvibe/apps/internal/sandboxtest"
)

// Node tests import the ordinary Team package, so its _test.go helpers
// are unavailable here. Bind the existing path only in this test binary.
//
//go:linkname teamSandboxToolPath github.com/ai-daming/clickvibe/apps/internal/team.fsboxToolPath
var teamSandboxToolPath string

func useTeamSandboxStandin(t *testing.T) bool {
	t.Helper()
	return sandboxtest.UseIfNestedDenied(t, &teamSandboxToolPath)
}

// teamVerifyBoundaryBase installs the stand-in when the host refuses a
// nested sandbox and returns the basename of the boundary executable the
// caller's commands actually run through: the declared test stand-in where
// macOS denies the nested sandbox, the real sandbox-exec otherwise.
func teamVerifyBoundaryBase(t *testing.T) string {
	if useTeamSandboxStandin(t) {
		return filepath.Base(teamSandboxToolPath)
	}
	return "sandbox-exec"
}
