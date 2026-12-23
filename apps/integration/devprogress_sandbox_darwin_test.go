package integration

import (
	"testing"
	_ "unsafe" // Required by go:linkname.

	"github.com/ai-daming/clickvibe/apps/internal/sandboxtest"
)

// Bind the Team sandbox path only in the integration test binary.
//
//go:linkname teamSandboxToolPath github.com/ai-daming/clickvibe/apps/internal/team.fsboxToolPath
var teamSandboxToolPath string

// The calling test must stay serial while the shared path is overridden.
func useDevProgressSandboxStandin(t *testing.T) {
	t.Helper()
	sandboxtest.UseIfNestedDenied(t, &teamSandboxToolPath)
}
