//go:build !linux

package node

import (
	"runtime"

	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// Non-Linux platform-verify filesystem boundary: the team sandbox argv the
// project's own checks run under. toolPath needs no separate tool grants on
// these platforms — the controlled PATH already scopes executable lookup.
//
// On macOS the #1016 contract stays in force: reads outside the granted
// paths are denied by default, so the command's exact selected executable
// is granted as an explicit read grant — team.SandboxExecutable's
// resolution of the already selected argv[0] (the caller resolved it
// against the same controlled toolPath), so the granted file is the real
// file the exec runs, including through a symlinked install.
var verifySandboxArgv = func(argv []string, work string, writable, toolPath, readable []string) ([]string, error) {
	if runtime.GOOS == "darwin" {
		exe, err := team.SandboxExecutable(argv[0], nil)
		if err != nil {
			return nil, err
		}
		grants := append([]string{exe}, readable...)
		return team.SandboxArgvRead(argv, work, writable, grants)
	}
	return team.SandboxArgv(argv, work, writable)
}
