//go:build !linux

package node

// Non-Linux platform-verify filesystem boundary: the team sandbox argv the
// project's own checks run under. toolPath needs no separate tool grants on
// this platform — the sandbox exposes the whole host read-only and the
// controlled PATH already scopes executable lookup.

import "github.com/ai-daming/clickvibe/apps/internal/team"

var verifySandboxArgv = func(argv []string, work string, writable, toolPath []string) ([]string, error) {
	return team.SandboxArgv(argv, work, writable)
}
