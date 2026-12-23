//go:build !windows

package gitexec

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

// newCommand starts git with process-group isolation on Unix-like
// platforms: the child leads its own process group so cancellation can
// kill the whole tree.
func newCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	return cmd
}

// ambientEnvNameFiltered reports whether env carries a GIT_* or LC_ALL
// name. On Unix-like platforms variable names are matched exactly, so
// mixed-case variants are distinct names and pass through.
func ambientEnvNameFiltered(env string) bool {
	return strings.HasPrefix(env, "GIT_") || strings.HasPrefix(env, "LC_ALL=")
}
