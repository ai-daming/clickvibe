package server

import (
	"testing"
	_ "unsafe" // Required by go:linkname.

	"github.com/ai-daming/clickvibe/apps/internal/sandboxtest"
)

// Server tests import the ordinary Team package, so its _test.go helpers
// are unavailable here. Bind the existing path only in this test binary.
//
//go:linkname teamSandboxToolPath github.com/ai-daming/clickvibe/apps/internal/team.fsboxToolPath
var teamSandboxToolPath string

func useTeamSandboxStandin(t *testing.T) {
	t.Helper()
	sandboxtest.UseIfNestedDenied(t, &teamSandboxToolPath)
}
