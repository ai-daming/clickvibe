//go:build !darwin

package node

import "testing"

func useTeamSandboxStandin(*testing.T) bool { return false }

// teamVerifyBoundaryBase: on non-macOS platforms the acceptance-command
// boundary is the Linux bwrap sandbox the live isolation tests exercise;
// no stand-in exists for this platform.
func teamVerifyBoundaryBase(*testing.T) string { return "bwrap" }
