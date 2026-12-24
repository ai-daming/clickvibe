package protocol

import "path/filepath"

// CommandName returns the CLI entry identity of argv[0]: the command's
// basename as recognized for command dispatch everywhere a model CLI is
// selected, its private state prepared, its native sessions captured or its
// failures classified. On Windows the recognition covers the actual
// executable forms — case-insensitive basename, .exe and .cmd entry suffixes
// ignored — so codex.cmd, Codex.EXE and codex identify as one entry. Every
// other platform keeps the exact basename, preserving the Unix matching
// semantics. An empty argv yields "".
//
// The result never replaces the configured command path or any authorization
// judgment; it only decides which supported CLI this invocation is.
func CommandName(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	return commandEntryName(filepath.Base(argv[0]))
}
