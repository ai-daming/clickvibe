//go:build windows

package node

import (
	"context"
	"os/exec"

	"github.com/ai-daming/clickvibe/apps/internal/winproc"
)

// verifyCommandContext starts one acceptance command of a platform-verify
// claim through the winproc launcher, so the command's bound kills the
// whole tool process tree on Windows.
func verifyCommandContext(ctx context.Context, argv ...string) *exec.Cmd {
	return winproc.CommandContext(ctx, argv[0], argv[1:]...)
}
