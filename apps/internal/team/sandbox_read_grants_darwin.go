//go:build darwin

package team

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
)

// Explicit read grants for isolated launches (#1016). The macOS boundary
// denies every read under the personal home; the entries that legitimately
// need something inside it — the actual tool's own installation and the
// exact identity configuration behind the private CLI state's config links
// — pass it in as a read grant here, at the execution entry, derived from
// the same argv and filtered environment the launch was built from. Nothing
// else is granted: no host-home, root or sibling-directory grant, and no
// scan of personal folders to probe tools. Managed caches and identity
// state stay writable grants derived from the same env (writableDirs); the
// platform layer keeps interpreting whatever readable list it receives.

// sandboxReadGrants returns the read grants one isolated launch legitimately
// needs under the personal home: the real installation of the tool argv
// names and the exact manifest entries of the identity configuration the
// launch's private CLI state links back to. Nothing else is granted — no
// ambient PATH directory, no host-home, root or sibling-directory grant,
// and no scan of personal folders to probe tools.
func sandboxReadGrants(argv, env []string) []string {
	grants := ToolHomeReadGrants(launchExecutable(argv, env))
	return append(grants, cliStateReadGrants(argv, env)...)
}

// launchExecutable resolves the actual executable the launch argv names:
// an absolute name as configured, otherwise a bare name looked up in the
// controlled PATH of the same filtered environment. A name that cannot be
// resolved returns "" — the launch fails at exec either way, and no
// personal folder is scanned to find it.
func launchExecutable(argv, env []string) string {
	if len(argv) == 0 {
		return ""
	}
	name := strings.TrimSpace(argv[0])
	if name == "" {
		return ""
	}
	if filepath.IsAbs(name) {
		return name
	}
	path := envPathList(env)
	if len(path) == 0 {
		return ""
	}
	found, err := procenv.ExecutableLookup(name, path)
	if err != nil {
		return ""
	}
	return found
}

// cliStateReadGrants returns the exact-file read grants of the host
// identity configuration behind the private CLI state the launch env
// carries (#1015, #1016): only the manifest entries that actually exist in
// the source the state links back to — each granted as its exact file or
// directory, never the source directory itself and never the home — and
// only those that lie under the personal home. A launch without a private
// state for its CLI, or with an unresolvable source, grants nothing.
func cliStateReadGrants(argv, env []string) []string {
	name := nativeCLIFor(argv)
	if name == "" {
		return nil
	}
	key, defaultDir, files := cliStateManifest(name)
	if key == "" || envEntryValue(env, key) == "" {
		return nil
	}
	src, err := cliStateSource(key, defaultDir)
	if err != nil {
		return nil
	}
	var paths []string
	for _, f := range files {
		p := filepath.Join(src, f)
		if _, err := os.Stat(p); err == nil {
			paths = append(paths, p)
		}
	}
	return HomeReadGrants(paths)
}

// ToolHomeReadGrants returns the read grants for one actual tool
// executable: when its real path (symlinks resolved) lies under the
// personal home, the executable's directory is granted and — because CLI
// installations commonly keep the launcher in bin/ and its runtime next to
// it — also the installation prefix when the directory is named bin. Only
// these bounded directories are granted, never the home itself.
func ToolHomeReadGrants(exe string) []string {
	dir := homeRealDir(exe)
	if dir == "" {
		return nil
	}
	grants := []string{dir}
	if filepath.Base(dir) == "bin" {
		grants = append(grants, filepath.Dir(dir))
	}
	return grants
}

// HomeReadGrants keeps the paths that lie under the real personal home,
// each returned as its symlink-resolved real path, deduplicated. Exact
// files and directories both pass. Everything else needs no grant on
// macOS and is dropped.
func HomeReadGrants(paths []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range paths {
		if dir := homeRealDir(p); dir != "" && !seen[dir] {
			seen[dir] = true
			out = append(out, dir)
		}
	}
	return out
}

// homeRealDir resolves one absolute path to its real path and returns it
// only when it lies under the personal home. A missing, relative or
// root-resolving path returns "".
func homeRealDir(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || !filepath.IsAbs(p) {
		return ""
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return ""
	}
	real = filepath.Clean(real)
	home, ok := personalHomePath()
	if !ok || real == string(filepath.Separator) || !containsPath(home, real) {
		return ""
	}
	return real
}

// envPathList returns the PATH directories of a composed environment slice.
func envPathList(env []string) []string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok && v != "" {
			return filepath.SplitList(v)
		}
	}
	return nil
}

// envEntryValue returns one variable's value from a composed environment slice.
func envEntryValue(env []string, key string) string {
	prefix := key + "="
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, prefix); ok {
			return v
		}
	}
	return ""
}
