package server

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Claim-time environment recognition (issue #1020, design §3): before a
// normal claim is handed out, the Server derives the declared per-step
// facts of the project's ordered checks from the exact baseline commit it
// already selected — no base re-selection, no dirty-copy reads, no code
// execution, no walks beyond the declared files the shared resolver asks
// for. The Team re-judges the same entries inside its working copy; the
// formal checks keep their original semantics.
//
// The result is consumed as a bounded, redacted diagnostic only: declared
// constraints, platform conditions and conflicts travel with their file
// and entry origins, unknowns stay unknown and never block a claim and
// never reduce the real checks. Nothing derived here is persisted or added
// to the wire protocol; tool provisioning and platform dispatch remain in
// their own scopes.

// claimEnvReader adapts one fixed-commit snapshot to the shared
// checkenv.Reader contract. Reads serve exact blob content by object ID;
// a missing path is the contract's ErrNotFound (an unknown with a missing
// cause, not a failed constraint), a bounded read that hit its cap keeps
// the partial bytes with Complete=false, and any other failure keeps its
// wrapped error.
type claimEnvReader struct{ snap *intakeSnapshot }

// claimEnvBudget bounds the whole advisory recognition pass — snapshot and
// every declared-file read together — instead of letting each git read's
// own cap accumulate against the claim. Exhausting the budget is the same
// fail-open skip as any other snapshot failure: a bounded diagnostic, never
// a claim error, and the real checks are untouched.
const claimEnvBudget = 15 * time.Second

func (r claimEnvReader) Read(ctx context.Context, path string) (checkenv.File, error) {
	if err := ctx.Err(); err != nil {
		return checkenv.File{}, err
	}
	if !intakeSafePath(path) {
		return checkenv.File{}, fmt.Errorf("checkenv: unsafe path")
	}
	oid, ok := r.snap.files[path]
	if !ok {
		return checkenv.File{}, checkenv.ErrNotFound
	}
	out, full, err := intakeRun(ctx, r.snap.dir, intakeReadLimit,
		"--no-replace-objects", "cat-file", "blob", oid)
	if err != nil {
		return checkenv.File{}, fmt.Errorf("checkenv: cat-file: %s", Safe(err))
	}
	if strings.ContainsRune(out, '\x00') {
		// A binary blob cannot serve as a declared text file; report the
		// failure so the resolver records an unknown with an error cause.
		return checkenv.File{}, fmt.Errorf("checkenv: binary content")
	}
	// intakeRun truncates by dropping the tail once the cap is hit; keep
	// the partial bytes verbatim and mark the read incomplete.
	return checkenv.File{Data: []byte(out), Complete: !full}, nil
}

// claimEnvEntries projects the project's configured check argv onto the
// shared contract's ordered entries. The argv stays exactly as configured
// in protocol.Project.Checks; the Team runs the checks from the copy root,
// so every entry's working directory is the root and any directory the
// argv itself discloses is left for the shared resolver to handle.
func claimEnvEntries(checks [][]string) []checkenv.Entry {
	if len(checks) == 0 {
		return nil
	}
	entries := make([]checkenv.Entry, 0, len(checks))
	for i, argv := range checks {
		// A service-backed command uses the check image's environment,
		// independent of the platform and toolchain of the Runner host.
		if len(argv) == 0 || argv[0] == p.ServiceCheckMarker {
			continue
		}
		entries = append(entries, checkenv.Entry{Index: i, Argv: slices.Clone(argv), Dir: "."})
	}
	return entries
}

// claimEnvironment resolves the declared environment facts of the project's
// checks against the exact commit or tree object the checks will run on —
// the selected baseline for fresh work, a resumed candidate's actual head,
// or a queue synthesis's merged tree derived here driver-free. The whole
// derivation, preview included, is bounded by one claimEnvBudget and is
// skipped entirely when no checks are configured. When the queue synthesis
// cannot be reproduced without executing anything, the facts are
// undetermined: nothing is proved, nothing blocks.
// Recognition is advisory: a snapshot or resolve failure is a bounded
// redacted diagnostic, never a claim error, and an empty check list reads
// nothing at all. The snapshot is returned for the caller's dispatch-time
// platform matching (#1022); only its proved hard platform facts ever
// block a dispatch.
func (s *Server) claimEnvironment(ctx context.Context, pr p.Project, issue, base, head string, synth bool) checkenv.Snapshot {
	entries := claimEnvEntries(pr.Checks)
	if len(entries) == 0 {
		// No checks: nothing will run on any tree, so no preview is
		// derived at all — not even the synthesis reads.
		return checkenv.Snapshot{}
	}
	// One overall deadline for the synthesis preview and every advisory
	// read below — the per-git cap stays as the tighter inner bound but no
	// longer stacks per read.
	ctx, cancel := context.WithTimeout(ctx, claimEnvBudget)
	defer cancel()
	readDir, tree, cleanup, err := claimFactsTree(ctx, pr.Path, base, head, synth)
	if err != nil {
		// The synthesis could not be reproduced without executing anything:
		// the target tip's proved conditions are not the synthesized tree's
		// proof (the candidate may have lifted exactly those), so this
		// dispatch proves nothing and blocks nothing.
		slog.Warn("claim environment synthesis undetermined",
			"project", pr.Name, "issue", issue,
			"cause", p.Diagnostic(Safe(err)))
		return checkenv.Snapshot{}
	}
	if cleanup != nil {
		defer cleanup()
	}
	// A synthesized tree is readable only inside the disposable repository
	// that produced it; ordinary heads and baselines read from the project
	// repository itself.
	fixed := pr
	fixed.Path = readDir
	snap, err := s.fixedCommitSnapshot(ctx, fixed, tree)
	if err != nil {
		slog.Warn("claim environment recognition skipped",
			"project", pr.Name, "issue", issue, "tree", tree,
			"cause", p.Diagnostic(Safe(err)))
		return checkenv.Snapshot{}
	}
	// Resolve never fails a claim: read failures land in the snapshot's
	// unknowns (missing/truncated/error causes) and the caller stays
	// fail-open. The bounded redacted diagnostic is the only consumption.
	snapshot := checkenv.Resolve(ctx, claimEnvReader{snap}, entries)
	slog.Info("claim environment facts",
		"project", pr.Name, "issue", issue, "tree", tree,
		"diagnostic", p.Diagnostic(renderEnvSnapshot(snapshot)))
	// Each conflict travels as its own bounded redacted line, independent
	// of the facts output: a long facts line can never truncate away the
	// file and entry a conflict needs in order to be located.
	for _, c := range snapshot.Conflicts {
		slog.Warn("claim environment conflict",
			"project", pr.Name, "issue", issue, "tree", tree,
			"diagnostic", p.Diagnostic(renderEnvConflict(c)))
	}
	return snapshot
}

// renderEnvSnapshot folds a snapshot's facts and unknowns into a single
// bounded diagnostic line. Facts keep tool, constraint, file and entry;
// unknowns keep their cause — so "not yet known" is never worded as a
// missing requirement. Conflicts render separately per conflict
// (renderEnvConflict) so their origins survive any truncation.
func renderEnvSnapshot(snapshot checkenv.Snapshot) string {
	var b strings.Builder
	for _, f := range snapshot.Facts {
		fmt.Fprintf(&b, "fact %s kind=%s", f.Tool, f.Kind)
		if f.Constraint != "" {
			fmt.Fprintf(&b, " constraint=%s", f.Constraint)
		}
		if f.Origin.File != "" {
			fmt.Fprintf(&b, " file=%s", f.Origin.File)
		}
		if f.Origin.Entry >= 0 {
			fmt.Fprintf(&b, " entry=%d", f.Origin.Entry)
		}
		b.WriteString("; ")
	}
	for _, u := range snapshot.Unknowns {
		fmt.Fprintf(&b, "unknown %s cause=%s", u.Tool, u.Cause)
		if u.Origin.File != "" {
			fmt.Fprintf(&b, " file=%s", u.Origin.File)
		}
		if u.Origin.Entry >= 0 {
			fmt.Fprintf(&b, " entry=%d", u.Origin.Entry)
		}
		b.WriteString("; ")
	}
	return strings.TrimSpace(strings.TrimSuffix(b.String(), "; "))
}

// renderEnvConflict renders one conflict as a single bounded line that
// names every disagreeing fact's file and entry, plus the resolver's note.
// The caller redacts and bounds it with p.Diagnostic per line.
func renderEnvConflict(c checkenv.Conflict) string {
	var b strings.Builder
	b.WriteString("conflict")
	for _, f := range c.Facts {
		fmt.Fprintf(&b, " [%s@%s entry %d: %s]",
			f.Tool, f.Origin.File, f.Origin.Entry, f.Constraint)
	}
	if c.Note != "" {
		fmt.Fprintf(&b, " (%s)", c.Note)
	}
	return b.String()
}
