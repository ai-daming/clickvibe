package team

// Task execution entry for managed Go and Node.js toolchains (Issue #1019,
// wave 2). This is the single composition point where a task command's
// environment gains an explicit toolchain: checks and task commands whose
// argv names Go (go, gofmt) or Node.js (node, nodejs, npm, npx, corepack)
// are resolved here; every other command is untouched, so unrelated tasks
// never trigger a download.
//
// Resolution per named family:
//  1. A binary already on the host PATH wins. When an explicit version is
//     configured for the family, the host binary is probed (`go version` /
//     `node --version`, 10s timeout) and a different reported version counts
//     as clearly incompatible: the managed toolchain is provisioned instead.
//  2. Otherwise the managed toolchain is provisioned through
//     provision.Acquire against the shared managed tool cache. Provisioning
//     requires an explicit version configured in the Runner process
//     environment (CV_TOOLCHAIN_GO_VERSION / CV_TOOLCHAIN_NODE_VERSION);
//     without one the command fails fast with the concrete prerequisite and
//     never downloads implicitly.
//
// A provisioned release contributes: the release bin/ prepended to PATH, a
// task-private HOME (configuration and state never reach the release or the
// host home), and GOTOOLCHAIN=local for Go so a build can never silently
// download a different toolchain past the selected one. The release
// directory itself stays outside the sandbox's writable set: if any
// writable directory would cover the release directory or any of its
// renameable ancestors (including the whole shared cache root turning
// writable by accident), the entry refuses to run instead of exposing the
// shared release to task writes.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// Runner-process environment variables holding the explicitly configured
// toolchain versions. They are read from the Runner's own environment (an
// operator decision), never derived from repository content or job input.
const (
	ToolEnvGoVersion   = "CV_TOOLCHAIN_GO_VERSION"
	ToolEnvNodeVersion = "CV_TOOLCHAIN_NODE_VERSION"
)

// probeTimeout bounds the host toolchain version probe.
const probeTimeout = 10 * time.Second

// provisionAcquire is the supply wave's entry. It is a variable only so
// tests can replace it; production always uses provision.Acquire.
var provisionAcquire = provision.Acquire

// toolchainFamilies reports the managed toolchain families the command
// explicitly names, deduplicated, Go first. Unknown commands name nothing.
func toolchainFamilies(argv []string) []toolenv.Tool {
	if len(argv) == 0 {
		return nil
	}
	name := filepath.Base(argv[0])
	name = strings.TrimSuffix(name, ".exe")
	var out []toolenv.Tool
	seen := map[toolenv.Tool]bool{}
	add := func(t toolenv.Tool) {
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	switch name {
	case "go", "gofmt":
		add(toolenv.Go)
	case "node", "nodejs", "npm", "npx", "corepack":
		add(toolenv.Node)
	}
	return out
}

// toolchainBinary is the probe/entry binary of a family.
func toolchainBinary(tool toolenv.Tool) string {
	if tool == toolenv.Go {
		return "go"
	}
	return "node"
}

// toolEnvVersionVar names the Runner configuration variable that selects
// the explicit version of a family.
func toolEnvVersionVar(tool toolenv.Tool) string {
	if tool == toolenv.Go {
		return ToolEnvGoVersion
	}
	return ToolEnvNodeVersion
}

// overrideEnv drops every entry of env whose key appears in overrides, so
// the overrides can be appended afterwards with exactly-one semantics: the
// OS takes the first occurrence of a duplicated variable, so a kept ambient
// PATH or HOME would silently defeat the toolchain additions.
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

// toolchainEnv resolves the explicit Go/Node execution entry for one task
// command. env is the environment additions already composed for this run;
// the returned additions are appended after it. The returned close function
// releases every installation acquired here (their shared tool-cache
// leases) and is always non-nil. An error means the command cannot run with
// a usable, unambiguous toolchain: nothing is started and nothing was
// downloaded for the failed family beyond what Acquire itself reports.
func (t *team) toolchainEnv(ctx context.Context, argv []string, tmp string, env []string) ([]string, func(), error) {
	var additions []string
	var closes []func() error
	closeAll := func() {
		for _, c := range closes {
			c()
		}
	}
	for _, tool := range toolchainFamilies(argv) {
		add, closeFn, err := t.resolveToolchain(ctx, tool, tmp, env)
		if err != nil {
			closeAll()
			return nil, func() {}, err
		}
		if err := refuseReleaseWrites(env, add, tool); err != nil {
			closeAll()
			return nil, func() {}, err
		}
		additions = append(additions, add...)
		if closeFn != nil {
			closes = append(closes, closeFn)
		}
	}
	return additions, closeAll, nil
}

// resolveToolchain resolves one family to environment additions. Host wins
// when it is present and compatible; the managed release is provisioned
// when the host is absent or clearly incompatible.
func (t *team) resolveToolchain(ctx context.Context, tool toolenv.Tool, tmp string, env []string) ([]string, func() error, error) {
	bin := toolchainBinary(tool)
	explicit := strings.TrimSpace(os.Getenv(toolEnvVersionVar(tool)))
	host, hostErr := exec.LookPath(bin)
	if hostErr == nil {
		if explicit == "" || toolchainProbeVersion(host, bin) == toolEnvNormalized(tool, explicit) {
			// The approved host version stays the host default: PATH is
			// untouched. Go still may not download a different toolchain
			// past the selected one.
			if tool == toolenv.Go {
				return []string{"GOTOOLCHAIN=local"}, nil, nil
			}
			return nil, nil, nil
		}
	}
	// No usable host binary (or a clearly incompatible one): provision.
	if explicit == "" {
		return nil, nil, fmt.Errorf("%s: no %s on PATH and no explicit version configured (set %s or install a host %s); no automatic download",
			tool, bin, toolEnvVersionVar(tool), bin)
	}
	spec := toolenv.Spec{Tool: tool, Version: toolEnvNormalized(tool, explicit)}
	if !spec.Valid() {
		return nil, nil, fmt.Errorf("%s: configured version %q is not a usable release version", tool, explicit)
	}
	if t.cachePath == "" {
		return nil, nil, fmt.Errorf("%s: no managed tool cache configured; install a host %s or configure the Runner's go_build_cache", tool, bin)
	}
	layout := gocache.ToolsLayout(t.cachePath)
	inst, err := provisionAcquire(ctx, layout, spec)
	if err != nil {
		return nil, nil, fmt.Errorf("%s %s: %w", tool, spec.Version, err)
	}
	dir := inst.Dir
	if err := toolenv.Validate(dir, spec, runtime.GOOS, runtime.GOARCH); err != nil {
		inst.Close()
		return nil, nil, fmt.Errorf("%s %s: %w", tool, spec.Version, err)
	}
	binPath := filepath.Join(toolenv.BinDir(dir), bin)
	if fi, err := os.Stat(binPath); err != nil || fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
		inst.Close()
		return nil, nil, fmt.Errorf("%s %s: provisioned release has no executable %s (%s)", tool, spec.Version, bin, binPath)
	}
	add := []string{
		"PATH=" + toolenv.BinDir(dir) + string(os.PathListSeparator) + toolEnvPath(env),
		"HOME=" + toolEnvPrivateHome(tmp),
	}
	if tool == toolenv.Go {
		add = append(add, "GOTOOLCHAIN=local")
	}
	return add, inst.Close, nil
}

// refuseReleaseWrites refuses the composition when any directory the task
// can write (the already-computed writable set of env, plus the additions'
// private home) covers the release directory or lies inside it. This is the
// in-process guard that keeps an accidentally writable shared cache root or
// release ancestor from turning the shared toolchain into task-writeable
// state; the platform sandbox denies the writes regardless.
func refuseReleaseWrites(env, additions []string, tool toolenv.Tool) error {
	dir := toolEnvReleaseDir(additions)
	if dir == "" {
		return nil
	}
	for _, w := range writableDirs(env) {
		if containsPath(w, dir) || containsPath(dir, w) {
			return fmt.Errorf("%s: task-writable directory %s covers the managed release %s; refusing to run against a writable toolchain", tool, w, dir)
		}
	}
	return nil
}

// toolEnvReleaseDir extracts the managed release directory recorded in the
// additions (the bin dir's parent), empty when the host toolchain won.
func toolEnvReleaseDir(additions []string) string {
	for _, kv := range additions {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			first, _, _ := strings.Cut(v, string(os.PathListSeparator))
			if strings.Contains(first, string(filepath.Separator)+"toolchain"+string(filepath.Separator)) {
				return filepath.Dir(first)
			}
			return ""
		}
	}
	return ""
}

// toolEnvPath reports the PATH the additions prepend to: an explicit PATH
// already composed for this run, otherwise the host PATH.
func toolEnvPath(env []string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok && v != "" {
			return v
		}
	}
	return os.Getenv("PATH")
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
// comparison: leading "go"/"v" markers are stripped, so "1.27.5", "go1.27.5"
// and "v22.14.0"/"22.14.0" compare by their version cores.
func toolEnvNormalized(tool toolenv.Tool, version string) string {
	v := strings.TrimSpace(version)
	v = strings.TrimPrefix(v, "go version go")
	v = strings.TrimPrefix(v, "go")
	v = strings.TrimPrefix(v, "v")
	if i := strings.IndexAny(v, " \t"); i >= 0 {
		v = v[:i]
	}
	return v
}

// toolchainProbeVersion probes a host binary's reported version with a
// bounded timeout. An empty string means the probe failed: the host version
// could not be verified as compatible.
func toolchainProbeVersion(path, bin string) string {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	arg := "version"
	if bin == "node" {
		arg = "--version"
	}
	out, err := exec.CommandContext(ctx, path, arg).Output()
	if err != nil {
		return ""
	}
	return toolEnvNormalized(toolenv.Go, strings.TrimSpace(string(out)))
}
