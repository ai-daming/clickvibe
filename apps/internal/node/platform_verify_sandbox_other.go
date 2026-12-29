//go:build !darwin

package node

import (
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// Outside macOS the boundary does not deny reads, so the command runs in
// the same write-only boundary as before and the environment is accepted
// unchanged (#1016). A managed release is already read-only on the mounted
// root, so the read-grant argument is unused here.
var verifySandboxArgv = func(argv []string, work string, writable, env, readable []string) ([]string, error) {
	return team.SandboxArgv(argv, work, writable)
}
