//go:build !darwin

package node

import (
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// Outside macOS the boundary does not deny reads, so the command runs in
// the same write-only boundary as before and the environment is accepted
// unchanged (#1016).
var verifySandboxArgv = func(argv []string, work string, writable, env []string) ([]string, error) {
	return team.SandboxArgv(argv, work, writable)
}
