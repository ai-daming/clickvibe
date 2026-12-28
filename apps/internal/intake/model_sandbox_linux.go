//go:build linux

package intake

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/fsbox"
)

// validGrants keeps the tool-directory entries that can enter a bind: an
// absolute directory that still exists and is reached without crossing a
// symlink, exactly what fsbox validation accepts. A controlled PATH may
// legitimately list entries that are absent right now or symlinked on this
// host (for example /bin on a merged-/usr layout) — the executable lookup
// already skips them, the system runtime binds make their usual contents
// reachable, and inventing a per-tool grant for them would exceed the
// #1015 scope.
func validGrants(dirs []string) []string {
	var out []string
	for _, d := range dirs {
		c := filepath.Clean(d)
		if !filepath.IsAbs(c) {
			continue
		}
		fi, err := os.Lstat(c)
		if err != nil || !fi.IsDir() {
			continue
		}
		real, err := filepath.EvalSymlinks(c)
		if err != nil || filepath.Clean(real) != c {
			continue
		}
		out = append(out, c)
	}
	return out
}

// npmInstallRoot reports the dedicated npm install boundary of one
// resolved executable file: the nearest ancestor directory carrying both
// package.json and node_modules, with at most six levels walked and the
// home directory never entered as a boundary. False when the executable is
// not part of a verifiable package installation (for example a
// self-contained binary), in which case the single file grant stays.
func npmInstallRoot(exe string) (string, bool) {
	for dir, i := filepath.Dir(exe), 0; i < 6; dir, i = filepath.Dir(dir), i+1 {
		if dir == "/" {
			return "", false
		}
		if fi, err := os.Stat(filepath.Join(dir, "package.json")); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if fi, err := os.Stat(filepath.Join(dir, "node_modules")); err != nil || !fi.IsDir() {
			continue
		}
		return dir, true
	}
	return "", false
}

// coveredBy reports whether root is already an existing grant or lies
// inside one.
func coveredBy(grants []string, root string) bool {
	root = filepath.Clean(root)
	for _, g := range grants {
		g = filepath.Clean(g)
		if g == root || strings.HasPrefix(root, g+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// toolAliasTargets resolves the top-level symlink entries of the authorized
// tool directories so a descendant shell can launch the same trusted names.
// A symlink whose resolved target carries a verifiable package boundary
// (npm package.json+node_modules, or a codex-package.json release root)
// grants that dedicated install root read-only; a resolved standalone
// regular file grants exactly that file; anything without positive
// provenance — including a dangling or unsupported alias — is skipped
// without failing the launch. Directories and regular files in the tool
// directories are already covered by the directory binds.
func toolAliasTargets(toolDirs, existing, writable []string) []string {
	var out []string
	for _, dir := range toolDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.Type()&os.ModeSymlink == 0 {
				continue
			}
			p := filepath.Join(dir, e.Name())
			real, err := filepath.EvalSymlinks(p)
			if err != nil {
				continue
			}
			real = filepath.Clean(real)
			fi, err := os.Stat(real)
			if err != nil || fi.IsDir() {
				continue
			}
			root, ok := npmInstallRoot(real)
			if !ok {
				root, ok = releaseRoot(real, "codex-package.json")
			}
			if !ok {
				root, ok = releaseRoot(real, "VERSION") // Go toolchain root
			}
			if !ok {
				root, ok = releaseRoot(real, "package-lock.json")
			}
			if ok {
				if coveredBy(append(append([]string{}, existing...), writable...), root) {
					continue
				}
				out = append(out, root)
				continue
			}
			// A resolved single binary file: grant exactly that file so the
			// alias in the trusted PATH stays launchable.
			if !coveredBy(append(append([]string{}, existing...), writable...), real) {
				out = append(out, real)
			}
		}
	}
	return out
}

// releaseRoot walks up from a resolved file to the nearest ancestor
// carrying the named release marker file, at most six levels and never the
// filesystem root.
func releaseRoot(exe, marker string) (string, bool) {
	for dir, i := filepath.Dir(exe), 0; i < 6; dir, i = filepath.Dir(dir), i+1 {
		if dir == "/" {
			return "", false
		}
		if fi, err := os.Stat(filepath.Join(dir, marker)); err == nil && fi.Mode().IsRegular() {
			return dir, true
		}
	}
	return "", false
}

// argv wraps the resolved launch argv in the shared fsbox bubblewrap
// invocation (Issue #1017). An error means the isolation boundary was not
// established and the caller must refuse the launch instead of starting
// unprotected; the error names the missing component, what to check and how
// to re-check. Descendants are covered by the kernel mount/PID namespaces
// fsbox establishes; the loopback tool endpoint keeps working because the
// spec grants no network namespace change, and the intentional lock FDs are
// inherited through the bubblewrap exec unchanged.
func (s modelSandbox) argv(launchArgs []string) ([]string, error) {
	spec := fsbox.Spec{SystemRuntime: true}
	writable := []string{s.dir}
	if s.workDir != s.dir {
		writable = append(writable, s.workDir)
	}
	if s.callDir != "" && s.callDir != s.dir {
		writable = append(writable, s.callDir)
	}
	if s.stateDir != "" {
		writable = append(writable, s.stateDir)
	}
	if s.tempRoot != "" {
		writable = append(writable, s.tempRoot)
	}
	writable = dedupePaths(writable)
	// The selected executable is a trusted #1015 selection: grant its real
	// target when the configured name is a symlink (for example /bin/sh),
	// so the loader-resolved file enters without binding its whole parent.
	// An executable already inside a writable grant (a fixture script under
	// the test temp root) needs no separate grant — the writable bind
	// carries it, and fsbox refuses a read-only entry inside a writable
	// one.
	exeGrant := filepath.Clean(s.exe)
	if real, err := filepath.EvalSymlinks(exeGrant); err == nil && filepath.IsAbs(real) {
		exeGrant = filepath.Clean(real)
	}
	covered := false
	for _, w := range writable {
		if exeGrant == filepath.Clean(w) || strings.HasPrefix(exeGrant, filepath.Clean(w)+string(filepath.Separator)) {
			covered = true
			break
		}
	}
	if covered {
		exeGrant = ""
	}
	readOnly := dedupePaths(append(validGrants(s.tools), exeGrant))
	// A dedicated npm install boundary of the selected executable (package
	// markers verified, never inferred from an unrelated ancestor) is its
	// companion tree; the launcher configuration that selected the
	// executable vouches for exactly this installation (#1015). This is an
	// interim local composition until the shared procenv LinuxToolMounts
	// helper lands; its semantics are the agreed ones: markers + layout,
	// no mixed/global prefix, no home/.local-wide grant.
	if root, ok := npmInstallRoot(exeGrant); ok && !coveredBy(readOnly, root) {
		readOnly = dedupePaths(append(readOnly, root))
	} else if root, ok := releaseRoot(exeGrant, "codex-package.json"); ok && !coveredBy(readOnly, root) {
		// A standalone release tree of the selected executable (positive
		// codex-package.json marker): its companion resources enter with it.
		readOnly = dedupePaths(append(readOnly, root))
	} else if root, ok := releaseRoot(exeGrant, "VERSION"); ok && !coveredBy(readOnly, root) {
		readOnly = dedupePaths(append(readOnly, root))
	}
	// Descendant aliases: a shell launched inside the sandbox resolves
	// trusted PATH names again (for example `go`, `pi`, `codex`). The
	// top-level symlink entries of the already-authorized tool directories
	// are resolved and granted only with positive install provenance — a
	// verifiable package boundary — or, for a standalone resolved binary,
	// as that one exact file. Nothing is scanned recursively, absent or
	// unsupported aliases are skipped independently, and no personal or
	// repository-controlled location is widened (#1017).
	readOnly = dedupePaths(append(readOnly, toolAliasTargets(validGrants(s.tools), readOnly, writable)...))
	// The private state directory links the selected identity's allowlisted
	// config entries into the ambient configuration; inside the sandbox the
	// link targets are visible only when granted, so each real target
	// enters as an explicit read-only grant — unless it is already inside a
	// writable grant, in which case the writable bind already carries it.
	readOnly = dedupePaths(append(readOnly, s.stateDirLinkTargets(writable)...))
	spec.Dir = s.workDir
	spec.Writable = nil
	for _, w := range writable {
		if w != filepath.Clean(s.workDir) {
			spec.Writable = append(spec.Writable, w)
		}
	}
	spec.ReadOnly = readOnly
	return fsbox.Argv(launchArgs, spec)
}
