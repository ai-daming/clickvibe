//go:build darwin || linux

package team

import (
	"os/exec"
	"syscall"
)

// setProbeProcessGroup starts one toolchain probe in its own process group
// (#1198): when the probe deadline fires, everything the probe spawned can
// be terminated as a unit, so a launcher that kept re-executing itself or a
// child it left behind cannot outlive the bounded probe.
func setProbeProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// killProbeGroup force-terminates the probe's whole process group, the
// probe process itself included. It is called only from the probe's Cancel
// hook (the deadline has fired) or the bounded post-cancel wait, never on
// the happy path.
func killProbeGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
