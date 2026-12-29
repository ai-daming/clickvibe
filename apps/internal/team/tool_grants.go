package team

// Explicit read grants for the selected managed tools (#1021 wave 3).
// When a launch or check resolves its Go/Node families through the shared
// execution preparation, the selected interpreter/runtime lives outside
// every path the sandbox grants on its own, and on macOS the boundary
// denies reads by default — a wrapped or shebang invocation of the tool
// would fail to exec or load. The selected facts travel with the launch
// context to the one place that builds the boundary, which grants exactly:
// for a managed selection, its validated canonical release directory
// (read-only, never writable); for a host selection, the exact selected
// entry file. No PATH directory, host prefix or neighboring release is
// ever derived, and nothing here changes the writable set. The grants are
// consumed by the same explicit read-grant flow the boundary already
// validates (normalizeSandboxReadPath), so a symlinked entry resolves to
// its exact real file and non-directories are refused the same way as any
// other read-grant entry. On Linux the boundary grants reads ambiently and
// the entries are ignored, so the behavior is unchanged there.

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
)

type toolReadGrantsKey struct{}

// withToolReadGrants carries the explicit read grants of one command's
// selected tools and endpoint files to the sandbox. An empty set
// grants nothing and returns an equivalent context.
func withToolReadGrants(ctx context.Context, sels []execprep.Selection, files ...string) context.Context {
	var grants []string
	for _, f := range files {
		if f != "" {
			grants = append(grants, f)
		}
	}
	seen := map[string]bool{}
	for _, sel := range sels {
		p := sel.Release
		if p == "" {
			p = sel.Entry
		}
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		grants = append(grants, p)
	}
	if len(grants) == 0 {
		return ctx
	}
	return context.WithValue(ctx, toolReadGrantsKey{}, grants)
}

// toolReadGrants returns the read grants carried on the context, if any.
func toolReadGrants(ctx context.Context) []string {
	grants, _ := ctx.Value(toolReadGrantsKey{}).([]string)
	return grants
}
