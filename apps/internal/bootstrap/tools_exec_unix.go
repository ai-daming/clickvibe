//go:build !windows

package bootstrap

import (
	"context"
	"os/exec"
)

// probeCommand builds the version-probe command. Unix binaries launch
// directly.
func probeCommand(ctx context.Context, exe string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, exe, args...)
}
