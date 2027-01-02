package node

// Issue #1132: classify one completed sandboxed `--version` failure as
// either a missing runtime dependency (CLIReasonRuntimeMissing) or the
// conservative sandbox-side conclusion (CLIReasonSandboxRefused). The
// classification is deliberately narrow: only the concrete env / shell
// interpreter-missing wordings the two production platforms actually emit
// for exit status 127 prove that the sandbox DID launch the CLI and the
// failure is a runtime the probe PATH lacks. Everything else — a nonzero
// exit with unrecognized output, a signal death, an exec-start failure,
// a truncated (overflowed) capture, or anything the boundary tool itself
// printed — stays the conservative sandbox-refused: an unknown failure is
// never reclassified as a missing dependency and never as available. The
// classification reads only the fixed enum; no path, credential, or raw
// stderr ever reaches the wire through it.

import (
	"errors"
	"os/exec"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// boundaryLinePrefixes are the fixed prefixes of the two platform boundary
// tools speaking for themselves (`bwrap:` / `bubblewrap:` on Linux,
// `sandbox-exec:` on macOS). A line starting with one of them is a
// boundary-side diagnostic: within one capture it wins over any
// interpreter-missing wording, because the boundary refusing or failing is
// exactly the #1024 conclusion the conservative verdict exists for.
var boundaryLinePrefixes = []string{"bwrap:", "bubblewrap:", "sandbox-exec:"}

// isBoundaryDiagnosticLine reports whether one trimmed output line is the
// boundary tool speaking for itself.
func isBoundaryDiagnosticLine(line string) bool {
	for _, prefix := range boundaryLinePrefixes {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

// runtimeMissingLineMatchers are the only failure wordings that prove the
// interpreter (or `env`) ran inside the sandbox but could not find the
// runtime: BSD and GNU env print `env: node: No such file or directory`
// (GNU newer coreutils quotes the name), POSIX shells print
// `sh: node: command not found` and dash prints `sh: 1: node: not found`.
// The launcher prefix and the missing name vary; the matched token must
// always be a bare single word — a path-shaped token (any '/' or '\') is
// the boundary or an exec-start diagnostic, never an env lookup.
type runtimeMissingLineMatcher func(line string) bool

var runtimeMissingLineMatchers = []runtimeMissingLineMatcher{
	matchEnvInterpreterMissing,
	matchShellCommandNotFound,
}

// classifySandboxLaunchFailure maps one completed sandboxed command failure
// onto the fixed unavailable reason. Only exit status 127 plus the exact,
// complete interpreter-missing wording (env with its trailing colon, or a
// shell-named lookup failure) on a complete (untruncated) capture yields
// CLIReasonRuntimeMissing; a boundary-tool line anywhere in the same
// capture wins — the boundary speaking is the conservative verdict — and
// every other outcome keeps it too.
func classifySandboxLaunchFailure(stdout, stderr string, outOverflow, errOverflow bool, err error) string {
	if outOverflow || errOverflow {
		// A truncated capture may have lost the distinguishing line (or the
		// boundary tool's own error): the evidence is incomplete, stay
		// conservative.
		return p.CLIReasonSandboxRefused
	}
	if code, ok := exitStatus(err); !ok || code != 127 {
		// An exec-start failure, a signal death, or any other exit status is
		// not an interpreter lookup: the sandbox-side verdict stands.
		return p.CLIReasonSandboxRefused
	}
	lines := strings.Split(stdout+"\n"+stderr, "\n")
	// The boundary tool speaking for itself (bwrap / sandbox-exec) wins over
	// anything else in the same capture: a real refusal diagnostic must
	// never be papered over by an interpreter-missing line elsewhere in the
	// same streams.
	for _, line := range lines {
		if isBoundaryDiagnosticLine(strings.TrimSpace(line)) {
			return p.CLIReasonSandboxRefused
		}
	}
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		for _, match := range runtimeMissingLineMatchers {
			if match(line) {
				return p.CLIReasonRuntimeMissing
			}
		}
	}
	return p.CLIReasonSandboxRefused
}

// bareInterpreterName reports whether s is one bare interpreter/runtime
// name (e.g. `node`, `python3`): non-empty, no whitespace, no path
// separator, no shell metacharacters. A path-shaped or quoted-paths token
// can never prove an env lookup.
func bareInterpreterName(s string) bool {
	if s == "" || strings.ContainsAny(s, "/\\ \t\"'`$&|;<>*?![]{}()#") {
		return false
	}
	return true
}

// matchEnvInterpreterMissing matches the env(1) interpreter-missing line
// in its exact, complete, verified form. A `#!/usr/bin/env runtime` shebang
// makes the kernel exec `/usr/bin/env`, so on Linux the diagnostic is
// spoken by the full interpreter path:
// `/usr/bin/env: 'cvprobe-absent-runtime': No such file or directory`
// (newer GNU coreutils quotes the name), while `env` found via PATH or the
// BSD/macOS env speaks the same message with the bare `env:` source:
// `env: node: No such file or directory` (BSD env, older GNU coreutils) or
// `env: 'node': No such file or directory`. Only these two exact sources
// are accepted — an arbitrary other path prefix is a foreign diagnostic
// and proves nothing. The trailing colon after the name is required —
// `env: node No such file or directory` is not a wording any verified env
// produces and proves nothing. The line is matched case-insensitively
// against the fixed message; the quoted or bare token must be one bare
// interpreter name.
func matchEnvInterpreterMissing(line string) bool {
	lower := strings.ToLower(line)
	const msg = "no such file or directory"
	rest := ""
	for _, source := range []string{"env:", "/usr/bin/env:"} {
		if r, ok := strings.CutPrefix(lower, source); ok {
			rest = r
			break
		}
	}
	if rest == "" || !strings.HasSuffix(rest, msg) {
		return false
	}
	// The token sits between the leading `env:` and the trailing message:
	// ` node:` or ` 'node':` — the colon after the name is part of the
	// verified format and required.
	body := strings.TrimRight(strings.TrimSuffix(strings.TrimPrefix(rest, " "), msg), " ")
	if !strings.HasSuffix(body, ":") || strings.HasPrefix(body, " ") {
		return false
	}
	name := strings.Trim(strings.TrimSuffix(body, ":"), " '")
	return bareInterpreterName(name)
}

// shellNames are the shells whose exact lookup-failure wordings the
// platforms have been verified to emit. Only a line whose diagnostic source
// is one of these shells proves a shell lookup failure; another tool
// reporting a name (bwrap, sandbox-exec, any arbitrary prefix) is a
// boundary or foreign diagnostic, not a lookup.
var shellNames = map[string]bool{"sh": true, "bash": true, "dash": true}

// matchShellCommandNotFound matches the shells' own lookup failures in
// their exact verified forms: `bash: node: command not found` (bash),
// `sh: node: not found` (POSIX sh) and `sh: 1: node: not found` (dash with
// its line counter). The source must be a known shell (dash's line counter
// is the only allowed extra field) and the looked-up name one bare
// interpreter name; anything path-shaped, sourceless, or spoken by another
// tool stays unmatched.
func matchShellCommandNotFound(line string) bool {
	lower := strings.ToLower(line)
	for _, msg := range []string{"command not found", "not found"} {
		rest, ok := strings.CutSuffix(lower, msg)
		if !ok {
			continue
		}
		// The looked-up name is the LAST field before the suffix,
		// separated from the source prefix by ':' (`sh: 1: node`).
		prefix := strings.TrimSuffix(strings.TrimSuffix(rest, " "), ":")
		idx := strings.LastIndexByte(prefix, ':')
		if idx < 0 {
			return false
		}
		name := strings.TrimSpace(prefix[idx+1:])
		if !bareInterpreterName(name) {
			return false
		}
		// The diagnostic source: a known shell name, plus at most dash's
		// line counter. Anything else — bwrap, sandbox-exec, a bare name
		// with no shell at all — is not a verified shell lookup.
		fields := strings.Split(strings.TrimSpace(prefix[:idx]), ":")
		for i := range fields {
			fields[i] = strings.TrimSpace(fields[i])
		}
		if len(fields) > 2 || !shellNames[strings.TrimSpace(fields[0])] {
			return false
		}
		if len(fields) == 2 && !isDecimalLineCounter(fields[1]) {
			return false
		}
		return true
	}
	return false
}

// isDecimalLineCounter reports whether s is dash's line-counter field
// (`1` in `sh: 1: node: not found`).
func isDecimalLineCounter(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// exitStatus reports the process exit status of a completed command run:
// the second result is false for anything that is not a normal exit
// (exec-start failure, signal death), so the caller stays conservative.
func exitStatus(err error) (int, bool) {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code := ee.ExitCode()
		if code < 0 {
			return code, false // killed by a signal: no exit status
		}
		return code, true
	}
	return 0, false
}
