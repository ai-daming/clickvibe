//go:build !windows

package node

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// verifyCommandContext starts one acceptance command of a platform-verify
// claim in its own process group, so the command's bound kills the whole
// subtree. This is the same isolation the transport Git launcher uses.
func verifyCommandContext(ctx context.Context, argv ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = time.Second
	return cmd
}
