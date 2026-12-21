// Package webembed embeds the built Web Console frontend so clickvibe-server
// stays a single self-contained Go binary with no runtime Node dependency.
package webembed

import "embed"

// Dist holds the Web Console build output. Vite builds into embed/dist with
// base=/app/; a tracked minimal fallback lives beside this file so a plain
// `go test ./...` / `go build` works before the frontend has been built.
//
//go:embed dist
var Dist embed.FS
