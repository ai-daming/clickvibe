package team

// Environment composition and host-version probing helpers for the managed
// Go and Node.js toolchain entry (Issue #1019, wave 2). Keeping the
// task-private HOME/config/temp wiring and the bounded host probe beside
// each other makes the isolation boundary easy to audit.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// toolEnvVersionVar names the Runner configuration variable that selects
// the explicit version of a family.
func toolEnvVersionVar(tool toolenv.Tool) string {
	if tool == toolenv.Go {
		return ToolEnvGoVersion
	}
	return ToolEnvNodeVersion
}

// toolEnvDefaultVersion is the built-in default release for a family.
func toolEnvDefaultVersion(tool toolenv.Tool) string {
	if tool == toolenv.Go {
		return defaultGoVersion
	}
	return defaultNodeVersion
}

// toolEnvTargetVersion resolves the requested version and whether it came
// from an explicit operator setting. Without one the built-in default is
// requested, so an empty PATH under the default configuration can still be
// prepared.
func toolEnvTargetVersion(tool toolenv.Tool) (version string, explicit bool) {
	if raw := strings.TrimSpace(os.Getenv(toolEnvVersionVar(tool))); raw != "" {
		return toolEnvNormalized(tool, raw), true
	}
	return toolEnvDefaultVersion(tool), false
}

// toolchainPrivateEnv is the environment for a provisioned run: a private
// HOME plus explicit config/cache/state paths under it, so ambient XDG,
// Go and npm user-config overrides cannot write outside the task's private
// tree. Dependency cache variables from memberEnv (GOMODCACHE, GOCACHE,
// npm_config_cache, ...) are deliberately not overridden.
func toolchainPrivateEnv(tool toolenv.Tool, tmp string) (string, []string) {
	home := toolEnvPrivateHome(tmp)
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
	return home, add
}

// toolchainEnvWritable computes the writable set for a composed toolchain
// environment, adding the caller's task tmp when env does not already name
// a TMPDIR (as in direct unit calls).
func toolchainEnvWritable(env, additions []string, tmp string) []string {
	combined := append(append([]string{}, env...), additions...)
	hasTmp := false
	for _, kv := range combined {
		if v, ok := strings.CutPrefix(kv, "TMPDIR="); ok && v != "" {
			hasTmp = true
			break
		}
	}
	if !hasTmp && tmp != "" {
		combined = append(combined, "TMPDIR="+tmp)
	}
	return writableDirs(combined)
}

// toolEnvPath reports the PATH the additions prepend to: an explicit PATH
// already composed for this run, otherwise the host PATH. An empty host
// PATH falls back to fixed system entries after the release bin, so a
// minimal Go build still finds shell/system tools while the managed bin
// always leads.
func toolEnvPath(env []string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok && v != "" {
			return v
		}
	}
	if p := os.Getenv("PATH"); p != "" {
		return p
	}
	if runtime.GOOS == "windows" {
		return ""
	}
	return "/usr/bin:/bin"
}

// toolchainPath prepends dir to base with exactly one separator.
func toolchainPath(dir, base string) string {
	if base == "" {
		return dir
	}
	return dir + string(os.PathListSeparator) + base
}

// toolEnvPrivateHome creates and returns the task-private home directory
// under the member's private tmp: configuration and run state of the task
// never reach the release directory or the host home.
func toolEnvPrivateHome(tmp string) string {
	home := filepath.Join(tmp, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		// Fall back to the member tmp itself, which already exists; the
		// isolation boundary is tmp, the subdir is a courtesy.
		return tmp
	}
	return home
}

// toolEnvNormalized normalizes a configured or probed version for
// comparison: leading "go"/"v" markers are stripped, so "1.27.5",
// "go1.27.5" and "v22.14.0"/"22.14.0" compare by their version cores.
func toolEnvNormalized(tool toolenv.Tool, version string) string {
	v := strings.TrimSpace(version)
	if tool == toolenv.Go {
		v = strings.TrimPrefix(v, "go version go")
		v = strings.TrimPrefix(v, "go")
	}
	v = strings.TrimPrefix(v, "v")
	if i := strings.IndexAny(v, " \t"); i >= 0 {
		v = v[:i]
	}
	return v
}

// parseStableVersion accepts exactly the stable three-part numeric form
// Go and Node.js print for releases. Pre-release or development markers do
// not parse and are never treated as a compatible default host release.
func parseStableVersion(v string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, part := range parts {
		if part == "" {
			return out, false
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return out, false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// toolEnvDefaultCompatible reports whether a stable host release may be
// reused under the default configuration: same major version and not lower
// than the default. A next major version is never assumed compatible.
func toolEnvDefaultCompatible(host, target string) bool {
	h, ok := parseStableVersion(host)
	if !ok {
		return false
	}
	w, ok := parseStableVersion(target)
	if !ok {
		return false
	}
	if h[0] != w[0] {
		return false
	}
	for i := 0; i < 3; i++ {
		if h[i] != w[i] {
			return h[i] > w[i]
		}
	}
	return true
}

// toolchainProbeVersion probes a host binary's reported version with a
// bounded timeout bound to the caller's context. An empty string means the
// probe failed: the host version could not be verified as compatible.
func toolchainProbeVersion(ctx context.Context, path, bin string, tool toolenv.Tool) string {
	if ctx == nil {
		ctx = context.Background()
	}
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	arg := "version"
	env := os.Environ()
	if bin == "node" {
		arg = "--version"
	} else {
		// The Go probe must never trigger an implicit toolchain download
		// from the caller's cwd, go env file or workspace.
		overrides := []string{"GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GO111MODULE=off"}
		env = append(overrideEnv(env, overrides), overrides...)
	}
	cmd := exec.CommandContext(pctx, path, arg)
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return toolEnvNormalized(tool, strings.TrimSpace(string(out)))
}
