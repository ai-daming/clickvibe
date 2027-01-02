package team

// Explicit read grants for the selected managed tools (#1021 wave 3).
// When a launch or check resolves its Go/Node families through the shared
// execution preparation, the selected interpreter/runtime lives outside
// every path the sandbox grants on its own, and on macOS the boundary
// denies reads by default — a wrapped or shebang invocation of the tool
// would fail to exec or load. The selected facts travel with the launch
// context to the one place that builds the boundary, which grants exactly:
// for a managed selection, its validated canonical release directory
// (read-only, never writable); for a host selection, the selected entry
// and verified runtime files. Nothing here changes the writable set. The grants are
// consumed by the same explicit read-grant flow the boundary already
// validates (normalizeSandboxReadPath), so a symlinked entry resolves to
// its exact real file and non-directories are refused the same way as any
// other read-grant entry. Linux validates that list and mounts only paths
// passed through its trusted read-only grant channel.

import (
	"context"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

type toolReadGrantsKey struct{}

// withToolReadGrants adds the explicit read grants of one command's
// selected tools and endpoint files to the sandbox, composing with any
// grants already carried on ctx (#1164: a member launch carries the
// declared-toolchain selections beside the launch's own selections, and a
// cv_exec inside that member carries both again). An empty set grants
// nothing and returns an equivalent context.
func withToolReadGrants(ctx context.Context, sels []execprep.Selection, files ...string) context.Context {
	previous := toolReadGrants(ctx)
	var grants []string
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		grants = append(grants, p)
	}
	for _, p := range previous {
		add(p)
	}
	for _, f := range files {
		add(f)
	}
	var runtimes []string
	for _, sel := range sels {
		p := sel.Release
		if sel.Release != "" {
			runtimes = append(runtimes, sel.Release)
		}
		if p == "" && sel.Tool == toolenv.JDK {
			// The minimal scoped read root of a host JDK selection (#1198):
			// the JVM loads lib/modules and libjvm from its own home, so the
			// resolved JDK home — never a parent prefix such as /usr, a PATH
			// directory or a broad installation root — is granted read-only
			// as a directory.
			if home := jdkHomeFromBinary(sel.Entry); home != "" {
				p = home
				if filepath.Dir(sel.Entry) == filepath.Join(home, "bin") {
					runtimes = append(runtimes, home)
				}
			}
		}
		if p == "" {
			p = sel.Entry
		}
		add(p)
		for _, path := range SandboxHostToolReads(sel) {
			add(path)
		}
		if sel.Release == "" {
			for _, entry := range sel.Companions {
				add(entry)
			}
		}
		if dir := nodeLauncherBinDir(sel); dir != "" {
			add(filepath.Join(dir, "node"+exeSuffix()))
		}
	}
	if len(grants) == 0 {
		return ctx
	}
	return withSandboxReadOnly(context.WithValue(ctx, toolReadGrantsKey{}, grants), runtimes...)
}

// npm, npx and corepack launch the Node executable beside them.
func nodeLauncherBinDir(sel execprep.Selection) string {
	if sel.Tool != toolenv.Node || sel.Release != "" {
		return ""
	}
	switch commandBase(sel.Entry) {
	case "npm", "npx", "corepack":
		return filepath.Dir(sel.Entry)
	}
	return ""
}

// toolReadGrants returns the read grants carried on the context, if any.
func toolReadGrants(ctx context.Context) []string {
	grants, _ := ctx.Value(toolReadGrantsKey{}).([]string)
	return grants
}
