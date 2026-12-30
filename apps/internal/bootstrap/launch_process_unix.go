//go:build !windows

package bootstrap

import (
	"os"
	"os/exec"
	"syscall"
)

// detachServiceProcess gives a just-started service its own session
// (Setsid), so closing the initialization entry — or its terminal — never
// takes the service down with it.
func detachServiceProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// browserCommand is the platform's safe default-browser opener for one
// http(s) URL we built ourselves. Only xdg-open is used, and only when a
// display session exists; a headless run never spawns a browser.
func browserCommand(url string) ([]string, bool) {
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return nil, false
	}
	return []string{"xdg-open", url}, true
}
