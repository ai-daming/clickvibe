package team

// Writable-set derivation plus the task-private environment composition and
// bounded host-version probing helpers of the managed toolchain entry
// (Issues #1019, #1021 and #1030). The Go/Node selection, supply and
// default-release logic live in internal/execprep; the Team-specific
// writable set (which also sees the evidence stage dir), the task-private
// HOME/config/temp wiring and the whole-family functional probes stay
// here so the isolation boundary remains easy to audit. The JDK, Python
// and pnpm families resolve through the Team plan flow and rely on these
// helpers.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// toolchainEnvWritable computes the writable set for a composed toolchain
// environment, adding the caller's task tmp when env does not already name
// a TMPDIR (as in direct unit calls). extraWritable names additional
// task-writable directories already decided for this run (the evidence
// stage dir); it is appended verbatim because writableDirs only derives
// directories from recognized environment keys.
func toolchainEnvWritable(env, additions []string, tmp string, extraWritable []string) []string {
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
	out := writableDirs(combined)
	return append(out, extraWritable...)
}

// toolchainProbeEnv composes the complete environment a host candidate
// probe runs under: the run's composed additions applied over the ambient
// environment — the same environment the launch itself will effectively
// run under. One composition for every candidate flow (managed families,
// host JDK and the configured development tools alike).
func toolchainProbeEnv(env []string) []string {
	return append(overrideEnv(os.Environ(), env), env...)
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

// toolchainPrivateEnv is the environment for a provisioned run: a private
// HOME plus explicit config/cache/state paths under it, so ambient XDG,
// Go and npm user-config overrides cannot write outside the task's private
// tree. Dependency cache variables from memberEnv (GOMODCACHE, GOCACHE,
// npm_config_cache, ...) are deliberately not overridden.
func toolchainPrivateEnv(tool toolenv.Tool, tmp string) (string, []string) {
	return toolchainPrivateEnvTools([]toolenv.Tool{tool}, tmp)
}

// toolchainPrivateEnvTools composes one private task environment for all
// selected tool families without duplicating the shared HOME/XDG/TMPDIR
// entries when a command needs more than one managed release.
func toolchainPrivateEnvTools(tools []toolenv.Tool, tmp string) (string, []string) {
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
	seen := map[toolenv.Tool]bool{}
	for _, tool := range tools {
		if seen[tool] {
			continue
		}
		seen[tool] = true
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
	}
	return home, add
}

// toolEnvNormalized normalizes a probed version for comparison: leading
// "go"/"Python "/"v" markers are stripped, so "1.27.5", "go1.27.5",
// "v22.14.0"/"22.14.0" and "Python 3.14.4"/"3.14.4" compare by their
// version cores.
func toolEnvNormalized(tool toolenv.Tool, version string) string {
	v := strings.TrimSpace(version)
	if tool == toolenv.Go {
		v = strings.TrimPrefix(v, "go version go")
		v = strings.TrimPrefix(v, "go")
	}
	if tool == toolenv.Python {
		v = strings.TrimPrefix(v, "Python ")
	}
	v = strings.TrimPrefix(v, "v")
	if i := strings.IndexAny(v, " \t\r\n"); i >= 0 {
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
	return toolchainProbeVersionEnv(ctx, path, bin, tool, nil)
}

// toolchainProbeVersionEnv probes a host binary with an explicit base
// environment (nil keeps the current process environment). It supports
// the functional/version probes of every managed family:
//   - Go: go version with GOTOOLCHAIN/GOENV/GOWORK/GO111MODULE pinned to
//     local/off so a probe never triggers an implicit toolchain download;
//   - Node.js: node --version;
//   - JDK: java -version (stderr/stdout, including "openjdk version");
//   - Python: python3 --version;
//   - pnpm: pnpm --version under the caller's selected-Node PATH.
func toolchainProbeVersionEnv(ctx context.Context, path, bin string, tool toolenv.Tool, baseEnv []string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	env := append([]string(nil), baseEnv...)
	if baseEnv == nil {
		env = os.Environ()
	}
	arg := "version"
	switch tool {
	case toolenv.Node:
		arg = "--version"
	case toolenv.JDK:
		arg = "-version"
	case toolenv.Python, toolenv.Pnpm:
		arg = "--version"
	default:
		// Go probe must never trigger an implicit toolchain download from
		// the caller's cwd, go env file or workspace.
		env = localGoProbeEnv(env)
	}
	cmd := exec.CommandContext(pctx, path, arg)
	cmd.Env = env
	setProbeProcessGroup(cmd)
	// Bounded process-group cleanup (#1198): when the deadline fires, the
	// whole probe process group is killed, so a launcher that kept
	// re-executing itself or any child it spawned cannot outlive the probe.
	cmd.Cancel = func() error {
		killProbeGroup(cmd)
		return nil
	}
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		return ""
	}
	text := strings.TrimSpace(string(out))
	switch tool {
	case toolenv.JDK:
		return parseJDKVersion(text)
	case toolenv.Pnpm:
		// pnpm prints one bare version line.
		if i := strings.IndexAny(text, "\r\n"); i >= 0 {
			text = text[:i]
		}
		return strings.TrimSpace(text)
	}
	return toolEnvNormalized(tool, text)
}

func localGoProbeEnv(env []string) []string {
	overrides := []string{"GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GO111MODULE=off"}
	return append(overrideEnv(env, overrides), overrides...)
}

// parseJDKVersion extracts the version from java -version output such as
// `openjdk version "21.0.5" 2025-04-15` or `java version "1.8.0_392"`.
func parseJDKVersion(out string) string {
	if i := strings.Index(out, `version "`); i >= 0 {
		rest := out[i+len(`version "`):]
		if j := strings.IndexByte(rest, '"'); j >= 0 {
			return strings.TrimSpace(rest[:j])
		}
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		for i, f := range fields {
			if f == "version" && i+1 < len(fields) {
				return strings.Trim(strings.TrimSpace(fields[i+1]), `"`)
			}
		}
		if len(fields) >= 2 && (fields[0] == "javac" || fields[0] == "java") {
			return strings.Trim(fields[1], `"`)
		}
	}
	return ""
}

// jdkHomeFromBinary derives JAVA_HOME from a probed java executable. A
// symlinked host launcher is resolved first so the real JDK home is used.
// A macOS system launcher (/usr/bin/java, /usr/bin/javac — hard-linked
// stubs whose symlink resolution and sibling checks still look like a JDK)
// is never a JDK home: deriving one from it yields /usr and, under
// JAVA_HOME=/usr, makes the launcher re-execute itself (#1198), so an
// empty home is reported instead.
func jdkHomeFromBinary(binary string) string {
	real := binary
	if r, err := filepath.EvalSymlinks(binary); err == nil {
		real = r
	}
	if jdkSystemLauncherPath(real) {
		return ""
	}
	home := filepath.Dir(real)
	if filepath.Base(home) == "bin" {
		home = filepath.Dir(home)
	}
	if filepath.Dir(home) == home || home == "/usr" || home == "/usr/local" {
		return ""
	}
	return home
}
