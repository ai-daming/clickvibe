package execprep

// Issue #1025 wave 2: bounded, read-only host tool facts for the managed
// Go and Node families, shared by the Runner's claim-poll environment
// observation. It reuses exactly the selection's own probes — the
// authorized controlled-PATH lookup and the bounded version probe — so an
// observation can never describe a binary the selection would refuse, and
// a host tool installed or removed between polls is observed the same way
// Prepare would resolve it. Nothing is written, downloaded or scanned:
// one PATH lookup and one version command per family, each bounded.

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// HostFact is one managed family's observed host fact. Version is the
// probed host version, empty when no authorized host binary was found or
// its version could not be verified — absence is itself the observable
// fact a recovery watches for.
type HostFact struct {
	Tool    toolenv.Tool
	Version string
}

// ObserveHost probes the managed families' host binaries the same way a
// selection would: only authorized controlled directories derived from
// the caller's env PATH (or the host PATH when env is nil), never raw
// exec.LookPath, with the bounded version probe. The result keeps the
// fixed Go-then-Node family order even when a probe fails.
func ObserveHost(ctx context.Context, worktree string, env []string) []HostFact {
	dirs := controlledPathDirs(worktree, env)
	out := make([]HostFact, 0, 2)
	for _, tool := range []toolenv.Tool{toolenv.Go, toolenv.Node} {
		bin := familyBinary(tool)
		version := ""
		if found, err := procenv.ExecutableLookup(bin, dirs); err == nil {
			version = ProbeVersion(ctx, found, bin, tool)
		}
		out = append(out, HostFact{Tool: tool, Version: version})
	}
	return out
}
