//go:build darwin

package node

import (
	"testing"
	_ "unsafe" // for the test-only binding to Team's sandbox tool path

	"github.com/ai-daming/clickvibe/apps/internal/sandboxtest"
)

// Bind the existing Team fixture seam without exposing a production override
// or replacing the real Node-to-Team call in these end-to-end tests.
//
//go:linkname recoverySandboxToolPath github.com/ai-daming/clickvibe/apps/internal/team.fsboxToolPath
var recoverySandboxToolPath string

// UseRecoverySandboxStandIn is available to both Node test packages. Call
// from serial tests and join the Runner before cleanup restores the path.
func UseRecoverySandboxStandIn(t *testing.T) {
	t.Helper()
	sandboxtest.UseIfNestedDenied(t, &recoverySandboxToolPath)
}
