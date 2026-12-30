//go:build darwin

package node

import (
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// macOS platform-verify filesystem boundary: the team sandbox argv the
// project's own checks run under. On macOS the #1016 contract stays in
// force: reads outside the granted paths are denied by default, so the
// command's exact selected executable is granted as an explicit read grant
// — team.SandboxExecutable's resolution of the already selected argv[0]
// (the caller resolved it against the same controlled toolPath), so the
// granted file is the real file the exec runs, including through a
// symlinked install. The managed release directories selected for this
// command (#1021) are granted read-only behind the same boundary.
var verifySandboxArgv = func(argv []string, work string, writable, toolPath, readable []string) ([]string, error) {
	exe, err := team.SandboxExecutable(argv[0], nil)
	if err != nil {
		return nil, err
	}
	grants := append([]string{exe}, readable...)
	return team.SandboxArgvRead(argv, work, writable, grants)
}
