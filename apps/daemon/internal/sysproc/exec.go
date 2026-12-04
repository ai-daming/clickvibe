//go:build linux || darwin

package sysproc

import (
	"os/exec"
	"syscall"
)

// SetProcessGroup makes cmd start a new process group (Setpgid), so the
// whole child tree can later be signalled via SignalGroup. Setsid
// already creates a new session and group, so this is a no-op when the
// command is detached; the detached configuration wins.
func SetProcessGroup(cmd *exec.Cmd) {
	if a := cmd.SysProcAttr; a != nil && a.Setsid {
		return
	}
	attr(cmd).Setpgid = true
}

// SetDetached detaches cmd from the daemon's session and controlling
// terminal (Setsid), so a hot control-plane restart cannot tear the
// child down with the parent's session. Setsid makes the child a
// session leader with its own process group, so any Setpgid
// configuration is cleared. Existing other SysProcAttr fields are
// preserved.
func SetDetached(cmd *exec.Cmd) {
	a := attr(cmd)
	a.Setsid = true
	a.Setpgid = false
	a.Pgid = 0
}

func attr(cmd *exec.Cmd) *syscall.SysProcAttr {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	return cmd.SysProcAttr
}
