//go:build windows

package team

import "os/exec"

// setProbeProcessGroup has no Windows implementation: the bounded probe
// deadline itself still terminates the probe process through the shared
// exec.Cancel path.
func setProbeProcessGroup(cmd *exec.Cmd) {}

// killProbeGroup terminates the probe process on Windows. The process-group
// concept is Unix-specific; the deadline kill of the probe process itself
// is the strongest equivalent cleanup available here.
func killProbeGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
