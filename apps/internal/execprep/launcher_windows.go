//go:build windows

package execprep

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/winbatch"
)

// launcherCommand builds the command that runs one selected distribution
// launcher. On Windows the official Node distribution ships npm as
// npm.cmd; that batch script runs through the trusted cmd interpreter via
// the existing winbatch helper so the real npm launcher works without a
// second supplier.
func launcherCommand(ctx context.Context, path string, args ...string) (*exec.Cmd, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	switch strings.ToLower(filepath.Ext(path)) {
	case ".cmd", ".bat":
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("resolve npm launcher %s: %w", path, err)
		}
		if err := winbatch.Configure(cmd, abs); err != nil {
			return nil, fmt.Errorf("configure npm launcher %s: %w", path, err)
		}
	}
	return cmd, nil
}
