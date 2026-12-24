//go:build windows

package team

// Windows command construction: external commands go through
// winproc.CommandContext so cancellation kills the whole tool process tree.
// winproc owns the command's Cancel; nothing here overrides it.

import (
	"context"
	"os/exec"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/winproc"
)

// commandContext builds an external command through the winproc
// job-object launcher, so cancellation ends the whole command tree.
func commandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	return winproc.CommandContext(ctx, name, args...)
}

// configureProcessGroup is a no-op on Windows: winproc.CommandContext
// already installs the tree-killing Cancel and no process groups exist.
func configureProcessGroup(cmd *exec.Cmd) {}

// envKey returns the environment name used for comparisons. Windows
// environment names are case-insensitive, so they compare upper-case while
// the original name and value travel unchanged.
func envKey(k string) string { return strings.ToUpper(k) }

// diagArgvOf names the argv a launch's diagnostics cite. winproc rebuilds
// cmd.Args with the launcher's private parameters, so the authorized argv
// stands in and nothing internal reaches a diagnostic.
func diagArgvOf(cmd *exec.Cmd, argv []string) []string {
	return argv
}
