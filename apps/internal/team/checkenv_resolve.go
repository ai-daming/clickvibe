package team

// Team-side checkenv wiring (issue #1020 wave 2): derive the per-step
// environment facts at the shared formal local-check entry from the actual
// argv (protocol.Job.Checks, never rewritten), the actual working directory
// and the current copy, and make the confirmed facts and the unknowns
// visible to the existing roles through the ordinary run log (advisory
// "note" events, never kind "check"). The derived
// snapshot stays in memory: no permanent configuration, no change to the
// checks, their order or their outcome — an unknown never blocks claiming,
// never skips a check and is never reported as a missing hard constraint.

import (
	"context"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/execprep"
)

// checkEntryRequirement derives the shared execution-preparation requirement
// for one entry from the current copy (issue #1021): the exact version each
// managed family must satisfy for this step, derived from the entry's hard
// checkenv facts. It is a variable only so tests can replace it; production
// delegates to the shared execprep.Resolve contract, which owns the
// version-to-constraint semantics — the team never re-derives versions from
// the snapshot itself. A returned error means the entry's hard facts provably
// have no satisfying toolchain (for example two conflicting exact pins): the
// caller refuses the start as a typed pre-start gap instead of silently
// running the default release. A nil requirement (no constraining fact) keeps
// the built-in default-release behavior unchanged.
var checkEntryRequirement = func(ctx context.Context, wt string, entry checkenv.Entry) (execprep.Requirement, error) {
	return execprep.Resolve(ctx, wt, entry)
}

// resolveCheckEnv derives one in-memory environment-fact snapshot for the
// entry about to execute and logs a bounded, redacted summary into the
// existing check channel. It is called before each actual check with that
// step's argv and a fresh reader over the current copy, so a check that
// changes a declaration (e.g. rewrites .node-version) is seen by the next
// step's derivation. Any failure of the derivation itself is logged as an
// unknown lead — never as a check result — and the formal checks proceed
// unchanged.
func (t *team) resolveCheckEnv(ctx context.Context, wt string, r checkenv.Reader, entry checkenv.Entry) {
	if t.sink == nil {
		return // test or unlaunched team: nothing to make visible to
	}
	// Resolve never fails: unreadable, truncated or unparsable leads land in
	// Snapshot.Unknowns with their cause, so the formal checks always
	// proceed unchanged.
	t.logCheckEnvSnapshot(wt, checkenv.Resolve(ctx, r, []checkenv.Entry{entry}))
}

// checkenvEntry mirrors one configured check into a snapshot entry: argv
// kept verbatim, zero-based position kept, and Dir fixed at the copy root
// because that is where protocol.Job.Checks actually run. No per-entry
// directory exists in the protocol, and none is invented here for a future
// that has not arrived.
func checkenvEntry(i int, argv []string) checkenv.Entry {
	return checkenv.Entry{Index: i, Argv: append([]string(nil), argv...), Dir: "."}
}

// logCheckEnvSnapshot renders the derived snapshot for the existing roles:
// hard facts (the step's mandatory conditions, intersected per step by the
// reader of the log), recommended versions, CI examples, unknowns with
// their cause, and conflicts naming the file and the entry. One bounded,
// redacted log line per non-empty section; a fully unknown snapshot still
// says so, and a fully empty one stays silent.
func (t *team) logCheckEnvSnapshot(wt string, snap checkenv.Snapshot) {
	ctx := context.Background()
	// Advisory kind, never "check": kind=check is reserved for exactly one
	// attributable result per configured check command, bound to the
	// candidate and baseline. checkenv lines are advisory diagnostics, so
	// they ride the existing "note" diagnostic channel and stay visible in
	// the ordinary run log without entering check-evidence archives.
	const advisoryKind = "note"
	location := t.checkWorkdirLabel(wt)
	var hard, soft, unknowns, conflicts []string
	for _, f := range snap.Facts {
		line := fmt.Sprintf("entry %d: %s %s (from %s)", f.Origin.Entry, f.Tool, f.Constraint, originFile(f.Origin.File))
		switch f.Kind {
		case checkenv.FactHard:
			hard = append(hard, line)
		default:
			soft = append(soft, fmt.Sprintf("%s (%s)", line, f.Kind))
		}
	}
	for _, u := range snap.Unknowns {
		unknowns = append(unknowns, fmt.Sprintf("entry %d: %s unknown (%s, from %s)",
			u.Origin.Entry, u.Tool, u.Cause, originFile(u.Origin.File)))
	}
	for _, c := range snap.Conflicts {
		parts := make([]string, 0, len(c.Facts))
		for _, f := range c.Facts {
			parts = append(parts, fmt.Sprintf("entry %d: %s %s (from %s)",
				f.Origin.Entry, f.Tool, f.Constraint, originFile(f.Origin.File)))
		}
		conflicts = append(conflicts, fmt.Sprintf("%s — %s", strings.Join(parts, " vs "), c.Note))
	}
	for _, section := range []struct {
		name  string
		lines []string
	}{
		{"hard environment facts", hard},
		{"non-gating environment facts", soft},
		{"unknown environment facts", unknowns},
		{"environment fact conflicts", conflicts},
	} {
		if len(section.lines) == 0 {
			continue
		}
		t.logf(ctx, "team", "system", advisoryKind, "",
			oneLine(t.redactCheckText(fmt.Sprintf("checkenv %s at %s: %s",
				section.name, location, strings.Join(section.lines, "; ")))))
	}
}

// originFile names a fact's source file for the log: the declared file, or
// "entry" when the fact came from the entry alone.
func originFile(file string) string {
	if file == "" {
		return "entry"
	}
	return file
}
