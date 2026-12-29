//go:build darwin

package node

import (
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// verifySandboxArgv builds the macOS isolated argv: the same boundary the
// project checks run under, with the command's exact selected executable
// granted as an explicit read grant (#1016) plus the managed release
// directories selected for this command granted read-only (#1021).
// team.SandboxExecutable is the shared resolution contract, so the granted
// executable is the real file the exec runs.
var verifySandboxArgv = func(argv []string, work string, writable, env, readable []string) ([]string, error) {
	exe, err := team.SandboxExecutable(argv[0], env)
	if err != nil {
		return nil, err
	}
	grants := append([]string{exe}, readable...)
	return team.SandboxArgvRead(argv, work, writable, grants)
}
