//go:build !windows

package team

// Unix command construction: external commands keep the original
// exec.CommandContext behavior and the process-group cancellation contract.

import (
	"context"
	"os/exec"
	"syscall"
)

// commandContext builds an external command. On Unix this is exactly the
// original exec.CommandContext.
func commandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, name, args...)
}

// configureProcessGroup keeps the original Unix cancellation contract: the
// command leads its own process group, and cancellation kills the whole
// group before falling back to the direct process kill.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		if cmd.Process != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
}

// envKey returns the environment name used for comparisons. Unix environment
// names are case-sensitive, so the exact name is kept.
func envKey(k string) string { return k }

// diagArgvOf names the argv a launch's diagnostics cite. A constructed
// isolated command carries the sandbox wrapper in cmd.Args, and every
// bounded cause keeps the original wrapper label.
func diagArgvOf(cmd *exec.Cmd, argv []string) []string {
	if len(cmd.Args) > 0 {
		return cmd.Args
	}
	return argv
}
