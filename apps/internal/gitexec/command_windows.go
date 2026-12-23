//go:build windows

package gitexec

import (
	"context"
	"os/exec"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/winproc"
)

// newCommand starts git through the winproc launcher so cancellation
// kills the whole tool process tree on Windows.
func newCommand(ctx context.Context, args ...string) *exec.Cmd {
	return winproc.CommandContext(ctx, "git", args...)
}

// ambientEnvNameFiltered reports whether env carries a GIT_* or LC_ALL
// name. Windows environment names are case-insensitive, so mixed-case
// variants such as gIt_DiR or Lc_All are filtered like their canonical
// spellings.
func ambientEnvNameFiltered(env string) bool {
	name, _, ok := strings.Cut(env, "=")
	if !ok {
		return false
	}
	name = strings.ToUpper(name)
	return strings.HasPrefix(name, "GIT_") || name == "LC_ALL"
}
