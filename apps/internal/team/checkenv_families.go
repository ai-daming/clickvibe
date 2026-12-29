package team

// Provable wrapper-family derivation (issue #1021 wave 3): a configured
// check or member shell command may invoke Go/Node/npm through a wrapper —
// a shell script, a `sh -c` command string — instead of a bare argv[0].
// The shared checkenv tracer already proves such invocations statically on
// provable paths; this helper exports that proof for the shared execution
// preparation's ExtraFamilies, so a wrapped command's tools are prepared
// and dispatched exactly like a bare entry's. The original argv and the
// wrapper's priority stay untouched: only a bare argv[0] naming a managed
// family is ever pinned by the preparation. Fail-open: a tracer that
// proves nothing yields no extra family and the command runs exactly as
// before; a proof never guesses (dynamic scripts stay unprepared).

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// CheckEntryFamilies derives the managed families one entry provably
// invokes from the current copy, through the same bounded worktree reader
// and static trace the environment facts use — no second parser, no
// persistence, per-invocation derivation. It is the shared helper for
// every caller that prepares a command against an actual checkout
// (Team checks, member shell, cross-platform verification).
func CheckEntryFamilies(ctx context.Context, wt string, entry checkenv.Entry) []toolenv.Tool {
	snap := checkenv.Resolve(ctx, checkenv.NewWorktreeReader(wt), []checkenv.Entry{entry})
	var out []toolenv.Tool
	for _, fam := range snap.InvokedFamilies(entry.Index) {
		if t := toolenv.Tool(fam); t.Valid() {
			out = append(out, t)
		}
	}
	return out
}
