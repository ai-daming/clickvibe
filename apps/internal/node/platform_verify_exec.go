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
	"runtime"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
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
		res := runVerifyCommand(ctx, work, cmd, min(left, verifyCommandTimeout))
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

// verifyCommandEnv is the acceptance command's whole environment: the
// ambient environment minus credential-shaped names, so no ClickVibe
// credential or server secret can leak into a project command.
func verifyCommandEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(name)
		if strings.HasPrefix(upper, "CLICKVIBE") || strings.HasPrefix(upper, "CV_") ||
			strings.Contains(upper, "TOKEN") || strings.Contains(upper, "SECRET") || strings.Contains(upper, "PASSWORD") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "LC_ALL=C")
}

// runVerifyCommand executes one requested command in the candidate checkout
// under one bound. A command that starts records its real window and exit
// code; a kill by the bound is failed with the bounded output as cause — an
// executed command is never downgraded to untested.
func runVerifyCommand(ctx context.Context, work string, cmd p.PlatformVerifyCommand, bound time.Duration) p.PlatformVerifyCommandResult {
	cctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	exe := verifyCommandContext(cctx, cmd.Argv...)
	exe.Dir = work
	exe.Env = verifyCommandEnv()
	var out boundedBuffer
	exe.Stdout, exe.Stderr = &out, &out
	started := time.Now()
	err := exe.Run()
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
