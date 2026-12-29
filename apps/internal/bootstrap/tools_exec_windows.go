//go:build windows

package bootstrap

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
)

// probeCommand builds the version-probe command. Windows npm shims are
// .cmd/.cmd-style launchers that only the command interpreter may run, so
// probes of those wrap in cmd /c; everything else (git.exe, gh.exe,
// node.exe) launches directly.
func probeCommand(ctx context.Context, exe string, args ...string) *exec.Cmd {
	if strings.EqualFold(filepath.Ext(exe), ".cmd") || strings.EqualFold(filepath.Ext(exe), ".bat") {
		argv := append([]string{"/c", exe}, args...)
		return exec.CommandContext(ctx, "cmd", argv...)
	}
	return exec.CommandContext(ctx, exe, args...)
}
