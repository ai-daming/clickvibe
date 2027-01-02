package team

// cv_exec evidence (#642). A member's shell command is one attributable
// evidence record of the shared EvidenceJournal contract, reusing the
// project check's streaming capture: the spool opens and the pre-exec
// report (identity, workdir, commit and dirty state) lands before exec,
// stdout and stderr stream through the same credential redactor into the
// live spool while the command runs, and the final report carries the
// structured exit facts. Everything the command's own contract provides
// stays unchanged: the same sandbox and environment as runIsolated, the
// same whole-stdout return and error wording, the same watchdog tap and
// process-group registration. Capture is fail-open and never re-runs the
// command: without a journal the run is exactly the old path, an
// interrupted capture names its gaps, and the streamed stdout fragments
// are replaced once by the complete redacted stream the caller received —
// exactly one archived copy of each stream.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// runExecEvidence executes one member command with the same isolation,
// environment, return value and error contract as runIsolatedNotify,
// adding the shared evidence capture. journal and ident are supplied by
// the tool handler; a nil journal or an invalid identity disables capture
// fail-open. It never closes the record itself: exactly one record per
// invocation is closed by the handler, which merges the returned bodies —
// the pre-exec report replaced by the structured exit facts, and the
// complete redacted stdout replacing the streamed fragments — and the
// named capture gaps into it.
func (t *team) runExecEvidence(ctx context.Context, argv []string, wt string, env []string, journal EvidenceJournal, ident EvidenceIdent, command string, notify func(int), onOutput func()) (string, map[string]string, []string, error) {
	return t.runExecEvidenceFeedback(ctx, argv, wt, env, journal, ident, command, notify, onOutput, nil)
}

// runExecEvidenceFeedback is runExecEvidence with the #1219 raw-output
// feedback capture; a nil fb behaves exactly like runExecEvidence, so
// direct callers keep their contract.
func (t *team) runExecEvidenceFeedback(ctx context.Context, argv []string, wt string, env []string, journal EvidenceJournal, ident EvidenceIdent, command string, notify func(int), onOutput func(), fb *execFeedback) (string, map[string]string, []string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	startedAt := time.Now()
	hostOS, hostArch := localLaunchPlatform()
	gaps := &checkGapRecorder{}
	useJournal := journal != nil && validEvidenceIdent(ident)
	// Archive availability is a known fact here, so it lands in the gaps
	// instead of being read later as an implied success: an absent journal
	// and an unusable identity are named differently.
	if journal == nil {
		gaps.add("evidence journal unavailable: archive capture disabled")
	} else if !validEvidenceIdent(ident) {
		gaps.add("invalid evidence identity: archive capture disabled")
	}
	var captureJournal EvidenceJournal
	if useJournal {
		captureJournal = journal
		// Open the attributable spool before anything is captured or started.
		_ = journal.EvidenceBegin(ident)
	}
	// The raw dual-output feedback capture (#1219) streams into the
	// member's own TMPDIR ahead of the evidence taps; a nil pointer keeps
	// the plain runExecEvidence contract for direct callers, including the
	// original launcher and no feedback writer at all.
	stdoutTap := &checkStreamWriter{journal: captureJournal, ident: ident, rel: "bodies/stdout.raw", gaps: gaps, diag: t.checkDiagnostic}
	stderrTap := &checkStreamWriter{journal: captureJournal, ident: ident, rel: "bodies/stderr.raw", gaps: gaps, diag: t.checkDiagnostic}
	if useJournal {
		stdoutTap.redactor = newCheckRedactor(t, stdoutTap.emitLocked)
		stderrTap.redactor = newCheckRedactor(t, stderrTap.emitLocked)
	}
	var stdout bytes.Buffer
	out := io.Writer(&stdout)
	errW := io.Writer(&boundedTail{max: textBound})
	if onOutput != nil {
		out, errW = &tappedWriter{w: out, tap: onOutput}, &tappedWriter{w: errW, tap: onOutput}
	}

	// The pre-exec version snapshot: the worktree's commit and dirty state
	// while the member's own workspace is still the live source. A read
	// failure names a gap instead of guessing a clean tree or a commit.
	var commit string
	var dirty *bool
	if useJournal {
		var versionGaps []string
		commit, dirty, _, versionGaps = t.checkVersionSnapshot(ctx, wt)
		for _, g := range versionGaps {
			gaps.add(g)
		}
	}
	report := checkReport{
		Version:    1,
		Status:     "running",
		Phase:      oneLine(t.redactCheckText("tool")),
		Session:    ident.Session,
		Seq:        ident.Seq,
		Member:     ident.Member,
		Role:       ident.Role,
		Delegation: ident.Deleg,
		HostOS:     hostOS,
		HostArch:   hostArch,
		Command:    oneLine(t.redactCheckText(strings.Join(argv, " "))),
		Workdir:    t.checkWorkdirLabel(wt),
		Commit:     commit,
		Dirty:      dirty,
		StartedAt:  startedAt.UTC().Format(time.RFC3339Nano),
		Gaps:       gaps.snapshot(),
	}
	if deadline, ok := ctx.Deadline(); ok {
		ms := deadline.Sub(startedAt).Milliseconds()
		report.TimeoutMS = &ms
	}
	if useJournal {
		if b, err := json.Marshal(report); err == nil {
			if err := journal.EvidenceFragment(ident, "bodies/report.json", b); err != nil {
				gaps.add("capture bodies/report.json: " + t.checkDiagnostic(err.Error()))
			}
		} else {
			gaps.add("encode initial report: " + protocol.Diagnostic(err.Error()))
		}
	}

	final := func() map[string]string {
		// Flush any held trailing redaction candidate and pending batched
		// bytes, so the live spool contains every byte and any flush failure
		// is a named gap before the handler closes the record.
		stdoutTap.flush()
		stderrTap.flush()
		report.Gaps = gaps.snapshot()
		bodies := map[string]string{}
		if len(stdout.Bytes()) > 0 {
			// stdout is already kept whole for the existing return contract:
			// writing the redacted complete stream once at the end replaces
			// the streamed fragments, so exactly one complete copy is
			// archived even if a live fragment failed transiently. The raw
			// bytes returned to the caller are untouched.
			bodies["bodies/stdout.raw"] = string(checkRedactedBytes(t, stdout.Bytes()))
		}
		if b, err := json.Marshal(report); err == nil {
			bodies["bodies/report.json"] = string(b)
		} else {
			gaps.add("encode report: " + protocol.Diagnostic(err.Error()))
			report.Gaps = gaps.snapshot()
		}
		// Same wiring as the project check: one execution fact copied from
		// the finalized report, fail-open and gate-free. It is recorded after
		// the final archive body is built, so any encode gap the archive pass
		// named is already in the report and no archive success is inferred.
		t.recordExecObservation(observationFromReport(&report))
		return bodies
	}
	finish := func(outcome, cause string, started bool, exitCode *int, signal string, signalNumber *int) {
		endedAt := time.Now()
		report.Status = "complete"
		report.Outcome = outcome
		report.Started = &started
		report.EndedAt = endedAt.UTC().Format(time.RFC3339Nano)
		duration := endedAt.Sub(startedAt).Milliseconds()
		report.DurationMS = &duration
		report.ExitCode = exitCode
		report.Signal = signal
		report.SignalNumber = signalNumber
		report.Cause = cause
		report.StdoutBytes = stdoutTap.bytes.Load()
		report.StderrBytes = stderrTap.bytes.Load()
	}
	startFailure := func(err error) {
		outcome, ctxCause, _ := checkInterruption(ctx)
		if outcome == "" {
			outcome = CheckStartFailed
			ctxCause = t.checkCause("start failed: " + err.Error())
		}
		gaps.add("no exit status: the process did not start")
		finish(outcome, ctxCause, false, nil, "", nil)
		// The feedback capture never started either: close it and leave no
		// exit claim, so a later reply keeps the plain failure shape.
		fb.finish(nil, "", true, 0)
	}

	// Identical isolation and environment to runIsolatedNotify: the
	// constructed launch is built once by the platform boundary from the
	// authorized argv, workspace and filtered environment — one-shot, no
	// endpoint, no duplex input. A construction failure is reported as the
	// boundary built it, and the command is never run unwrapped.
	// Managed toolchain entry (#1021): the member shell command resolves its
	// own managed Go/Node family entry through the shared preparation before
	// anything starts, so an empty or incompatible host PATH cannot run a
	// different binary than the prepared one; the member's own TMPDIR (the
	// private environment tree memberEnv composed) hosts a provisioned
	// run's private config, and the default releases apply — a member shell
	// command has no per-entry declared requirement. A typed missing
	// prerequisite fails before exec and nothing is started.
	toolTmp := envTmpDir(env, filepath.Join(t.dir, "tmp", ident.Member))
	// Fresh per-invocation requirement (#1021): each Shell request derives
	// its own toolchain requirement from the current copy at the moment it
	// runs — a declaration changed since the previous invocation is seen by
	// the very next safe command — through the same shared contract the
	// configured checks use. The entry is not a configured check, so it
	// carries a sentinel index and the exact live argv; the user-provided
	// argv stays the reported command. A typed provably-unsatisfiable
	// derivation refuses the start; every other resolution problem is
	// fail-open with the default releases.
	requirement, requirementErr := checkEntryRequirement(ctx, wt, checkenv.Entry{Index: -1, Argv: append([]string(nil), argv...), Dir: "."})
	if requirementErr != nil {
		err := fmt.Errorf("toolchain requirement: %s", t.checkDiagnostic(requirementErr.Error()))
		startFailure(err)
		return "", final(), gaps.snapshot(), err
	}
	// Provable wrapper families (issue #1021): a member shell command may
	// invoke go/node/npm through a wrapper script or command string; the
	// same static trace proves those invocations from the current copy and
	// the preparation prepares them additively — the user argv stays the
	// report and launch wrapper.
	families := CheckEntryFamilies(ctx, wt, checkenv.Entry{Index: -1, Argv: append([]string(nil), argv...), Dir: "."})
	ctx, env, terr := t.prepareToolchainEnv(ctx, wt, toolTmp, env, nil)
	if terr != nil {
		startFailure(terr)
		return "", final(), gaps.snapshot(), terr
	}
	toolResult, terr := t.prepareToolchain(ctx, argv, wt, toolTmp, env, nil, families, requirement)
	if terr != nil {
		startFailure(terr)
		return "", final(), gaps.snapshot(), terr
	}
	defer toolResult.Close()
	for _, sel := range toolResult.Selections {
		report.Tools = append(report.Tools, checkToolFact{Tool: string(sel.Tool), Version: sel.Version, Source: sel.Source, Entry: sel.Entry, Actual: sel.ActualVersion, NPM: sel.NPMVersion})
	}
	launchArgv, toolEnv := toolResult.Launch, toolResult.Additions
	// Fixed launcher replacement (#1219): the member shell command still
	// derives its toolchain and its archived report from the original
	// sh -c argv, but the process that actually starts is bash in POSIX
	// mode with pipefail, so a failed pipeline stage is the command's real
	// exit. No language, tool or command is matched; Windows keeps its own
	// launcher unchanged.
	if fb != nil && (runtime.GOOS == "darwin" || runtime.GOOS == "linux") {
		if len(argv) == 3 && argv[0] == "sh" && argv[1] == "-c" {
			launchArgv = []string{"/bin/bash", "--posix", "-o", "pipefail", "-c", argv[2]}
		}
	}
	// The selected tools' validated release directories / exact host entry
	// files travel as explicit read grants to the boundary (#1021); a
	// wrapper-dispatched go/node/npm inside the shell must be able to exec
	// and load under the macOS default-deny read boundary. Nothing
	// writable is added.
	ctx = withToolReadGrants(ctx, toolResult.Selections)
	cmd, waitStarted, err := sandboxCommand(ctx, launchArgv, wt, writableDirs(env), append(overrideEnv(procBaseEnv(), toolEnv), append(overrideEnv(env, toolEnv), toolEnv...)...), false)
	if err != nil {
		startFailure(err)
		return "", final(), gaps.snapshot(), err
	}
	// Diagnostics keep the constructed command's own label: the wrapper on
	// Unix, the authorized tool on Windows — winproc's private parameters
	// never reach a cause.
	wrapper := filepath.Base(diagArgvOf(cmd, launchArgv)[0])

	cmd.Stdin = strings.NewReader("")
	// Both streams observe the raw bytes (count, watchdog tap) and stream
	// through the credential redactor into the live spool; the shared bounded
	// drain names an interrupted post-exit drain for both exit statuses.
	// fb is written first so the private log sees the raw bytes before any
	// capture tap; it joins the writers only when the feedback capture is
	// actually enabled.
	var outStream, errStream io.Writer
	if fb != nil {
		outStream = io.MultiWriter(out, fb, stdoutTap)
		errStream = io.MultiWriter(errW, fb, stderrTap)
	} else {
		outStream = io.MultiWriter(out, stdoutTap)
		errStream = io.MultiWriter(errW, stderrTap)
	}
	startedProc := false

	var waitErr error
	var drain drainResult
	watch, startErr := attachSandboxDrain(cmd, outStream, errStream, waitStarted)
	if startErr != nil {
		// Keep the exact failure shape runModelCommandWithStdout produces,
		// plus the launcher's own stderr reason: the confirmation error
		// only names the confirmation itself, and the restricted launcher
		// writes the real start cause — a missing interpreter, arguments it
		// cannot pass — to stderr, which the reclaim before this point has
		// already drained into the bounded tail. Redaction runs before the
		// cut, with the same rules the spooled streams used, so neither the
		// report nor the caller carries a credential.
		causeSource := startErr.Error()
		if tail := boundedTailBytes(errW); len(tail) > 0 {
			causeSource += "\n" + string(tail)
		}
		scrubbed := checkRedactedBytes(t, []byte(causeSource))
		e := fmt.Errorf("%s: %s", wrapper, redactSecrets(tailLine(string(scrubbed))))
		if protocol.TransientWording(startErr.Error()) {
			e = &transientCommand{err: e}
		}
		startFailure(e)
		return stdout.String(), final(), gaps.snapshot(), e
	}
	startedProc = true
	if notify != nil {
		notify(watch.cmd.Process.Pid)
	}
	waitErr, drain = watch.wait()
	err = waitErr
	drainInterrupted := drain.interrupted
	if drainInterrupted && err == nil {
		// A successful exit still must not pass when its output drain was cut
		// off; the drain cause becomes the command's failure.
		err = drain.err
	}

	exitCode, signalName, signalNumber := checkProcessExit(cmd.ProcessState)
	// The exact exit observed by checkProcessExit feeds the feedback reply;
	// it is never parsed back out of error text.
	fb.finish(exitCode, signalName, drainInterrupted || ctx.Err() != nil, stderrTap.bytes.Load())
	var drainCauseText string
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			ee.Stderr = boundedTailBytes(errW)
		}
		tail := boundedTailBytes(errW)
		if drainInterrupted {
			gaps.add(t.checkDrainGap(drain.err))
			drainCauseText = checkDrainCauseSource(tail, drain.err)
			reason := checkDrainReason + ": " + drain.err.Error()
			if len(tail) > 0 {
				reason += "\n" + string(tailCut(sanitizeUTF8(string(tail)), textBound/2))
			}
			scrubbed := checkRedactedBytes(t, []byte(reason))
			e := fmt.Errorf("%s: %s", wrapper, redactSecrets(string(scrubbed)))
			if protocol.TransientWording(reason) {
				e = &transientCommand{err: e}
			}
			err = e
		} else {
			causeSource := err.Error()
			if len(tail) > 0 {
				causeSource += "\n" + string(tail)
			}
			// The archive-boundary exact replacements run before the tail is cut,
			// so the credential environment values the command printed leave with
			// the same rules its spooled streams used; the returned error — and
			// the tool record's cause built from it — carries none of them.
			scrubbed := checkRedactedBytes(t, []byte(causeSource))
			e := fmt.Errorf("%s: %s", wrapper, redactSecrets(tailLine(string(scrubbed))))
			if protocol.TransientWording(causeSource) {
				e = &transientCommand{err: e}
			}
			err = e
		}
	}

	if outcome, ctxCause, ctxGap := checkInterruption(ctx); outcome != "" {
		// A context stop is never a successful command. Capture is fail-open
		// and the returned error is left exactly as the old path returned it.
		if !startedProc {
			gaps.add("no exit status: the process did not start")
		} else if ctxGap != "" {
			gaps.add(ctxGap)
		}
		finish(outcome, ctxCause, startedProc, exitCode, signalName, signalNumber)
		return stdout.String(), final(), gaps.snapshot(), err
	}
	if err != nil {
		tag := "failed"
		if drainInterrupted {
			tag = checkDrainTag(exitCode, signalName)
		} else if exitCode != nil {
			tag = fmt.Sprintf("exit %d", *exitCode)
		} else if signalName != "" {
			tag = "signal " + signalName
		}
		causeText := err.Error()
		if drainInterrupted {
			causeText = drainCauseText
		}
		finish(CheckFailed, t.checkCauseWithTag(causeText, tag), startedProc, exitCode, signalName, signalNumber)
		return stdout.String(), final(), gaps.snapshot(), err
	}
	finish(CheckPassed, "", startedProc, exitCode, signalName, signalNumber)
	return stdout.String(), final(), gaps.snapshot(), nil
}

// boundedTailBytes reads back the diagnostic tail a *boundedTail holds;
// a writer that is not a bounded tail (never the case here) reads empty.
func boundedTailBytes(w io.Writer) []byte {
	if b, ok := w.(*boundedTail); ok {
		return b.bytes()
	}
	if t, ok := w.(*tappedWriter); ok {
		return boundedTailBytes(t.w)
	}
	return nil
}
