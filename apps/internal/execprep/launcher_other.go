//go:build !windows

package execprep

import (
	"context"
	"os/exec"
)

// launcherCommand builds the command that runs one selected distribution
// launcher. On Unix the launcher (including a shebang npm symlink) is
// executed directly.
func launcherCommand(ctx context.Context, path string, args ...string) (*exec.Cmd, error) {
	return exec.CommandContext(ctx, path, args...), nil
}
