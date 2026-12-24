//go:build darwin

package team

import (
	"os"
	"path/filepath"
)

// claudeScratchRoot is used on macOS. Restricted test fixtures can replace
// it while their sandbox stand-in is active.
var claudeScratchRoot = "/private/tmp"

// Claude Code on macOS uses /tmp instead of TMPDIR for its shell scratch.
// Keep even <root>/claude-<uid> within its 44-byte child process limit.
// Check the actual launch (including fallbacks), never the role's primary CLI.
func claudeScratch(argv []string) (string, error) {
	if len(argv) == 0 || filepath.Base(argv[0]) != "claude" {
		return "", nil
	}
	return os.MkdirTemp(claudeScratchRoot, "cv-")
}
