package intake

import (
	"os"
	"path/filepath"
	"strings"
)

// sandboxModelArgv wraps the fully resolved model launch argv in the
// platform filesystem boundary before exec. dir is the per-call temp work
// directory the call already writes; workDir is the directory the model
// process actually runs in (the temp dir itself, or a conversation cwd).
// The default is the historical passthrough; darwin replaces it with the
// shared team sandbox profile (#1016, modelstart_sandbox_darwin.go).
// Other platforms are unchanged.
var sandboxModelArgv = func(argv []string, dir, workDir string, writable, readable []string) ([]string, error) {
	return argv, nil
}

// modelSandboxWritable collects the directories this model call already
// writes in the current role: the per-call temp work directory (managed
// HOME/TMPDIR, per-call CLI state, lock files) and the private CLI state
// directory of a conversation or captured call. The call evidence spool
// directory itself gains no grant: when capture exists the private state
// directory already lives inside it, the occupancy lock is an open file
// handle, and every other spool write belongs to Intake, not to the CLI.
func modelSandboxWritable(dir, stateDir string) []string {
	var out []string
	add := func(p string) {
		if p != "" {
			out = append(out, p)
		}
	}
	add(dir)
	add(stateDir)
	return out
}

// modelSandboxReadable collects the explicit read grants of one model call:
// the fully resolved model executable as an exact regular file and nothing
// else. It deliberately does NOT grant the controlled PATH's ambient host
// entries, the executable's parent directory (that would recursively grant
// e.g. the operator's home or Downloads just because a CLI lives there), or
// the conversation working directory (the sandbox already reads its own dir
// argument, so a separate grant would duplicate it). A candidate that does
// not exist grants nothing; a symlinked candidate grants its resolved real
// location as a file, never the link's directory and never the link.
func modelSandboxReadable(exe string) []string {
	if exe == "" {
		return nil
	}
	real, ok := sandboxReadCandidate(exe)
	if !ok {
		return nil
	}
	return []string{real}
}

// sandboxReadCandidate resolves one read-grant candidate to an existing,
// non-root, absolute regular file or directory. Everything else is skipped:
// the filesystem root is never granted, and neither is a special file.
func sandboxReadCandidate(p string) (string, bool) {
	if p == "" || !filepath.IsAbs(p) {
		return "", false
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", false
	}
	real = filepath.Clean(real)
	if real == string(filepath.Separator) {
		return "", false
	}
	fi, err := os.Stat(real)
	if err != nil || (!fi.IsDir() && !fi.Mode().IsRegular()) {
		return "", false
	}
	return real, true
}

// sandboxApplyIsolationFailure reports whether a launch failure is the
// macOS sandbox wrapper failing to apply its boundary (#1016): the wrapped
// argv starts with the sandbox-exec wrapper and its stderr opens with the
// wrapper's own sandbox_apply diagnostic. A plain CLI that merely prints
// "sandbox_apply" somewhere in its stderr (or exits 71 with its own text,
// or runs on any platform where nothing was wrapped) stays a model failure.
func sandboxApplyIsolationFailure(wrappedArgv0, stderr string) bool {
	if filepath.Base(wrappedArgv0) != "sandbox-exec" {
		return false
	}
	return strings.HasPrefix(strings.TrimLeft(stderr, " \t"), "sandbox-exec: sandbox_apply:")
}
