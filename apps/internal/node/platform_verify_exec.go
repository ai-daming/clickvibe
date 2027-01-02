package node

// Platform-verify command execution (#828): the requested acceptance
// commands run in the isolated attempt workspace with a scrubbed
// environment, one bound each, and every outcome is reported explicitly —
// an executed command is never downgraded to untested, and a command that
// never started is never reported as passed or failed.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

const (
	// verifyLeaseMargin reserves time for the receipt POST itself inside
	// the lease window; commands are never started in the margin.
	verifyLeaseMargin = 15 * time.Second

	// verifyCommandTimeout is the hard per-command ceiling even when the
	// lease window is wider; a wedged acceptance command still ends.
	verifyCommandTimeout = 10 * time.Minute

	// verifyMaxOutput bounds the captured command output kept as a failure
	// cause; it never carries chat or model output, only the command's own
	// diagnostics, redacted on the way into the receipt.
	verifyMaxOutput = 4 << 10
)

// executePlatformVerify fetches the pinned candidate and runs the requested
// commands. It always returns a structurally valid receipt: every execution
// outcome is explicit, never a silent pass.
func (c *Client) executePlatformVerify(ctx context.Context, dir string, claim *p.PlatformVerifyClaim) *p.PlatformVerifyReceipt {
	req := claim.Request
	work, err := c.fetchVerifyCandidate(ctx, dir, claim)
	if err != nil {
		return untestedVerifyReceipt(req, claim,
			"candidate fetch failed: "+p.DiagnosticTail(err.Error()), nil)
	}
	// One attempt-scoped managed scratch root outside the checkout carries
	// the managed HOME and TMPDIR of every command of this attempt; it is
	// granted writable to the sandbox explicitly and removed when the
	// attempt ends, so the ambient managed TMPDIR and prior attempts are
	// never written and never read.
	scratch, err := os.MkdirTemp("", "cv-verify-")
	if err != nil {
		return untestedVerifyReceipt(req, claim,
			"attempt scratch: "+p.DiagnosticTail(err.Error()), nil)
	}
	defer os.RemoveAll(scratch)
	// A configured managed cache seeds the attempt's private HOME from this
	// project's baseline. Commands are member supplied, so this path only
	// reads the baseline and never promotes artifacts back into it.
	if project := req.Binding.Project; project != "" {
		if cachePath := gocache.FromContext(ctx); cachePath != "" {
			var closeHome func()
			var perr error
			ctx, closeHome, perr = prepareVerifyProjectHome(ctx, cachePath, project, work, scratch)
			if closeHome != nil {
				defer closeHome()
			}
			if perr != nil {
				logger := c.bgLog
				if logger == nil {
					logger = slog.Default()
				}
				logger.Warn("platform verify project HOME prepare failed",
					"request", req.RequestID,
					"err", p.ExecutionDiagnosticSummary(perr.Error(), p.PlatformVerifyMaxGapRunes))
			}
		}
	}
	env, toolPath, err := verifyAttemptEnv(work, scratch)
	if err != nil {
		return untestedVerifyReceipt(req, claim, p.DiagnosticTail(err.Error()), nil)
	}
	// The runner's managed shared tool cache is validated, owned and leased
	// once per attempt; a refused or unconfigured cache never downloads.
	cache, closeCache := verifyToolCache(gocache.FromContext(ctx), work, scratch)
	defer closeCache()
	results := make([]p.PlatformVerifyCommandResult, 0, len(req.Commands))
	var gaps []string
	ranAny := false
	var startedAt, endedAt time.Time
	for _, cmd := range req.Commands {
		left := time.Until(claim.LeaseUntil) - verifyLeaseMargin
		if ctx.Err() != nil {
			left = 0
		}
		if left <= 0 {
			cause := "verification lease window closed before the command started"
			if ctx.Err() != nil {
				cause = "runner is shutting down before the command started"
			}
			results = append(results, untestedVerifyCommand(cmd, cause))
			gaps = append(gaps, "not started on this platform: "+cmd.Name)
			continue
		}
		res := runVerifyCommand(ctx, work, scratch, env, toolPath, cmd, cache, min(left, verifyCommandTimeout))
		if res.Outcome != p.PlatformVerifyUntested {
			if !ranAny {
				startedAt = res.StartedAt
				ranAny = true
			}
			endedAt = res.EndedAt
		} else if label, detail, ok := verifyPreStartGap(res.Cause); ok {
			// A typed pre-start gap: the platform was available, the
			// command never started because a named prerequisite is
			// missing/conflicting or dependency preparation failed. It
			// stays distinct from a lease-closed skip and from any real
			// command exit in the gaps, and names the command and detail.
			gaps = append(gaps, p.ExecutionDiagnosticSummary(label+": "+cmd.Name+": "+detail, p.PlatformVerifyMaxGapRunes))
		}
		results = append(results, res)
	}
	outcome := p.PlatformVerifyOutcome(results)
	receipt := &p.PlatformVerifyReceipt{
		RequestID: req.RequestID,
		Binding:   req.Binding,
		Attempt:   claim.Attempt,
		Actual:    p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH},
		Entry:     p.PlatformVerifyEntry,
		Scope:     req.Scope,
		Outcome:   outcome,
		Commands:  results,
		Gaps:      gaps,
	}
	if ranAny {
		receipt.StartedAt, receipt.EndedAt = startedAt.UTC(), endedAt.UTC()
	}
	switch outcome {
	case p.PlatformVerifyFailed:
		receipt.Cause = failedVerifyCause(results)
	case p.PlatformVerifyUntested:
		receipt.Cause = untestedVerifyCause(results)
	}
	return receipt
}

// verifyAttemptEnv composes the acceptance environment through the shared
// procenv foundation (#1015): an allowlisted base environment built from the
// host (credentials and shell/config injection vectors dropped), a controlled
// PATH of absolute authorized tool directories with real executable lookup,
// and the managed HOME/TMPDIR/XDG entries pointing into the attempt's own
// scratch root. The host environment itself is never handed to the command.
func verifyAttemptEnv(work, scratch string) (env, toolPath []string, err error) {
	entries, err := procenv.Prepare(filepath.Join(scratch, "home"), filepath.Join(scratch, "tmp"))
	if err != nil {
		return nil, nil, fmt.Errorf("managed verification environment: %w", err)
	}
	toolPath = procenv.ControlledPath(work, nil, filepath.SplitList(os.Getenv("PATH")))
	env = procenv.BaseEnv(os.Environ(), toolPath)
	for _, key := range []string{"HOME", "USERPROFILE", "TMPDIR", "TEMP", "TMP",
		"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME"} {
		env = verifyEnvWithout(env, key)
	}
	env = append(env, entries...)
	return append(env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "LC_ALL=C"), toolPath, nil
}

// verifyEnvWithout removes one variable from a composed environment.
func verifyEnvWithout(env []string, key string) []string {
	prefix := key + "="
	return slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, prefix) })
}

// verifySandboxArgv is the per-platform acceptance-command filesystem
// boundary; see platform_verify_exec_sandbox_linux.go (fsbox) and
// platform_verify_exec_sandbox_other.go (team sandbox).
// On macOS the boundary keeps the #1016 contract: the command's exact
// selected executable is granted as an explicit read grant — team
// .SandboxExecutable's resolution of the already selected argv[0], so the
// granted file is the file the exec runs. The sandbox grants the working
// directory itself; no extra writable directory is ever added, so the
// ambient TMPDIR — which on a managed worker hosts every sibling attempt's
// workspace — stays out of reach.

// verifyCommandLauncher starts the already-isolated argv through the
// platform process-group launcher. It is a variable so a failure-path test
// can prove the plain launcher is never called when isolation is refused.
var verifyCommandLauncher = func(ctx context.Context, argv ...string) *exec.Cmd {
	return verifyCommandContext(ctx, argv...)
}

// Typed pre-start untested cause prefixes. Each names a distinct preparation
// stage where nothing of the requested command started, so a receipt can
// keep the item, stage and skipped command instead of conflating them with a
// real command exit or an environment exemption.
const (
	verifyMissingPrefix    = "pre-start missing prerequisite: "
	verifyConstraintPrefix = "pre-start constraint conflict: "
	verifyPrepPrefix       = p.PlatformVerifyPreparationCause

	// The two host-side isolation refusal phases: the filesystem boundary
	// could not be established, or the sandbox wrapper itself refused to
	// apply it before the requested command started. Both are environment
	// gaps, not test failures, so their results stay untested and an
	// explicit replay may re-verify them once the host can isolate again.
	verifyIsolationPrefix = "filesystem isolation unavailable: "
	verifyLaunchPrefix    = "sandboxed launch: "
)

// verifyPreStartGap splits one typed pre-start cause into its gap label and
// bounded detail. A non-typed untested cause (a lease-closed skip or runner
// shutdown) is not a preparation gap.
func verifyPreStartGap(cause string) (label, detail string, ok bool) {
	for _, k := range []struct{ prefix, label string }{
		{verifyMissingPrefix, "missing prerequisite before start"},
		{verifyConstraintPrefix, "constraint conflict before start"},
		{verifyPrepPrefix, "preparation failed before start"},
		{verifyIsolationPrefix, "filesystem isolation unavailable before start"},
		{verifyLaunchPrefix, "sandboxed launch refused before start"},
	} {
		if strings.HasPrefix(cause, k.prefix) {
			return k.label, strings.TrimPrefix(cause, k.prefix), true
		}
	}
	return "", "", false
}

// preStartVerifyCommand records one requested command that never started
// because a typed pre-start condition blocked it. Both the phase head and
// the trailing cause stay in the bounded cause.
func preStartVerifyCommand(cmd p.PlatformVerifyCommand, prefix, detail string) p.PlatformVerifyCommandResult {
	return p.PlatformVerifyCommandResult{
		Name:    cmd.Name,
		Argv:    cmd.Argv,
		Outcome: p.PlatformVerifyUntested,
		Cause:   p.ExecutionDiagnosticSummary(prefix+detail, 400),
	}
}

// classifyVerifyPreparationError maps a typed pre-start preparation error
// to an explicit untested result. *execprep.MissingError names the missing
// tool/cache/stage; *execprep.ConstraintError names conflicting candidate
// declarations; neither means the requested command ran.
func classifyVerifyPreparationError(cmd p.PlatformVerifyCommand, err error) p.PlatformVerifyCommandResult {
	var missing *execprep.MissingError
	if errors.As(err, &missing) {
		return preStartVerifyCommand(cmd, verifyMissingPrefix, err.Error())
	}
	var conflict *execprep.ConstraintError
	if errors.As(err, &conflict) {
		return preStartVerifyCommand(cmd, verifyConstraintPrefix, err.Error())
	}
	return failedBeforeStartVerifyCommand(cmd, "execution preparation: "+err.Error())
}

// verifyEntryFor builds the checkenv entry for one requested command whose
// actual working directory is the candidate checkout root.
func verifyEntryFor(argv []string) checkenv.Entry {
	return checkenv.Entry{Index: 0, Argv: append([]string(nil), argv...), Dir: "."}
}

// runVerifyCommand executes one requested command in the candidate checkout
// under one bound. The command's declared requirements are derived fresh
// from the actual candidate checkout, and its managed toolchain is prepared
// through the shared execprep contract first: preparation probes and selects
// but never starts anything, so a typed *MissingError or *ConstraintError is
// reported as an explicit pre-start untested result — never as a real
// command exit and never as passed. A command that starts records its real
// window and exit code, with StartedAt taken only at the actual launch after
// every probe; a kill by the bound is failed with the bounded output as
// cause — an executed command is never downgraded to untested.
func runVerifyCommand(ctx context.Context, work, scratch string, env, toolPath []string, cmd p.PlatformVerifyCommand, cache execprep.CacheSource, bound time.Duration) p.PlatformVerifyCommandResult {
	if len(cmd.Argv) == 0 || cmd.Argv[0] == "" {
		return failedBeforeStartVerifyCommand(cmd, "empty acceptance command argv")
	}
	// One absolute bound starts here, at the beginning of preparation, and
	// covers requirement resolution, host probing, release acquisition,
	// the companion-npm probe, the locked restore and the original command
	// together — never a fresh window per stage on top of the lease.
	deadline := time.Now().Add(bound)
	pctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	entry := verifyEntryFor(cmd.Argv)
	requirement, err := execprep.Resolve(pctx, work, entry)
	if err != nil {
		return classifyVerifyPreparationError(cmd, err)
	}
	// A wrapped command (a shell script, a `sh -c` string) may provably
	// invoke Go/Node through the shared tracer; those families are prepared
	// additively so the wrapper dispatches to the candidate's declared
	// toolchain, while the wrapper argv itself stays untouched — only a
	// bare argv[0] naming a family is ever pinned.
	extra := team.CheckEntryFamilies(pctx, work, entry)
	accepted, err := prepareVerifyCommand(pctx, work, scratch, env, cmd.Argv, requirement, extra, cache)
	if err != nil {
		return classifyVerifyPreparationError(cmd, err)
	}
	defer accepted.Close()
	tools := verifyToolEvidence(accepted)
	// A managed family rewrote argv[0] to the exact resolved binary only
	// when the bare argv[0] named that family; a wrapper or path-qualified
	// command keeps the original argv and is resolved against the
	// controlled PATH as before — extra families alone never skip wrapper
	// executable resolution.
	argv := append([]string(nil), accepted.Launch...)
	cmdEnv := append(slices.Clone(env), accepted.Additions...)
	if len(argv) > 0 && argv[0] == cmd.Argv[0] {
		exe0, lookupErr := lookupVerifyExecutable(argv[0], work, toolPath)
		if lookupErr != nil {
			// The diagnostic names the requested tool exactly as it was
			// asked for (a checkout-relative ./tool keeps its relative
			// form) and goes through the same sanitization as the phase,
			// so the lookup failure stays attributable without leaking
			// the failing path.
			return failedBeforeStartVerifyCommand(cmd, "tool lookup "+cmd.Argv[0]+": "+lookupErr.Error())
		}
		argv = append([]string{exe0}, argv[1:]...)
	}
	// The only writable locations beyond the workspace itself are the
	// attempt's own managed scratch root (carrying its HOME and TMPDIR);
	// the ambient TMPDIR — which on a managed worker hosts every sibling
	// attempt's workspace — stays out of reach.
	readable, err := verifyReadGrants(accepted, work, scratch)
	if err != nil {
		return refusedBeforeStartVerifyCommand(cmd, verifyIsolationPrefix+err.Error())
	}
	boxed, err := verifySandboxArgv(pctx, argv, work, []string{scratch}, toolPath, readable)
	if err != nil {
		// A deterministic policy refusal of the requested command itself
		// (procenv.ToolPolicyError: an unauthorized selected executable,
		// rejected by the trust boundary alone) is an explicit failed
		// request — the platform WAS available and identical inputs can
		// never succeed on replay, so it must not answer as "not tested
		// here". A boundary that could not be established stays a host
		// environment gap (#1131-style managed hosts refuse sandbox-exec):
		// the result stays untested with the refusal phase and bounded
		// cause, and an explicit replay of the same request re-verifies it
		// once the host isolates again. Other input refusals of the command
		// (empty argv, tool lookup) keep their explicit failure below.
		var toolPolicy *procenv.ToolPolicyError
		if errors.As(err, &toolPolicy) {
			return failedBeforeStartVerifyCommand(cmd, "tool policy refusal: "+err.Error())
		}
		return refusedBeforeStartVerifyCommand(cmd, verifyIsolationPrefix+err.Error())
	}
	// A provably authorized npm consumer entry whose current lockfile is
	// not installed in this fresh candidate plans one locked restore. It
	// runs through the same prepared toolchain, environment and sandbox
	// identity as the requested command; on success the original command
	// runs directly once, and on failure the original command does not run
	// and the preparation failure is reported separately (no retry loop).
	restoreArgv, restoreDir, planErr := execprep.LockedNPMInstall(pctx, work, entry)
	if planErr != nil {
		return failedBeforeStartVerifyCommand(cmd, "dependency preparation plan: "+planErr.Error())
	}
	if !slices.Equal(restoreArgv, cmd.Argv) {
		if len(restoreArgv) == 0 {
			return preStartVerifyCommand(cmd, verifyPrepPrefix, "dependency restore planner returned no argv; original command did not run")
		}
		if filepath.Clean(restoreDir) != filepath.Clean(work) {
			return preStartVerifyCommand(cmd, verifyPrepPrefix,
				fmt.Sprintf("dependency restore directory %s differs from the requested command working directory %s; original command did not run", restoreDir, work))
		}
		restoreLaunch := append([]string(nil), restoreArgv...)
		// The restore runs the selected npm only when the requested entry's
		// own family was pinned; extra/wrapper families must not replace the
		// restore argv's explicit command.
		if len(accepted.Launch) > 0 && accepted.Launch[0] != cmd.Argv[0] {
			restoreLaunch[0] = accepted.Launch[0]
		} else {
			exe0, lookupErr := lookupVerifyExecutable(restoreLaunch[0], work, toolPath)
			if lookupErr != nil {
				return preStartVerifyCommand(cmd, verifyPrepPrefix,
					"dependency restore tool lookup "+restoreLaunch[0]+": "+lookupErr.Error()+"; original command did not run")
			}
			restoreLaunch[0] = exe0
		}
		restoreBoxed, rerr := verifySandboxArgv(pctx, restoreLaunch, work, []string{scratch}, toolPath, readable)
		if rerr != nil {
			return preStartVerifyCommand(cmd, verifyPrepPrefix,
				"dependency restore filesystem isolation unavailable: "+rerr.Error()+"; original command did not run")
		}
		restoreRes := runVerifyPrepared(pctx, work, restoreBoxed, cmdEnv, p.PlatformVerifyCommand{Name: "npm-restore", Argv: restoreArgv}, deadline, bound)
		restore := verifyRestoreEvidence(restoreArgv, restoreRes)
		if restoreRes.Outcome != p.PlatformVerifyPassed {
			detail := fmt.Sprintf("dependency restore %s", strings.Join(restoreArgv, " "))
			if restoreRes.ExitCode != nil {
				detail += fmt.Sprintf(" (exit %d)", *restoreRes.ExitCode)
			}
			if restoreRes.Cause != "" {
				detail += ": " + restoreRes.Cause
			}
			detail += "; original command did not run"
			res := preStartVerifyCommand(cmd, verifyPrepPrefix, detail)
			res.Restore = restore
			return res
		}
		if !time.Now().Before(deadline) || ctx.Err() != nil {
			res := preStartVerifyCommand(cmd, verifyPrepPrefix,
				"verification bound elapsed during dependency restore "+strings.Join(restoreArgv, " ")+" before the command started; original command did not run")
			res.Restore = restore
			return res
		}
		res := runVerifyPrepared(pctx, work, boxed, cmdEnv, cmd, deadline, bound)
		res.Restore = restore
		res.Tools = tools
		return res
	}
	res := runVerifyPrepared(pctx, work, boxed, cmdEnv, cmd, deadline, bound)
	res.Tools = tools
	return res
}

// verifyToolEvidence renders one command's actually selected toolchain
// facts as bounded, sanitized optional receipt evidence: target and probed
// actual versions, the host/managed source and the absolute entry that
// really launches. An unverified actual stays empty instead of copying the
// target, so evidence never presents a chosen version as a measured one.
func verifyToolEvidence(accepted execprep.Result) []p.PlatformVerifyToolEvidence {
	if len(accepted.Selections) == 0 {
		return nil
	}
	tools := make([]p.PlatformVerifyToolEvidence, 0, len(accepted.Selections))
	for _, sel := range accepted.Selections {
		tools = append(tools, p.PlatformVerifyToolEvidence{
			Tool:    p.DiagnosticTail(string(sel.Tool)),
			Version: p.DiagnosticTail(sel.Version),
			Actual:  p.DiagnosticTail(sel.ActualVersion),
			NPM:     p.DiagnosticTail(sel.NPMVersion),
			Source:  sel.Source,
			Entry:   p.DiagnosticTail(sel.Entry),
		})
	}
	return tools
}

// verifyRestoreEvidence renders the real outcome of one locked restore that
// ran in the candidate checkout as separate optional receipt evidence. The
// restore's own window and exit stay visible even when the requested
// command is untested because the restore failed or the bound elapsed.
func verifyRestoreEvidence(argv []string, res p.PlatformVerifyCommandResult) *p.PlatformVerifyRestoreEvidence {
	if res.StartedAt.IsZero() || res.EndedAt.IsZero() {
		return nil
	}
	return &p.PlatformVerifyRestoreEvidence{
		Argv:      append([]string(nil), argv...),
		Outcome:   res.Outcome,
		StartedAt: res.StartedAt,
		EndedAt:   res.EndedAt,
		ExitCode:  res.ExitCode,
		Cause:     res.Cause,
	}
}

// runVerifyPrepared launches one already isolated command under the shared
// deadline and reports its real execution window and outcome. A command that
// actually started under the boundary keeps its real window and exit as
// evidence — including when the runner is shutting down or the bound expired
// mid-run; an executed command is never downgraded to untested. Only a
// command whose sandbox process verifiably never launched — or whose sandbox
// wrapper verifiably refused to apply the isolation before the command could
// start, proven by the missing runner-owned launch acknowledgement (#1131) —
// is untested with the bounded refusal phase and cause.
func runVerifyPrepared(ctx context.Context, work string, boxed, env []string, cmd p.PlatformVerifyCommand, deadline time.Time, bound time.Duration) p.PlatformVerifyCommandResult {
	cctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	launch, ack, ackErr := verifyLaunchAck(boxed)
	if ackErr != nil {
		// The launch contract could not be established, so nothing of the
		// command ran: this stays a pre-start refusal, never a failed test.
		return refusedBeforeStartVerifyCommand(cmd, verifyLaunchPrefix+"launch acknowledgement unavailable: "+ackErr.Error())
	}
	exe := verifyCommandLauncher(cctx, launch...)
	exe.Dir = work
	exe.Env = env
	if ack != nil {
		// The acknowledgement rides to the wrapped launch on fd 3, a channel
		// separate from the candidate output.
		exe.ExtraFiles = append(exe.ExtraFiles, ack.write)
	}
	var out boundedBuffer
	exe.Stdout, exe.Stderr = &out, &out
	started := time.Now()
	err := exe.Run()
	ended := time.Now()
	ackRes := verifyAckUncertain
	if ack != nil {
		ackRes = ack.settled()
	}
	if exe.Process == nil {
		// The sandbox process itself never launched, so there is no
		// execution window to preserve and no side effect to check.
		if ctx.Err() != nil || cctx.Err() != nil {
			return untestedVerifyCommand(cmd, "the bound elapsed before the sandbox process could launch")
		}
		return refusedBeforeStartVerifyCommand(cmd, verifyLaunchPrefix+err.Error()+": "+p.DiagnosticTail(out.String()))
	}
	res := p.PlatformVerifyCommandResult{
		Name:      cmd.Name,
		Argv:      cmd.Argv,
		StartedAt: started.UTC(),
		EndedAt:   ended.UTC(),
	}
	if err == nil {
		if ack != nil && ackRes != verifyAckSeen {
			// A zero exit without the acknowledgement breaks the launch
			// contract and cannot happen under it; the conservative outcome
			// keeps the receipt non-replayable instead of guessing. An
			// uncertain collection (a retained writer or a read failure) is
			// named as such — it is never dressed up as either an
			// acknowledgement or a proven no-start.
			res.Outcome = p.PlatformVerifyFailed
			code := 0
			res.ExitCode = &code
			if ackRes == verifyAckCleanEOF {
				res.Cause = verifyLaunchPrefix + "the launch exited zero without the runner-owned isolation acknowledgement"
			} else {
				res.Cause = verifyLaunchPrefix + "the launch exited zero and its acknowledgement stayed undetermined (the acknowledgement pipe never settled)"
			}
			return res
		}
		// The process really exited zero; a shutdown racing the end cannot
		// turn an observed success into a failure or a skip.
		res.Outcome = p.PlatformVerifyPassed
		code := 0
		res.ExitCode = &code
		return res
	}
	// The sandbox wrapper process itself may refuse to apply the isolation
	// and exit before the wrapped command ever starts (#1131: a nested
	// sandbox-exec gets sandbox_apply: Operation not permitted). The wrapper
	// had no candidate side effects — the requested command never ran — and
	// the runner-owned launch acknowledgement (written only after the
	// boundary was applied and before the original argv executed) is
	// missing, so the no-start is proven from the launch itself: the
	// candidate cannot have started without the acknowledgement, and it
	// cannot unwrite it. The result is untested with the bounded refusal
	// cause, never a failed test and never a pass. An acknowledgement that
	// was observed keeps every later failure the candidate's own — a
	// started command that prints a wrapper-looking diagnostic is
	// indistinguishable by output but can no longer be mistaken for a
	// refusal. The one case the acknowledgement cannot separate — a boundary
	// that was applied but whose original argv then failed to exec — stays
	// the conservative executed failure below.
	if ack != nil && ackRes != verifyAckSeen {
		if ackRes == verifyAckCleanEOF {
			// The pipe reached EOF without any marker and the reads stayed
			// healthy: the launch resolved with no acknowledgement ever
			// written. The candidate provably never started, so the result
			// is untested and replayable. The cause names the proven fact —
			// a launch that exited before the acknowledgement — and keeps
			// the diagnostic; only when the diagnostic itself shows the
			// wrapper's own sandbox_apply refusal is it labelled as such.
			diag := p.DiagnosticTail(out.String())
			if strings.Contains(out.String(), "sandbox_apply") {
				return refusedBeforeStartVerifyCommand(cmd, verifyLaunchPrefix+
					"the sandbox wrapper refused to apply the filesystem isolation; the command never started: "+diag)
			}
			return refusedBeforeStartVerifyCommand(cmd, verifyLaunchPrefix+
				"the launch exited before the runner-owned isolation acknowledgement; the command never started: "+diag)
		}
		// An uncertain collection can mean a surviving descendant still
		// holds the inherited writer or the pipe read failed. Unknown
		// execution is never turned into a replayable no-start: the
		// conservative outcome keeps the command's own executed failure
		// with its real window and exit.
		res.Outcome = p.PlatformVerifyFailed
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code := exit.ExitCode()
			res.ExitCode = &code
		}
		res.Cause = fmt.Sprintf("the launch exited abnormally and its acknowledgement stayed undetermined (the acknowledgement pipe never settled): %v: %s",
			err, p.DiagnosticTail(out.String()))
		return res
	}
	res.Outcome = p.PlatformVerifyFailed
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code := exit.ExitCode()
		res.ExitCode = &code
	}
	cause := fmt.Sprintf("exited abnormally: %v: %s", err, p.DiagnosticTail(out.String()))
	if errors.Is(cctx.Err(), context.DeadlineExceeded) {
		cause = fmt.Sprintf("killed after the %s bound: %s", bound, p.DiagnosticTail(out.String()))
	} else if cctx.Err() != nil || ctx.Err() != nil {
		cause = "runner is shutting down: " + p.DiagnosticTail(out.String())
	}
	res.Cause = cause
	return res
}

// lookupVerifyExecutable resolves one acceptance-command argv[0] before
// anything starts. A bare name is resolved in the controlled PATH only —
// never the working directory — so an unlisted tool keeps the same refusal
// as before. An explicitly checkout-relative name (./gradlew-style argv the
// protocol accepts) is resolved against the candidate working directory and
// handed to the same executable lookup as an absolute path: the checkout is
// already inside the sandbox boundary, and the lookup still refuses
// anything that is not an actually executable file there. An absolute tool
// stays as configured.
func lookupVerifyExecutable(name, work string, toolPath []string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", errors.New("executable lookup: empty name")
	}
	if strings.ContainsAny(trimmed, "/\\") && !filepath.IsAbs(trimmed) {
		return procenv.ExecutableLookup(filepath.Clean(filepath.Join(work, trimmed)), nil)
	}
	return procenv.ExecutableLookup(trimmed, toolPath)
}

// boundedBuffer keeps only the first verifyMaxOutput bytes of command output.
type boundedBuffer struct{ buf bytes.Buffer }

func (b *boundedBuffer) Write(data []byte) (int, error) {
	if remaining := verifyMaxOutput - b.buf.Len(); remaining > 0 {
		_, _ = b.buf.Write(data[:min(remaining, len(data))])
	}
	return len(data), nil
}

func (b *boundedBuffer) String() string { return b.buf.String() }

// untestedVerifyCommand marks one requested command explicitly unexecuted.
func untestedVerifyCommand(cmd p.PlatformVerifyCommand, cause string) p.PlatformVerifyCommandResult {
	return p.PlatformVerifyCommandResult{
		Name:    cmd.Name,
		Argv:    cmd.Argv,
		Outcome: p.PlatformVerifyUntested,
		Cause:   p.DiagnosticTail(cause),
	}
}

// refusedBeforeStartVerifyCommand marks one requested command explicitly
// untested because the host's filesystem isolation refused before the
// command could start: either the boundary could not be established, or the
// sandbox wrapper itself exited before starting the command. Nothing of the
// command ran, so the result records no execution window and is never a
// failed test — the receipt stays recheckable under the existing replay
// contract. Policy refusals of the command itself (empty argv, tool lookup,
// tool-policy refusal, dependency plan) keep failedBeforeStartVerifyCommand
// below.
func refusedBeforeStartVerifyCommand(cmd p.PlatformVerifyCommand, cause string) p.PlatformVerifyCommandResult {
	return p.PlatformVerifyCommandResult{
		Name:    cmd.Name,
		Argv:    cmd.Argv,
		Outcome: p.PlatformVerifyUntested,
		Cause:   p.ExecutionDiagnosticSummary(cause, 400),
	}
}

// failedBeforeStartVerifyCommand reports one requested command that was
// refused before it started by an input or policy validation (an empty
// acceptance argv, an unlisted or non-executable tool, an invalid dependency
// plan): it is an explicit failure with its bounded cause, never passed and
// never untested — the platform WAS available and the command was not
// allowed to run, so the request cannot be answered as "not tested here"
// either.
func failedBeforeStartVerifyCommand(cmd p.PlatformVerifyCommand, cause string) p.PlatformVerifyCommandResult {
	// The wire contract requires an executed failed command to carry an
	// ordered window; a refused start has zero duration at the refusal.
	now := time.Now().UTC()
	// The callers pass the raw refusal detail ("phase: " + err.Error());
	// this is the single place it is sanitized, collapsed to one line and
	// bounded so the phase that names the refusal stays at the head and the
	// trailing cause stays at the tail even when the failing path alone
	// exceeds one window (#1016).
	return p.PlatformVerifyCommandResult{
		Name:      cmd.Name,
		Argv:      cmd.Argv,
		Outcome:   p.PlatformVerifyFailed,
		StartedAt: now,
		EndedAt:   now,
		Cause:     p.ExecutionDiagnosticSummary(cause, 400),
	}
}

// untestedVerifyReceipt is the failure receipt: nothing ran, every command
// names why, and the bounded cause explains the attempt's fate.
func untestedVerifyReceipt(req p.PlatformVerifyRequest, claim *p.PlatformVerifyClaim, cause string, gaps []string) *p.PlatformVerifyReceipt {
	results := make([]p.PlatformVerifyCommandResult, 0, len(req.Commands))
	for _, cmd := range req.Commands {
		results = append(results, untestedVerifyCommand(cmd, cause))
	}
	if len(gaps) == 0 {
		gaps = []string{"no command started on this platform"}
	}
	return &p.PlatformVerifyReceipt{
		RequestID: req.RequestID,
		Binding:   req.Binding,
		Attempt:   claim.Attempt,
		Actual:    p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH},
		Entry:     p.PlatformVerifyEntry,
		Scope:     req.Scope,
		Outcome:   p.PlatformVerifyUntested,
		Commands:  results,
		Cause:     cause,
		Gaps:      gaps,
	}
}

// untestedVerifyCause folds the untested commands' pre-start/execution
// causes into one bounded receipt cause, so a missing prerequisite or
// failed dependency preparation is visible at the receipt level, not only
// inside one command result.
func untestedVerifyCause(results []p.PlatformVerifyCommandResult) string {
	var parts []string
	seen := map[string]bool{}
	for _, r := range results {
		if r.Outcome == p.PlatformVerifyUntested && r.Cause != "" && !seen[r.Cause] {
			seen[r.Cause] = true
			parts = append(parts, r.Name+": "+r.Cause)
		}
	}
	if len(parts) == 0 {
		return "not every requested command completed on this platform"
	}
	return p.ExecutionDiagnosticSummary(strings.Join(parts, "; "), 400)
}

// failedVerifyCause folds the failed commands' bounded causes into one
// receipt cause line, ordered as the commands ran.
func failedVerifyCause(results []p.PlatformVerifyCommandResult) string {
	var parts []string
	for _, r := range results {
		if r.Outcome == p.PlatformVerifyFailed {
			parts = append(parts, r.Name+": "+r.Cause)
		}
	}
	return p.DiagnosticTail(strings.Join(parts, "; "))
}
