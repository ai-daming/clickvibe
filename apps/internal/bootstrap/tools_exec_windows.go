//go:build windows

package bootstrap

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/winbatch"
)

// probeCommand builds the version-probe command. Windows npm shims are
// .cmd/.bat launchers that only the command interpreter may run, so probes
// of those use the shared winbatch wrapper around the trusted system
// cmd.exe (lossless argument checks included); native .exe launchers
// (git.exe, gh.exe, node.exe) launch directly.
func probeCommand(ctx context.Context, exe string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, exe, args...)
	switch strings.ToLower(filepath.Ext(exe)) {
	case ".cmd", ".bat":
		if abs, err := filepath.Abs(exe); err == nil {
			if cfgErr := winbatch.Configure(cmd, abs); cfgErr == nil {
				return cmd
			}
		}
		// Let the direct launch fail honestly with the concrete error
		// rather than silently losing arguments through a naive wrapper.
		return exec.CommandContext(ctx, exe, args...)
	}
	return cmd
}
