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

// sandboxExecutableGrant converts the selected CLI entry (procenv
// .ExecutableLookup over modelEnv's controlled toolPath) into the read
// grant the filesystem boundary needs. The default is the selected path
// itself: only darwin replaces it, real-resolving the entry through the
// shared team contract so the exact-file literal matches the file the
// kernel actually executes, while the launch argv keeps the symlinked CLI
// entry path (#1016 F1).
var sandboxExecutableGrant = func(exe string) (string, error) {
	return exe, nil
}

// modelSandboxReadGrants collects the explicit read grants of one model
// call BEFORE the platform boundary is built. The default (non-darwin)
// platform builds no boundary — sandboxModelArgv is a passthrough — so it
// performs no host grant collection at all: no executable re-resolution
// and no trusted link metadata reads. Only darwin replaces it
// (modelstart_sandbox_darwin.go) with the real-resolved executable plus
// the trusted config-source entries behind the selected CLI's private
// state directory (#1016, cliStateLinkGrants), failing closed on a
// resolution error so the launch never starts unprotected.
var modelSandboxReadGrants = func(exe, cli, stateDir string) ([]string, error) {
	return nil, nil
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
// the selected model executable (real-resolved on darwin via
// sandboxExecutableGrant) and the trusted config-source entries behind the
// selected CLI's private state directory (#1016, cliStateLinkGrants). The
// grants come from the controlled source (privateCLISourceDir) filtered by
// what the state directory actually links; the writable state itself never
// decides a grant. Plain private copies (Pi auth.json/settings.json and
// env-login-replaced settings.json), missing entries, broken links, and
// links that no longer match the trusted source authorize nothing, and no
// parent directory, the identity source directory, HOME, PATH entries, or
// shebang interpreter trees are ever derived from these grants. The same
// collection covers the per-call ephemeral state and a durable conversation
// state, so a first round and a resumed round authorize the same trusted
// entries.
func modelSandboxReadable(exe, cli, stateDir string) []string {
	var out []string
	if exe != "" {
		out = append(out, exe)
	}
	return append(out, cliStateLinkGrants(cli, stateDir)...)
}

// cliStateLinkGrants resolves the host read grants behind one private CLI
// state directory from the TRUSTED config source (#1016 F1): the state
// directory is writable by the CLI, so its own contents must never decide
// a grant. The controlled source directory (privateCLISourceDir, the same
// single source installPrivateCLIState installs from) and the same manifest
// determine the grants: for each manifest entry that exists in the source
// with the manifest's type, the grant is that source entry resolved to its
// real path. The state directory entry is only a presence/match filter —
// a missing entry, a plain private copy, a broken link, a link whose real
// target no longer equals the trusted source entry (a planted link or a
// changed source), or a manifest/source type mismatch grants nothing, and
// a source that cannot be resolved grants nothing at all. No new scope is
// ever derived from the writable state: not the link's own target beyond
// the trusted entry, no parent directory, no HOME, PATH or interpreter
// tree.
func cliStateLinkGrants(cli, stateDir string) []string {
	names, ok := privateCLIStateNamesFor(cli)
	if !ok || stateDir == "" {
		return nil
	}
	src, err := privateCLISourceDir(cli, names)
	if err != nil {
		return nil
	}
	srcReal, err := filepath.EvalSymlinks(src)
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range names.files {
		trusted := filepath.Join(srcReal, entry.name)
		tfi, err := os.Stat(trusted)
		if err != nil || entry.dir != tfi.IsDir() {
			continue
		}
		// A file-typed manifest entry must be a regular file: a device,
		// FIFO or socket in the trusted source grants nothing.
		if !entry.dir && !tfi.Mode().IsRegular() {
			continue
		}
		grant, err := filepath.EvalSymlinks(trusted)
		if err != nil || grant == string(filepath.Separator) {
			continue
		}
		grant = filepath.Clean(grant)
		p := filepath.Join(stateDir, entry.name)
		fi, err := os.Lstat(p)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			continue
		}
		real, err := filepath.EvalSymlinks(p)
		if err != nil || filepath.Clean(real) != grant {
			continue
		}
		out = append(out, grant)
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
