package team

// Locked-dependency preflight wiring (issue #1021 wave 2). The restore of a
// fresh copy's project dependencies is planned by the shared dependency
// worker's locked-install contract (execprep.LockedNPMInstall): for an
// authorized known dependent entry — a Node/npm-family check on a copy whose
// node_modules is missing against the current lock file — the planner names
// exactly one lockfile-pinned install command. Team only executes it: as a
// preflight of the check's own identity, inside the same worktree, sandbox
// boundary, writable set and toolchain environment the check itself will
// use, before the check starts. The install's real command, toolchain
// selections and exit outcome are recorded in this run's evidence report;
// an install exit failure fails the check before it starts and is never
// reported as an environment success, and no install is ever replayed or
// inferred from a previous run — freshness is the planner's decision alone.

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// lockedNPMInstallPlanner is the shared dependency planner seam (issue
// #1021). It is a variable only so tests can replace it; production
// delegates to execprep.LockedNPMInstall, which owns freshness, lock-file
// identity and authorization. For an authorized known dependent entry whose
// copy's own state cannot prove the current lock installed it returns the
// one lockfile-pinned restore command (no lifecycle script ever runs in an
// automatic restore) and the absolute directory to run it in; otherwise it
// returns the entry unchanged and no preflight runs. err is non-nil only
// for malformed requests.
var lockedNPMInstallPlanner = func(ctx context.Context, worktree string, entry checkenv.Entry) ([]string, string, error) {
	return execprep.LockedNPMInstall(ctx, worktree, entry)
}

// checkPreflight is the recorded fact of one locked-dependency preflight of
// a check run: the exact command that ran, its real exit outcome and the
// toolchain selections that served it. Outcome uses the check outcome words;
// a refused start records start_failed with its typed cause, a real exit
// records the exit code.
type checkPreflight struct {
	Command    string          `json:"command"`
	Outcome    string          `json:"outcome"`
	ExitCode   *int            `json:"exit_code,omitempty"`
	DurationMS *int64          `json:"duration_ms,omitempty"`
	Cause      string          `json:"cause,omitempty"`
	Tools      []checkToolFact `json:"tools,omitempty"`
}

// dependentCheckEntry reports whether the entry names a managed Node-family
// command (npm, npx, pnpm, yarn, node) — the entries whose project
// dependencies must exist before the command can meaningfully run. Go-family
// entries resolve their own modules and are never prefetched here.
func dependentCheckEntry(argv []string) bool {
	for _, fam := range execprep.Families(argv) {
		if fam == toolenv.Node {
			return true
		}
	}
	return false
}

// runLockedInstallPreflight asks the shared planner whether this check entry
// needs its locked dependencies restored, and when it does, runs exactly the
// command the planner returned under the same check identity: same worktree,
// same sandbox boundary and writable set, same composed environment and
// toolchain requirement. The result is recorded on report. A non-nil error
// means the check cannot start: the preflight was refused before its command
// started, or the install command itself exited non-zero.
func (t *team) runLockedInstallPreflight(build isolatedCommand, ctx context.Context, plan checkenv.Entry, wt, tmp string, env, stageWritable, writable []string, stageEnv []string, requirement execprep.Requirement, report *checkReport) error {
	entry := plan.Argv
	if !dependentCheckEntry(entry) {
		return nil
	}
	installArgv, installDir, perr := lockedNPMInstallPlanner(ctx, wt, plan)
	if perr != nil {
		return fmt.Errorf("dependency planner: %s", t.checkDiagnostic(perr.Error()))
	}
	if sameArgv(installArgv, entry) {
		return nil // the planner proved the current lock installed: no preflight
	}
	if len(installArgv) == 0 {
		return nil
	}
	if !isNpmRestoreArgv(installArgv) {
		return fmt.Errorf("dependency planner returned unexpected command %q for this entry; refusing the preflight", oneLine(t.redactCheckText(strings.Join(installArgv, " "))))
	}
	dir := wt
	if installDir != "" && installDir != "." {
		if !filepath.IsAbs(installDir) {
			installDir = filepath.Join(wt, installDir)
		}
		// The preflight may only run inside the same copy the sandbox grants:
		// a planner directory outside the worktree is a refusal, never a
		// widened boundary.
		if !containsPath(wt, installDir) {
			return fmt.Errorf("dependency planner: install directory %s is outside the checkout; refusing the preflight", t.checkDiagnostic(installDir))
		}
		dir = installDir
	}
	pf := &checkPreflight{Command: oneLine(t.redactCheckText(strings.Join(installArgv, " ")))}
	report.Preflight = pf
	// The install command resolves its own toolchain through the same
	// preparation contract and requirement as the check itself; its
	// selections are recorded as the preflight's tool facts.
	ctx, env, terr := t.prepareToolchainEnv(ctx, wt, tmp, env, stageWritable)
	if terr != nil {
		pf.Outcome = CheckStartFailed
		pf.Cause = t.checkDiagnostic(terr.Error())
		return terr
	}
	toolResult, terr := t.prepareToolchain(ctx, installArgv, wt, tmp, env, stageWritable, nil, requirement)
	if terr != nil {
		pf.Outcome = CheckStartFailed
		pf.Cause = t.checkDiagnostic(terr.Error())
		return terr
	}
	defer toolResult.Close()
	for _, sel := range toolResult.Selections {
		pf.Tools = append(pf.Tools, checkToolFact{Tool: string(sel.Tool), Version: sel.Version, Source: sel.Source, Entry: sel.Entry})
	}
	installEnv := append(overrideEnv(checkBaseEnv(), toolResult.Additions), append(env, toolResult.Additions...)...)
	installEnv = append(installEnv, stageEnv...)
	started := time.Now()
	// The preflight's own selected tools are explicit read grants too (#1021).
	cmd, waitStarted, err := build(withToolReadGrants(ctx, toolResult.Selections), toolResult.Launch, dir, writable, installEnv, false)
	if err != nil {
		pf.Outcome = CheckStartFailed
		pf.Cause = t.checkDiagnostic(err.Error())
		return err
	}
	cmd.Stdin = strings.NewReader("")
	watch, startErr := attachSandboxDrain(cmd, io.Discard, io.Discard, waitStarted)
	if startErr != nil {
		pf.Outcome = CheckStartFailed
		pf.Cause = t.checkDiagnostic(startErr.Error())
		return startErr
	}
	waitErr, drained := watch.wait()
	if drained.interrupted && waitErr == nil {
		waitErr = drained.err
	}
	duration := time.Since(started).Milliseconds()
	pf.DurationMS = &duration
	if waitErr != nil {
		pf.Outcome = CheckFailed
		code := cmd.ProcessState.ExitCode()
		pf.ExitCode = &code
		pf.Cause = t.checkDiagnostic(waitErr.Error())
		return fmt.Errorf("install command %q exited %d", pf.Command, code)
	}
	code := 0
	pf.Outcome = CheckPassed
	pf.ExitCode = &code
	// A successful restore is the only launch precondition: the configured
	// check starts on this same invocation, and retry decisions stay with
	// the next safe command — no second planner read gates the launch here
	// (optional platform packages may legitimately stay absent).
	return nil
}

// sameArgv compares two argv slices element-wise.
func sameArgv(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// isNpmRestoreArgv reports whether an argv is the locked npm restore form
// (npm ci/install with --ignore-scripts) the planner may return for an
// automatic preflight: the project's own install entries are never wrapped,
// and nothing else may run automatically.
func isNpmRestoreArgv(argv []string) bool {
	if len(argv) < 2 || argv[0] != "npm" {
		return false
	}
	switch argv[1] {
	case "ci", "install":
	default:
		return false
	}
	for _, a := range argv[2:] {
		if a == "--ignore-scripts" {
			return true
		}
	}
	return false
}
