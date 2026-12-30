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
// output, a bound exceeded, a stream overflow, or contradictory answers on
// the two streams — is unknown with the fixed probe-failed reason, never a
// guess in either direction.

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
	// loginStatusMaxStream bounds each captured stream; the CLI's status
	// answer is one short line, so anything larger is unrecognized.
	loginStatusMaxStream = 8 << 10
)

// configuredCodexArgv returns the argv[0] of this Runner's own configured
// codex command: the exact command the Team launch resolves through
// Models.Command and Models.Fallbacks, restricted to entries whose command
// identity is the real native codex CLI (protocol.CommandName is exactly
// "codex"). Three conditions must all hold for one observation to be
// attributable to the launch, otherwise nothing is queried and the
// provider stays unknown:
//
//   - every configured codex command across all roles and fallbacks shares
//     one and the same argv[0]; two distinct codex commands may select two
//     distinct identities, and one query cannot prove either;
//   - no codex command carries a profile or config override argument,
//     which selects a configuration the bare status query does not
//     reproduce;
//   - a command detected only by --model/--provider flags never qualifies.
//
// An untrusted entry point is never queried.
func (c *Client) configuredCodexArgv() (string, bool) {
	var argv0 string
	seen := false
	for _, role := range []string{"lead", "worker", "reviewer"} {
		for _, cmd := range append([][]string{c.models.Command(role)}, c.models.Fallbacks(role)...) {
			if len(cmd) == 0 || len(cmd[0]) == 0 || !strings.EqualFold(p.CommandName(cmd), "codex") {
				continue
			}
			if hasConfigOverride(cmd[1:]) {
				return "", false
			}
			if seen && !strings.EqualFold(cmd[0], argv0) {
				return "", false
			}
			argv0, seen = cmd[0], true
		}
	}
	return argv0, seen
}

// hasConfigOverride reports whether extra launch arguments change the
// CLI's configuration selection (a profile or config override), which the
// bare status query does not reproduce and which therefore cannot be
// attributed to the launch's identity.
func hasConfigOverride(args []string) bool {
	for _, a := range args {
		la := strings.ToLower(a)
		if la == "--profile" || la == "-p" || strings.HasPrefix(la, "--profile=") ||
			la == "--config" || strings.HasPrefix(la, "-c") {
			return true
		}
	}
	return false
}

// Stream verdicts for one captured output stream.
const (
	statusNone        = iota // no recognizable status line: noise or silence
	statusLoggedIn           // the CLI's explicit positive answer on some line
	statusNotLoggedIn        // the CLI's explicit negative answer on some line
	statusUntrusted          // stream overflow or contradictory lines: never trusted
)

// boundedWriter captures one stream up to a fixed capacity and never
// echoes anything; anything beyond the capacity is dropped and the stream
// is marked untrusted.
type boundedWriter struct {
	buf      bytes.Buffer
	max      int
	overflow bool
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	if w.buf.Len()+len(p) > w.max {
		w.overflow = true
		if space := w.max - w.buf.Len(); space > 0 {
			w.buf.Write(p[:space])
		}
		return len(p), nil
	}
	w.buf.Write(p)
	return len(p), nil
}

// statusVerdict classifies one captured stream line by complete lines, so
// surrounding noise lines are tolerated. Both recognized phrases on one
// stream contradict each other; an overflowed stream is untrusted.
func statusVerdict(s string, overflow bool) int {
	if overflow {
		return statusUntrusted
	}
	v := statusNone
	for _, line := range strings.Split(s, "\n") {
		line = strings.ToLower(strings.TrimSpace(line))
		switch {
		case line == "":
		case strings.Contains(line, "not logged in"):
			if v == statusLoggedIn {
				return statusUntrusted
			}
			v = statusNotLoggedIn
		case strings.Contains(line, "logged in"):
			if v == statusNotLoggedIn {
				return statusUntrusted
			}
			v = statusLoggedIn
		}
	}
	return v
}

// probeCodexLogin runs `codex login status` and maps the CLI's own
// explicit answer onto the capability contract. It is the one #1064
// observation shared by the capability probe and the #1079 metadata probe
// (probeCodexMetadata, capabilities_cli_metadata_codex.go); the judging
// rule lives in loginStatusCapability. The answer may travel on
// stdout or stderr (observed in the wild: exit 0, empty stdout, the status
// line on stderr), so both streams are captured, bounded and judged:
// exit 0 needs one explicit positive answer and no negative one;
// a non-zero exit is only meaningful as exit 1 with the explicit negative
// answer on either stream and no positive one; overflowed streams,
// contradictory answers, any other exit, any other output, a start failure
// or an exceeded bound are all unknown/probe-failed.
func probeCodexLogin(ctx context.Context, argv0 string) p.ModelLoginCapability {
	ctx, cancel := context.WithTimeout(ctx, loginStatusBound)
	defer cancel()
	// exec.CommandContext kills the process when the bound elapses;
	// WaitDelay closes the pipes right after, so the probe can never hang
	// the heartbeat loop on a stuck child holding its output open.
	cmd := exec.CommandContext(ctx, argv0, "login", "status")
	cmd.WaitDelay = time.Second
	stdout, stderr := &boundedWriter{max: loginStatusMaxStream}, &boundedWriter{max: loginStatusMaxStream}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.Env = nil // inherit this process's environment: the launch path's own identity selection
	err := cmd.Run()
	return loginStatusCapability(statusExchange{err: err, stdout: stdout.buf.String(), stderr: stderr.buf.String(), stdoutOverflow: stdout.overflow, stderrOverflow: stderr.overflow})
}

// statusExchange is one captured `codex login status` exchange: both
// bounded streams and the process outcome. Raw output is judged here and
// never leaves this file.
type statusExchange struct {
	err                            error
	stdout, stderr                 string
	stdoutOverflow, stderrOverflow bool
}

// loginStatusCapability judges one captured `codex login status`
// exchange and maps the CLI's own explicit answer onto the capability
// contract (see probeCodexLogin). It is the single judge of the exchange,
// shared by the #1064 capability observation and the #1079 metadata probe.
func loginStatusCapability(x statusExchange) p.ModelLoginCapability {
	failed := p.ModelLoginCapability{ID: "openai", State: p.CapabilityUnknown, Reason: p.CapabilityReasonProbeFailed}
	err := x.err
	vOut := statusVerdict(x.stdout, x.stdoutOverflow)
	vErr := statusVerdict(x.stderr, x.stderrOverflow)
	if vOut == statusUntrusted || vErr == statusUntrusted {
		return failed
	}
	if err != nil {
		var exit *exec.ExitError
		if !asExitError(err, &exit) || exit.ExitCode() != 1 {
			return failed // never started, killed by the bound, or an abnormal exit
		}
		if vOut == statusLoggedIn || vErr == statusLoggedIn {
			return failed // a positive answer contradicts the failing exit
		}
		if vOut == statusNotLoggedIn || vErr == statusNotLoggedIn {
			return p.ModelLoginCapability{ID: "openai", State: p.CapabilityUnavailable}
		}
		return failed
	}
	// Exit 0: exactly the explicit positive answer concludes ready.
	if vOut == statusNotLoggedIn || vErr == statusNotLoggedIn {
		return failed // a negative answer contradicts the successful exit
	}
	if vOut == statusLoggedIn || vErr == statusLoggedIn {
		return p.ModelLoginCapability{ID: "openai", State: p.CapabilityReady}
	}
	return failed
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
