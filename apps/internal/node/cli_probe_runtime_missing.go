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
// onto the fixed unavailable reason. Only exit status 127 plus the exact
// interpreter-missing wording on a complete (untruncated) capture yields
// CLIReasonRuntimeMissing; every other outcome keeps the conservative
// sandbox-refused verdict.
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
	for _, line := range strings.Split(stdout+"\n"+stderr, "\n") {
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

// matchEnvInterpreterMissing matches the env(1) interpreter-missing line:
// `env: node: No such file or directory` (BSD env, older GNU coreutils) or
// `env: 'node': No such file or directory` (newer GNU coreutils). The line
// is matched case-insensitively against the fixed message; the quoted or
// bare token must be one bare interpreter name.
func matchEnvInterpreterMissing(line string) bool {
	lower := strings.ToLower(line)
	const msg = "no such file or directory"
	rest, ok := strings.CutPrefix(lower, "env:")
	if !ok || !strings.HasSuffix(rest, msg) {
		return false
	}
	// The token sits between the leading `env:` and the trailing message,
	// separated by ':' on both sides: ` node` or ` 'node'`.
	name := strings.TrimSuffix(strings.TrimPrefix(rest, " "), msg)
	name = strings.TrimSuffix(strings.TrimRight(strings.TrimSuffix(strings.TrimPrefix(rest, " "), msg), " "), ":")
	name = strings.Trim(name, " '\"")
	return bareInterpreterName(name)
}

// matchShellCommandNotFound matches the shell's own lookup failure:
// `bash: node: command not found` / `node: command not found` (bash and
// POSIX sh) and `sh: 1: node: not found` (dash). The token immediately
// before the fixed suffix must be one bare interpreter name; anything
// path-shaped, or the boundary tool speaking for itself, stays unmatched.
func matchShellCommandNotFound(line string) bool {
	lower := strings.ToLower(line)
	for _, msg := range []string{"command not found", "not found"} {
		rest, ok := strings.CutSuffix(lower, msg)
		if !ok {
			continue
		}
		// The looked-up name is the LAST field before the suffix,
		// separated from the launcher prefix by ':' (the prefix is one or
		// more fields: the shell name, dash's line counter, ...).
		prefix := strings.TrimSuffix(rest, " ")
		idx := strings.LastIndexByte(prefix, ':')
		if idx < 0 {
			return false
		}
		fields := strings.Split(prefix[:idx], ":")
		name := strings.TrimSpace(fields[len(fields)-1])
		if bareInterpreterName(name) {
			return true
		}
		return false
	}
	return false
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
