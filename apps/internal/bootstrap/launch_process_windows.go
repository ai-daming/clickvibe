//go:build windows

package bootstrap

import (
	"os/exec"
	"syscall"
)

// detachServiceProcess starts a service detached from the entry's console:
// its own process group, no console window, so closing the initialization
// entry never takes the service down with it. The service stays inside the
// logged-on Windows session — a logoff ends it, as the handoff states.
func detachServiceProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP,
		HideWindow:    true,
	}
}

// browserCommand is the platform's safe default-browser opener for one
// http(s) URL we built ourselves: the shell-free FileProtocolHandler entry
// point, never a command interpreter.
func browserCommand(url string) ([]string, bool) {
	return []string{`rundll32`, `url.dll,FileProtocolHandler`, url}, true
}
