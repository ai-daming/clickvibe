// Package buildinfo holds the deployed ClickVibe version injected at build
// time. apps/build.sh sets it from `git describe` via -ldflags -X so every
// binary (server, runner, intake) shares this single source and always
// matches the build it was shipped from.
package buildinfo

import "io"

// PrintVersion handles the shared `-version` invocation. It returns true
// and prints the current Version when args is exactly ["-version"]; it
// writes nothing and returns false for any other argument list, leaving
// normal startup and subcommand handling untouched.
func PrintVersion(args []string, out io.Writer) bool {
	if len(args) != 1 || args[0] != "-version" {
		return false
	}
	_, _ = io.WriteString(out, Version+"\n")
	return true
}

// Version is the release identifier of the current build. "dev" means the
// binary was built without version injection (plain `go build` or tests).
var Version = "dev"
