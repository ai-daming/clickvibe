//go:build linux

package server

import (
	"testing"
	_ "unsafe" // Required by go:linkname.

	"github.com/ai-daming/clickvibe/apps/internal/sandboxtest"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// capabilityE2ESandboxReady keeps the capability acceptance on hosts whose
// Linux isolation executable is missing: it substitutes only the sandbox
// launcher with the shared transparent stand-in so the actual node probe
// still runs and its controlled CLI still fails its sandbox launch. On hosts
// with bwrap present the real boundary runs unchanged.
//
//go:linkname capabilityTeamSandboxToolPath github.com/ai-daming/clickvibe/apps/internal/team.fsboxToolPath
var capabilityTeamSandboxToolPath string

func capabilityE2ESandboxReady(t *testing.T) {
	t.Helper()
	if team.SandboxToolUsable() != nil {
		sandboxtest.SetStandin(t, &capabilityTeamSandboxToolPath)
		t.Log("platform isolation tool unavailable; using the shared transparent sandbox stand-in")
	}
}
