package team

// Team-side checkenv wiring (issue #1020 wave 2): derive the per-step
// environment facts at the shared formal local-check entry from the actual
// argv (protocol.Job.Checks, never rewritten), the actual working directory
// and the current copy, and make the confirmed facts and the unknowns
// visible to the existing roles through the ordinary run log. The derived
// snapshot stays in memory: no permanent configuration, no change to the
// checks, their order or their outcome — an unknown never blocks claiming,
// never skips a check and is never reported as a missing hard constraint.

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
)

// resolveCheckEnv derives one in-memory environment-fact snapshot for the
// copy rooted at wt and logs a bounded, redacted summary into the existing
// check channel. The entries mirror exactly what the checks loop is about
// to execute: the same argv slices, the same order, the same zero-based
// indices, each with the working directory it will actually run in. Any
// failure of the derivation itself is logged as an unknown lead — never as
// a check result — and the formal checks proceed unchanged.
func (t *team) resolveCheckEnv(ctx context.Context, wt string) {
	if t.sink == nil {
		return // test or unlaunched team: nothing to make visible to
	}
	entries := checkenvEntries(t.job.Project.Checks, wt)
	// Resolve never fails: unreadable, truncated or unparsable leads land in
	// Snapshot.Unknowns with their cause, so the formal checks always
	// proceed unchanged.
	t.logCheckEnvSnapshot(wt, checkenv.Resolve(ctx, newWorktreeReader(wt), entries))
}

// checkenvEntries mirrors the configured ordered checks into snapshot
// entries: argv kept verbatim, zero-based position kept, and Dir set to the
// working directory the entry runs in relative to the copy root. Checks run
// at the copy root, so the relative directory is "." — computed, not
// assumed, so a future per-entry directory keeps this wiring correct.
func checkenvEntries(checks [][]string, wt string) []checkenv.Entry {
	entries := make([]checkenv.Entry, len(checks))
	for i, argv := range checks {
		entries[i] = checkenv.Entry{
			Index: i,
			Argv:  append([]string(nil), argv...),
			Dir:   checkEnvRelDir(wt, wt),
		}
	}
	return entries
}

// checkEnvRelDir expresses dir as a slash path relative to root ("." when
// equal). It never returns an escaping path: anything outside the root
// collapses to "." because the checks never execute there.
func checkEnvRelDir(root, dir string) string {
	if rel, err := filepath.Rel(root, dir); err == nil && filepath.IsLocal(rel) {
		return filepath.ToSlash(rel)
	}
	return "."
}

// logCheckEnvSnapshot renders the derived snapshot for the existing roles:
// hard facts (the step's mandatory conditions, intersected per step by the
// reader of the log), recommended versions, CI examples, unknowns with
// their cause, and conflicts naming the file and the entry. One bounded,
// redacted log line per non-empty section; a fully unknown snapshot still
// says so, and a fully empty one stays silent.
func (t *team) logCheckEnvSnapshot(wt string, snap checkenv.Snapshot) {
	ctx := context.Background()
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
		t.logf(ctx, "team", "system", "check", "",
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
