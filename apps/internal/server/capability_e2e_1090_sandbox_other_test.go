//go:build !linux

package server

import "testing"

func capabilityE2ESandboxReady(t *testing.T) {
	t.Helper()
	useTeamSandboxStandin(t)
}
