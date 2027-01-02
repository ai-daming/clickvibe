//go:build darwin

package node

import (
	"context"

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
var verifySandboxArgv = func(_ context.Context, argv []string, work string, writable, toolPath, readable []string) ([]string, error) {
	exe, err := team.SandboxExecutable(argv[0], nil)
	if err != nil {
		return nil, err
	}
	// The runner-owned launch acknowledgement between the applied boundary
	// and the original argv (#1131) runs /bin/sh; it is granted as an exact
	// read file like any selected executable, so the acknowledged launch
	// execs inside the same boundary with no extra authorization.
	grants := append([]string{exe, verifyAckShell}, readable...)
	return team.SandboxArgvRead(argv, work, writable, grants)
}
