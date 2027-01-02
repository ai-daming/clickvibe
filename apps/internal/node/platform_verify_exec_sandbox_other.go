//go:build !linux && !darwin

package node

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// On platforms without a read-denying boundary the command runs in the same
// write-only boundary as before and the environment is accepted unchanged.
// A managed release is already read-only on the mounted root, so the
// toolPath and read-grant arguments are unused here.
var verifySandboxArgv = func(_ context.Context, argv []string, work string, writable, toolPath, readable []string) ([]string, error) {
	return team.SandboxArgv(argv, work, writable)
}
