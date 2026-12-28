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
// the real resolved model executable (from team.SandboxExecutable) and the
// actual effective symlink targets of the selected CLI's private state
// directory (#1016). The state manifest (privateCLIStateNamesFor, the same
// single source installPrivateCLIState installs from) classifies each entry
// as file or directory: a symlinked file entry grants exactly its resolved
// real file, a symlinked directory entry grants only that one directory in
// its original scope. Absent entries grant nothing; entries that are plain
// private copies inside stateDir — Pi's auth.json/settings.json and any
// env-login-replaced settings.json — grant nothing (the copy is already
// inside the writable state), a type mismatch between the manifest entry
// and its target authorizes nothing, and no parent directory, the identity
// source directory, HOME, PATH entries, or shebang interpreter trees are
// ever derived from these grants. The same collection covers the per-call
// ephemeral state and a durable conversation state: both read whatever is
// actually linked in the state directory at launch time, so a first round
// and a resumed round authorize the same effective targets.
func modelSandboxReadable(exe, cli, stateDir string) []string {
	var out []string
	if exe != "" {
		out = append(out, exe)
	}
	return append(out, cliStateLinkGrants(cli, stateDir)...)
}

// cliStateLinkGrants resolves the effective host targets behind one private
// CLI state directory. Only manifest entries that are actually symlinks
// produce grants — a symlink points back at the host identity source, so
// its resolved target is the real file the CLI must be able to read. A
// missing or broken link, a private copy, or a target whose type does not
// match the manifest entry grants nothing: nothing is guessed about a
// target the CLI cannot effectively use anyway.
func cliStateLinkGrants(cli, stateDir string) []string {
	names, ok := privateCLIStateNamesFor(cli)
	if !ok || stateDir == "" {
		return nil
	}
	var out []string
	for _, entry := range names.files {
		p := filepath.Join(stateDir, entry.name)
		fi, err := os.Lstat(p)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			continue
		}
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			continue
		}
		real = filepath.Clean(real)
		if real == string(filepath.Separator) {
			continue
		}
		fi, err = os.Stat(real)
		if err != nil {
			continue
		}
		if entry.dir != fi.IsDir() {
			continue
		}
		out = append(out, real)
	}
	return out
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
