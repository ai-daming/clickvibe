package intake

import (
	"os"
	"path/filepath"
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
// HOME/TMPDIR, per-call CLI state, lock files), the durable private CLI
// state directory of a conversation and the captured call spool directory.
// Nothing else gains a write grant — the role's write scope stays exactly
// as it was.
func modelSandboxWritable(dir, stateDir string, call *captureCall) []string {
	var out []string
	add := func(p string) {
		if p != "" {
			out = append(out, p)
		}
	}
	add(dir)
	add(stateDir)
	if call != nil {
		add(call.dir)
	}
	return out
}

// modelSandboxReadable collects the explicit read grants of one model call:
// the real directory of the resolved model executable and the conversation
// working directory as a read-only grant (the CLI reads its cwd but must
// not write it). It deliberately does NOT grant the controlled PATH's
// ambient host entries: sanitizing their syntax does not authorize their
// content, and a recursive read of such an entry (or of an executable's
// parent reached through it) can expose the operator's personal home or
// another data folder. Only the exact resolved executable location is
// granted; additional installation roots would need explicit authorization
// they do not have today. A candidate that does not exist grants nothing;
// a symlinked candidate grants its resolved real location, never the link.
// No host-home, cache or other identity directory is added here.
func modelSandboxReadable(exe, workDir string) []string {
	var out []string
	if exe != "" {
		out = append(out, filepath.Dir(exe))
	}
	if workDir != "" {
		out = append(out, workDir)
	}
	seen := map[string]bool{}
	var grants []string
	for _, p := range out {
		real, ok := sandboxReadCandidate(p)
		if !ok || seen[real] {
			continue
		}
		seen[real] = true
		grants = append(grants, real)
	}
	return grants
}

// sandboxReadCandidate resolves one read-grant candidate to an existing,
// non-root, absolute directory. Everything else is skipped: a nonexistent
// PATH entry can contain neither the CLI nor a tool, and the filesystem
// root is never granted.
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
	if err != nil || !fi.IsDir() {
		return "", false
	}
	return real, true
}
