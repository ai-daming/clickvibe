package execprep

// Environment composition and built-in default releases for the managed
// Go and Node.js execution preparation entry.

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// Default release versions used when the host has no compatible binary
// and the caller supplies no requirement. These match the versions
// approved for the current Runner environment manifest (apps/go.mod and
// .node-version).
const (
	DefaultGoVersion   = "1.27.4"
	DefaultNodeVersion = "26.13.0"
)

// DefaultVersion is the built-in default release for a family.
func DefaultVersion(tool toolenv.Tool) string {
	if tool == toolenv.Go {
		return DefaultGoVersion
	}
	return DefaultNodeVersion
}

// canonicalVersion matches the supply layer's canonical release naming:
// Node versions may arrive with a leading "v" (for example from
// .node-version) and name the same published release directory/lock.
func canonicalVersion(tool toolenv.Tool, version string) string {
	if tool == toolenv.Node {
		return strings.TrimPrefix(version, "v")
	}
	return version
}

// privateEnv is the environment for a provisioned run: a private HOME
// plus explicit config/cache/state paths under it, so ambient XDG, Go and
// npm user-config overrides cannot write outside the task's private tree.
// Dependency cache variables from the caller's environment (GOMODCACHE,
// GOCACHE, npm_config_cache, ...) are deliberately not overridden.
func privateEnv(tool toolenv.Tool, home, tmp string) []string {
	if !filepath.IsAbs(home) {
		home = privateHome(tmp)
	}
	config := filepath.Join(home, ".config")
	add := []string{
		"HOME=" + home,
		"TMPDIR=" + tmp,
		"XDG_CONFIG_HOME=" + config,
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
	}
	switch tool {
	case toolenv.Go:
		add = append(add,
			"GOTOOLCHAIN=local",
			"GOENV="+filepath.Join(config, "go", "env"),
			"GOPATH="+filepath.Join(home, "go"),
			"GOBIN="+filepath.Join(home, "go", "bin"),
			"GOTMPDIR="+tmp,
		)
	case toolenv.Node:
		add = append(add,
			"NPM_CONFIG_USERCONFIG="+filepath.Join(home, ".npmrc"),
			"npm_config_userconfig="+filepath.Join(home, ".npmrc"),
			"NPM_CONFIG_PREFIX="+filepath.Join(home, ".npm-global"),
			"npm_config_prefix="+filepath.Join(home, ".npm-global"),
			"COREPACK_HOME="+filepath.Join(home, ".cache", "node", "corepack"),
		)
	}
	return add
}

// privateHome creates and returns the task-private home directory under
// the task's private tmp: configuration and run state of the task never
// reach the release directory or the host home.
func privateHome(tmp string) string {
	home := filepath.Join(tmp, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		// Fall back to the task tmp itself, which already exists; the
		// isolation boundary is tmp, the subdir is a courtesy.
		return tmp
	}
	return home
}

// envValue returns the first value of key in env (OS first-occurrence
// semantics).
func envValue(env []string, key string) (string, bool) {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v, true
		}
	}
	return "", false
}

// controlledPathDirs is the authorized directory list for host tool
// selection: an explicit PATH already composed in Request.Env, otherwise
// the host PATH, filtered through procenv.ControlledPath so relative,
// empty and working-directory entries can never shadow or smuggle a host
// tool into the sandbox.
func controlledPathDirs(worktree string, env []string) []string {
	raw, ok := envValue(env, "PATH")
	if !ok {
		raw = os.Getenv("PATH")
	}
	if raw == "" {
		return nil
	}
	return procenv.ControlledPath(worktree, nil, filepath.SplitList(raw))
}

// managedEnvPath reports the PATH a provisioned release bin prepends to:
// the already-accumulated PATH from earlier selected families (so multiple
// families never overwrite each other's selected distribution), otherwise
// the authorized controlled dirs derived from Request.Env / host PATH. An
// empty controlled PATH falls back to fixed system entries on Unix after
// the release bin, so a minimal Go build still finds shell/system tools
// while the selected bin always leads.
func managedEnvPath(req Request, priorAdditions []string) string {
	if p, ok := envValue(priorAdditions, "PATH"); ok {
		return p
	}
	if dirs := controlledPathDirs(req.Worktree, req.Env); len(dirs) > 0 {
		return strings.Join(dirs, string(os.PathListSeparator))
	}
	if runtime.GOOS == "windows" {
		return ""
	}
	return "/usr/bin:/bin"
}

// prependPath prepends dir to base with exactly one separator.
func prependPath(dir, base string) string {
	if base == "" {
		return dir
	}
	return dir + string(os.PathListSeparator) + base
}

// overrideEnv drops every entry of env whose key appears in overrides, so
// the overrides can be appended afterwards with exactly-one semantics: the
// OS takes the first occurrence of a duplicated variable, so a kept ambient
// PATH or HOME would silently defeat the overrides.
func overrideEnv(env, overrides []string) []string {
	keys := make(map[string]bool, len(overrides))
	for _, kv := range overrides {
		if k, _, ok := strings.Cut(kv, "="); ok {
			keys[k] = true
		}
	}
	out := env[:0:0]
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if ok && keys[k] {
			continue
		}
		out = append(out, kv)
	}
	return out
}
