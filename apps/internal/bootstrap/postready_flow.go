// Interactive wiring of the post-ready phase (Issue #1028). This file is
// the only caller of the import and launch entries: it runs after the
// pre-ready checks and the authorization phase are verified ready, hands
// the customer-confirmed repository to importEntry, and only after the
// import returned a usable project hands that project to launchEntry.
//
// Sequencing invariants (each covered by a test in postready_flow_test.go):
//   - the phase runs only for a new installation with a local Server
//     selected; join mode ends with the Runner connection and never imports
//     or launches (JoinServices carries no local Server);
//   - launchEntry runs only after a verified authorization and a ready
//     import with a non-empty Project;
//   - the verified repository of the authorization phase (#1026) is passed
//     directly to importEntry; there is no second selection prompt, so a
//     repository whose access was not verified is never previewed or
//     registered;
//   - a missing verified repository skips the phase without an error:
//     choices and valid configuration stay on disk, re-running resumes;
//   - a nil entry is reported StatusNotImplemented and never launches;
//   - on a re-entry that reuses the earlier choice record for an already
//     imported project, recovery skips renewed billable role probes (the
//     authorization report states they were not re-probed) while config and
//     access are still verified live.
package bootstrap

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/servercfg"
)

// postReadyApplicable reports whether the run reaches the post-ready phase:
// exactly the new installations that host their own Server. Join mode never
// imports or launches here.
func postReadyApplicable(c Choices) bool {
	return c.Mode == ModeNew && c.Services.Server
}

// recoveredProject reports whether this run is recovery of an already
// imported project rather than a fresh first import: the customer reused an
// earlier choice record, server.json already carries a project matching the
// repository the authorization phase verified live, and the project config
// loads cleanly. A mere non-empty server.json without the earlier choice
// record and verified repository is not recovery.
func (f *Flow) recoveredProject(root, firstRepo string) (string, bool) {
	if !f.resumedChoices {
		return "", false
	}
	firstRepo = strings.TrimSpace(firstRepo)
	if firstRepo == "" {
		return "", false
	}
	cfg, err := servercfg.Load(filepath.Join(filepath.Clean(root), "server.json"))
	if err != nil {
		return "", false
	}
	want := filepath.Clean(firstRepo)
	wantEval := want
	if filepath.IsAbs(want) {
		if resolved, err := filepath.EvalSymlinks(want); err == nil {
			wantEval = resolved
		}
	}
	for _, pr := range cfg.Projects {
		if pr.Path != "" && filepath.IsAbs(firstRepo) {
			p := filepath.Clean(pr.Path)
			if p == want {
				return pr.Name, true
			}
			if resolved, err := filepath.EvalSymlinks(p); err == nil && resolved == wantEval {
				return pr.Name, true
			}
		}
		if pr.Kind == "github" && strings.EqualFold(strings.TrimSpace(pr.Repo), firstRepo) {
			return pr.Name, true
		}
	}
	return "", false
}

// runPostReady executes the phase and appends the entries' results to
// PostReadyResults in call order (import first, then launch). It returns
// ErrCancelled only when the run was interrupted (context or terminal);
// every other outcome is reported through the results, so the caller maps
// them to exit codes. On any interruption the completed facts stay on disk
// (choice record, registered project, running services) and a re-run
// recognizes them instead of repeating the work.
func (f *Flow) runPostReady(ctx context.Context, fctx *Context, results []CheckResult, firstRepo string) error {
	if !postReadyApplicable(fctx.Choices) {
		return nil
	}
	if f.PostReady.ImportEntry == nil && f.PostReady.LaunchEntry == nil {
		// No composition supplied for this run: the phase is not part of this
		// build/caller, and the entry behaves exactly as before the phase
		// existed. A partially filled composition (one entry nil) is still
		// reported StatusNotImplemented below — never silently skipped.
		return nil
	}
	if ctx.Err() != nil {
		return ErrCancelled
	}
	pctx := NewPostReadyContext(fctx, results)
	t := f.Term
	fmt.Fprintln(t.Out, "\nFirst repository:")

	repository := strings.TrimSpace(firstRepo)
	if repository == "" {
		fmt.Fprintln(t.Out, "No verified repository was carried from the authorization step; no import or launch was attempted this run. Name and verify the first repository, then re-run this entry.")
		return nil
	}

	if f.PostReady.ImportEntry == nil {
		f.recordPostReady("import", StepResult{
			Status:       StatusNotImplemented,
			Detail:       "the first-repository import entry is not implemented in this build; readiness is unknown",
			RecoveryHint: "re-run this entry with a build that includes the import entry",
		})
		writePostReadyReport(t.Out, f.PostReadyResults)
		return nil
	}
	importRes := f.PostReady.ImportEntry(ctx, pctx, t, repository)
	f.recordPostReady("import", importRes)
	if ctx.Err() != nil || t.wasCancelled() {
		writePostReadyReport(t.Out, f.PostReadyResults)
		return ErrCancelled
	}
	if importRes.Status != StatusReady || importRes.Project == "" {
		writePostReadyReport(t.Out, f.PostReadyResults)
		return nil
	}
	if f.PostReady.LaunchEntry == nil {
		f.recordPostReady("launch", StepResult{
			Status:       StatusNotImplemented,
			Detail:       "the service launch entry is not implemented in this build; readiness is unknown",
			RecoveryHint: "re-run this entry with a build that includes the launch entry",
		})
		writePostReadyReport(t.Out, f.PostReadyResults)
		return nil
	}
	// Print the single combined report only after the launch outcome is
	// known, so the import result is never repeated in the customer output.
	launchRes := f.PostReady.LaunchEntry(ctx, pctx, t, importRes.Project)
	f.recordPostReady("launch", launchRes)
	writePostReadyReport(t.Out, f.PostReadyResults)
	if ctx.Err() != nil || t.wasCancelled() {
		return ErrCancelled
	}
	return nil
}

// PostReadyResult is one recorded post-ready outcome: which entry produced
// it and its shared StepResult. Phase is "import" or "launch".
type PostReadyResult struct {
	Phase string
	StepResult
}

// recordPostReady appends one entry result, normalizing an empty status to
// StatusNotImplemented: an entry that reports nothing never claims readiness.
func (f *Flow) recordPostReady(phase string, res StepResult) {
	if res.Status == "" {
		res.Status = StatusNotImplemented
		res.Detail = "the post-ready entry returned no status; readiness is unknown"
	}
	f.PostReadyResults = append(f.PostReadyResults, PostReadyResult{Phase: phase, StepResult: res})
}

// writePostReadyReport prints the post-ready results collected so far, in
// call order, followed by a closing statement naming what is running and
// what keeps it running (the launch entry reports the session limits in its
// own output; this report stays to the two outcomes and the console URL).
func writePostReadyReport(w io.Writer, results []PostReadyResult) {
	if len(results) == 0 {
		return
	}
	for _, r := range results {
		fmt.Fprintf(w, "  %-8s %-13s %s\n", r.Phase, r.Status, r.Detail)
		if r.RecoveryHint != "" {
			fmt.Fprintf(w, "  %-8s %-13s %s\n", "", "→ action", r.RecoveryHint)
		}
		if r.ConsoleURL != "" {
			fmt.Fprintf(w, "  console: %s\n", r.ConsoleURL)
		}
	}
	fmt.Fprintln(w)
	switch SummarizePostReady(results) {
	case RecoveryReady:
		fmt.Fprintln(w, "The first repository is imported and the selected services are ready.")
	case RecoveryNeedsAction:
		fmt.Fprintln(w, "The first-repository import or the service launch needs action (see → action above). Recorded choices and completed steps are kept; fix what is named, then re-run this entry to resume.")
	default:
		fmt.Fprintln(w, "A post-ready entry is not implemented in this build; import and launch readiness is unknown. Re-run this entry to resume.")
	}
}

// SummarizePostReady classifies one run's post-ready results for the exit
// code. No results (phase not applicable, skipped import) is ready; an
// unimplemented entry is never folded into ready.
func SummarizePostReady(results []PostReadyResult) RecoveryState {
	state := RecoveryReady
	for _, r := range results {
		switch r.Status {
		case StatusNotImplemented:
			return RecoveryIncomplete
		case StatusMissing, StatusFailed:
			state = RecoveryNeedsAction
		}
	}
	return state
}
