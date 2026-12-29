package execprep

// Issue #1025 wave 2: bounded, read-only host tool facts for the managed
// Go and Node families, shared by the Runner's claim-poll environment
// observation. It reuses exactly the selection's own probes — the
// authorized controlled-PATH lookup and the bounded version probe — so an
// observation can never describe a binary the selection would refuse, and
// a host tool installed or removed between polls is observed the same way
// Prepare would resolve it. Nothing is written, downloaded or scanned:
// one PATH lookup and one version command per family, plus one same-dir
// executable lookup per supported sibling entry, each bounded.
//
// A repair that only puts a sibling entry back beside an unchanged host
// binary (gofmt beside go, npm beside node) changes no version but is a
// real recovery: the observed sibling facts make it visible, so the same
// Runner is not blocked forever by an observation that never changes.

import (
	"context"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// HostFact is one managed family's observed host fact. Version is the
// probed host version, empty when no authorized host binary was found or
// its version could not be verified — absence is itself the observable
// fact a recovery watches for. Found distinguishes "no authorized host
// binary" from "a host binary exists but its version probe failed", so a
// sibling observation is only derived when the family binary itself was
// proved. Siblings lists the supported sibling entry executables that are
// present beside the probed host binary (same directory), in the fixed
// FamilySiblings vocabulary order; it is empty when none is present.
type HostFact struct {
	Tool     toolenv.Tool
	Version  string
	Found    bool
	Siblings []string
}

// FamilySiblings is the fixed, ordered vocabulary of supported sibling
// entry executables observed beside a family's host binary. It matches
// the selection's own entry vocabulary (gofmt must never become go; npm
// must never become node): the go family observes gofmt beside the probed
// go, and the node family observes npm, npx and corepack beside the
// probed node. The list is fixed so an observation can never be widened
// by whatever happens to sit next to the binary.
func FamilySiblings(tool toolenv.Tool) []string {
	if tool == toolenv.Go {
		return []string{"gofmt"}
	}
	return []string{"npm", "npx", "corepack"}
}

// ObserveHost probes the managed families' host binaries the same way a
// selection would: only authorized controlled directories derived from
// the caller's env PATH (or the host PATH when env is nil), never raw
// exec.LookPath, with the bounded version probe and the bounded same-dir
// sibling lookups. The result keeps the fixed Go-then-Node family order
// even when a probe fails.
func ObserveHost(ctx context.Context, worktree string, env []string) []HostFact {
	dirs := controlledPathDirs(worktree, env)
	out := make([]HostFact, 0, 2)
	for _, tool := range []toolenv.Tool{toolenv.Go, toolenv.Node} {
		bin := familyBinary(tool)
		fact := HostFact{Tool: tool}
		if found, err := procenv.ExecutableLookup(bin, dirs); err == nil {
			fact.Found = true
			fact.Version = ProbeVersion(ctx, found, bin, tool)
			home := []string{filepath.Dir(found)}
			for _, sib := range FamilySiblings(tool) {
				if _, err := procenv.ExecutableLookup(sib, home); err == nil {
					fact.Siblings = append(fact.Siblings, sib)
				}
			}
		}
		out = append(out, fact)
	}
	return out
}
