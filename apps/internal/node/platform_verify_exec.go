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
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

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
	env, toolPath, err := verifyAttemptEnv(work, scratch)
	if err != nil {
		return untestedVerifyReceipt(req, claim, p.DiagnosticTail(err.Error()), nil)
	}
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
		res := runVerifyCommand(ctx, work, scratch, env, toolPath, cmd, min(left, verifyCommandTimeout))
		if res.Outcome != p.PlatformVerifyUntested {
			if !ranAny {
				startedAt = res.StartedAt
				ranAny = true
			}
			endedAt = res.EndedAt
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
		receipt.Cause = "not every requested command completed on this platform"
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

// verifySandboxArgv wraps one acceptance command in the same filesystem
// boundary the team launches use (team.SandboxArgvRead): the working
// directory and the attempt scratch root stay writable, and the explicit
// read grants carry the actual tool's installation when it lies under the
// personal home (#1016). No extra writable directory is ever added, so the
// ambient TMPDIR — which
// on a managed worker hosts every sibling attempt's workspace — stays out
// of reach.
var verifySandboxArgv = func(argv []string, work string, writable, readable []string) ([]string, error) {
	return team.SandboxArgvRead(argv, work, writable, readable)
}

// verifyReadGrants derives the acceptance command's explicit read grants
// (#1016): exactly the real installation of the resolved tool executable
// when it lies under the personal home. Ambient controlled-PATH directories
// are deliberately not granted — ControlledPath sanitizes syntax but
// preserves arbitrary absolute host entries, potentially private folders —
// and no personal folder is scanned to probe tools.
func verifyReadGrants(exe string) []string {
	return team.ToolHomeReadGrants(exe)
}

// verifyCommandLauncher starts the already-isolated argv through the
// platform process-group launcher. It is a variable so a failure-path test
// can prove the plain launcher is never called when isolation is refused.
var verifyCommandLauncher = func(ctx context.Context, argv ...string) *exec.Cmd {
	return verifyCommandContext(ctx, argv...)
}

// runVerifyCommand executes one requested command in the candidate checkout
// under one bound. A command that starts records its real window and exit
// code; a kill by the bound is failed with the bounded output as cause — an
// executed command is never downgraded to untested.
func runVerifyCommand(ctx context.Context, work, scratch string, env, toolPath []string, cmd p.PlatformVerifyCommand, bound time.Duration) p.PlatformVerifyCommandResult {
	if len(cmd.Argv) == 0 || cmd.Argv[0] == "" {
		return failedBeforeStartVerifyCommand(cmd, "empty acceptance command argv")
	}
	exe0, err := lookupVerifyExecutable(cmd.Argv[0], work, toolPath)
	if err != nil {
		return failedBeforeStartVerifyCommand(cmd, "tool lookup: "+p.DiagnosticTail(err.Error()))
	}
	argv := append([]string{exe0}, cmd.Argv[1:]...)
	// The only writable locations beyond the workspace itself are the
	// attempt's own managed scratch root (carrying its HOME and TMPDIR);
	// the ambient TMPDIR — which on a managed worker hosts every sibling
	// attempt's workspace — stays out of reach.
	boxed, err := verifySandboxArgv(argv, work, []string{scratch}, verifyReadGrants(exe0))
	if err != nil {
		return failedBeforeStartVerifyCommand(cmd, "filesystem isolation unavailable: "+p.DiagnosticTail(err.Error()))
	}
	cctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	exe := verifyCommandLauncher(cctx, boxed...)
	exe.Dir = work
	exe.Env = env
	var out boundedBuffer
	exe.Stdout, exe.Stderr = &out, &out
	started := time.Now()
	err = exe.Run()
	ended := time.Now()
	res := p.PlatformVerifyCommandResult{
		Name:      cmd.Name,
		Argv:      cmd.Argv,
		StartedAt: started.UTC(),
		EndedAt:   ended.UTC(),
	}
	switch {
	case ctx.Err() != nil:
		// The runner is shutting down; the whole lease window is gone and
		// this attempt cannot post a meaningful result either way.
		return untestedVerifyCommand(cmd, "runner is shutting down during the command")
	case err != nil:
		res.Outcome = p.PlatformVerifyFailed
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code := exit.ExitCode()
			res.ExitCode = &code
		}
		cause := fmt.Sprintf("exited abnormally: %v: %s", err, p.DiagnosticTail(out.String()))
		if cctx.Err() != nil {
			cause = fmt.Sprintf("killed after the %s bound: %s", bound, p.DiagnosticTail(out.String()))
		}
		res.Cause = cause
	default:
		res.Outcome = p.PlatformVerifyPassed
		code := 0
		res.ExitCode = &code
	}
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

// failedBeforeStartVerifyCommand reports one requested command that was
// refused before it started (e.g. no write boundary could be established):
// it is an explicit failure with its bounded cause, never passed and never
// untested — the platform WAS available and the command was not allowed to
// run, so the request cannot be answered as "not tested here" either.
func failedBeforeStartVerifyCommand(cmd p.PlatformVerifyCommand, cause string) p.PlatformVerifyCommandResult {
	// The wire contract requires an executed failed command to carry an
	// ordered window; a refused start has zero duration at the refusal.
	now := time.Now().UTC()
	return p.PlatformVerifyCommandResult{
		Name:      cmd.Name,
		Argv:      cmd.Argv,
		Outcome:   p.PlatformVerifyFailed,
		StartedAt: now,
		EndedAt:   now,
		Cause:     p.DiagnosticTail(cause),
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
