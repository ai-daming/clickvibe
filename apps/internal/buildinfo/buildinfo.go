// Package buildinfo holds the deployed ClickVibe version injected at build
// time. apps/build.sh sets it from `git describe` via -ldflags -X so every
// binary (server, runner, intake) shares this single source and always
// matches the build it was shipped from.
package buildinfo

// Version is the release identifier of the current build. "dev" means the
// binary was built without version injection (plain `go build` or tests).
var Version = "dev"
