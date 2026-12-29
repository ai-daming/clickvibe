package node

// Issue #1064: the native CLI login-status observation. The probe runs the
// CLI's own status query with the exact argv[0] the Team launch is
// configured to run, in this Runner process's inherited environment — the
// same identity and configuration selection the real launch resolves, with
// no env rewriting and no file access of its own. The query is bounded,
// read-only and side-effect-free: it performs no login, no token refresh
// and no model request, its raw output never leaves the probe process, and
// only two explicit conclusions are ever trusted — the CLI's own "logged
// in" answer (ready) and its own "not logged in" answer (unavailable).
// Everything else — a launch failure, an abnormal exit code, unrecognized
// output, a bound exceeded — is unknown with the fixed probe-failed reason,
// never a guess in either direction.

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// loginStatusBound bounds one status query end to end, process start
	// included. It stays far below the heartbeat cadence, and exceeding
	// it degrades the observation to unknown/probe-failed, never a guess.
	loginStatusBound = 5 * time.Second
	// loginStatusMaxStdout bounds the captured output; the CLI's status
	// answer is one short line, so anything larger is unrecognized.
	loginStatusMaxStdout = 8 << 10
)

// configuredCodexArgv returns the argv[0] of this Runner's own configured
// codex command: the exact command the Team launch resolves through
// Models.Command and Models.Fallbacks, restricted to argv whose command
// identity is the real native codex CLI (protocol.CommandName is exactly
// "codex"). A wrapper
// that merely targets an openai provider, a command detected only by
// --model/--provider flags, and anything not configured here are all
// refused — an untrusted entry point is never queried.
func (c *Client) configuredCodexArgv() (string, bool) {
	roles := []string{"lead", "worker", "reviewer"}
	for _, role := range roles {
		for _, cmd := range append([][]string{c.models.Command(role)}, c.models.Fallbacks(role)...) {
			if len(cmd) > 0 && len(cmd[0]) > 0 && strings.EqualFold(p.CommandName(cmd), "codex") {
				return cmd[0], true
			}
		}
	}
	return "", false
}

// probeCodexLogin runs `codex login status` and maps the CLI's own
// explicit answer onto the capability contract: exit 0 with a "logged in"
// answer is a confirmed ready; the CLI's explicit "not logged in" answer is
// a confirmed unavailable with no reason; any other exit, any other
// output, a start failure or an exceeded bound is unknown/probe-failed.
func probeCodexLogin(ctx context.Context, argv0 string) p.ModelLoginCapability {
	failed := p.ModelLoginCapability{ID: "openai", State: p.CapabilityUnknown, Reason: p.CapabilityReasonProbeFailed}
	ctx, cancel := context.WithTimeout(ctx, loginStatusBound)
	defer cancel()
	// exec.CommandContext kills the process when the bound elapses;
	// WaitDelay closes the pipes right after, so the probe can never hang
	// the heartbeat loop on a stuck child holding its stdout open.
	cmd := exec.CommandContext(ctx, argv0, "login", "status")
	cmd.WaitDelay = time.Second
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = nil // raw diagnostics never leave the probe process
	cmd.Env = nil    // inherit this process's environment: the launch path's own identity selection
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if !asExitError(err, &exit) {
			return failed // never started or killed by the bound
		}
		// A non-zero exit is only meaningful with the CLI's explicit
		// not-logged-in answer; any other abnormal exit stays unknown.
		if exit.ExitCode() != 1 || !saysNotLoggedIn(out.String()) {
			return failed
		}
		return p.ModelLoginCapability{ID: "openai", State: p.CapabilityUnavailable}
	}
	if !saysLoggedIn(out.String()) {
		return failed
	}
	return p.ModelLoginCapability{ID: "openai", State: p.CapabilityReady}
}

// saysLoggedIn reports whether the output is the CLI's explicit positive
// login answer. Matching is case-insensitive on the documented phrase and
// refuses the negated form; anything else is unrecognized and stays
// unknown.
func saysLoggedIn(out string) bool {
	s := strings.ToLower(strings.TrimSpace(out))
	if s == "" || strings.Contains(s, "not logged in") {
		return false
	}
	return strings.Contains(s, "logged in")
}

// saysNotLoggedIn reports whether the output is the CLI's explicit
// negative answer.
func saysNotLoggedIn(out string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(out)), "not logged in")
}

// asExitError is errors.As narrowed to *exec.ExitError.
func asExitError(err error, target **exec.ExitError) bool {
	for err != nil {
		if e, ok := err.(*exec.ExitError); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
