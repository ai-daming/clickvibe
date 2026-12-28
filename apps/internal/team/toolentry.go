package team

// Task execution entry for managed Go and Node.js toolchains (Issue #1019,
// wave 2). This is the single composition point where a project-check
// command gains a managed toolchain: configured checks and the commands
// whose bare argv names Go (go, gofmt) or Node.js (node, nodejs, npm, npx,
// corepack) are resolved here; every other command is untouched, so
// unrelated tasks never trigger a download. Path-qualified commands
// ("./node", "/usr/bin/node") are left alone: prepending PATH cannot
// replace an explicit executable path.
//
// Resolution per named family:
//  1. A binary already on the host PATH wins when it is compatible. With
//     an explicit process-level version (CV_TOOLCHAIN_GO_VERSION /
//     CV_TOOLCHAIN_NODE_VERSION) compatibility is an exact version match.
//     Under the default configuration a stable host release with the same
//     major version and not lower than the default (Go 1.27.4, Node.js
//     26.13.0) is reused; a next major version or a pre-release is not
//     assumed compatible.
//  2. Otherwise the managed toolchain is provisioned through
//     provision.Acquire against the shared managed tool cache, which
//     requires the cache's ownership, overlap and shared-lease checks to
//     pass first. A failed cache check never starts a download. The
//     explicit version variables are an operator decision in the Runner
//     process; they are never read from repository content or job input.
//
// A provisioned release contributes: the release bin/ prepended to PATH,
// a task-private HOME, config/cache/state/temp directories and tool config
// files under the member tmp (ambient XDG/GOENV/NPM_CONFIG_USERCONFIG
// overrides cannot send configuration outside it), and GOTOOLCHAIN=local
// for Go so a build can never silently download a toolchain past the
// selected one. Existing dependency caches and the worktree install remain
// the caller's (memberEnv) variables. The release directory stays outside
// the sandbox's writable set: before any bind, the real Acquire release
// Dir is compared with the fully normalized writable set that
// sandboxPaths computes (including the checkout worktree). If any
// writable directory covers the release or any renameable ancestor of it
// (including the whole shared cache root turning writable by accident),
// the entry refuses to run instead of exposing the shared release to task
// writes.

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

// Runner-process environment variables holding explicitly configured
// toolchain versions. They are read from the Runner's own environment (an
// operator decision), never derived from repository content or job input.
// They were introduced for this explicit selection path; no earlier Runner
// configuration selected toolchain versions.
const (
	ToolEnvGoVersion   = "CV_TOOLCHAIN_GO_VERSION"
	ToolEnvNodeVersion = "CV_TOOLCHAIN_NODE_VERSION"
)

// Default release versions used when the host has no compatible binary
// and no explicit process-level version is configured. These match the
// versions approved for the current Runner environment manifest.
const (
	defaultGoVersion   = "1.27.4"
	defaultNodeVersion = "26.13.0"
)

// probeTimeout bounds the host toolchain version probe.
const probeTimeout = 10 * time.Second

// provisionAcquire is the supply wave's entry. It is a variable only so
// tests can replace it; production always uses provision.Acquire.
var provisionAcquire = provision.Acquire

// toolchainFamilies reports the managed toolchain families a command
// explicitly names, deduplicated, Go first. Only a bare command name counts:
// a path-qualified executable is already fixed by the command itself and
// PATH prepending cannot change it. Unknown commands name nothing.
func toolchainFamilies(argv []string) []toolenv.Tool {
	if len(argv) == 0 {
		return nil
	}
	name := argv[0]
	if name == "" || strings.ContainsAny(name, `:/\`) {
		return nil
	}
	if runtime.GOOS == "windows" {
		name = strings.TrimSuffix(strings.ToLower(name), ".exe")
	}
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

// toolchainBinary is the probe entry binary of a family.
func toolchainBinary(tool toolenv.Tool) string {
	if tool == toolenv.Go {
		return "go"
	}
	return "node"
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
// the returned additions are appended after it. wt is the checkout the
// command will run in, so the writable-coverage guard sees the same
// normalized directories the sandbox will bind. The returned close
// function releases every installation acquired here (their shared
// tool-cache leases) and is always non-nil. An error means the command
// cannot run with a usable, unambiguous toolchain: nothing is started and
// nothing was downloaded for a refused family/cache.
func (t *team) toolchainEnv(ctx context.Context, argv []string, wt, tmp string, env []string) ([]string, func(), error) {
	var additions []string
	var closes []func() error
	closeAll := func() {
		for i := len(closes) - 1; i >= 0; i-- {
			_ = closes[i]()
		}
	}
	families := toolchainFamilies(argv)
	if len(families) == 0 {
		return nil, func() {}, nil
	}
	var releases []string
	for _, tool := range families {
		add, release, closeFn, err := t.resolveToolchain(ctx, argv, wt, tool, tmp, env)
		if err != nil {
			if closeFn != nil {
				_ = closeFn()
			}
			closeAll()
			return nil, func() {}, err
		}
		if closeFn != nil {
			closes = append(closes, closeFn)
		}
		additions = append(additions, add...)
		if release != "" {
			releases = append(releases, release)
		}
	}
	// Final guard against the real Acquire Dir and the complete normalized
	// writable set that sandboxPaths derives (including wt). Any refusal
	// closes every installation acquired for this command.
	for _, release := range releases {
		real, err := normalizeSandboxDir(release)
		if err != nil {
			closeAll()
			return nil, func() {}, fmt.Errorf("managed release %s: %w", release, err)
		}
		if err := checkReleaseWritable(argv, wt, toolchainEnvWritable(env, additions, tmp), real); err != nil {
			closeAll()
			return nil, func() {}, err
		}
	}
	return additions, closeAll, nil
}

// toolCacheIssueText returns the bounded, already-redacted reason the
// shared tool cache was refused (empty when none was recorded).
func (t *team) toolCacheIssueText() string {
	t.cacheMu.Lock()
	defer t.cacheMu.Unlock()
	return t.toolCacheIssue
}

// resolveToolchain resolves one family to environment additions. Host wins
// when it is present and compatible; the managed release is provisioned
// when the host is absent or clearly incompatible.
func (t *team) resolveToolchain(ctx context.Context, argv []string, wt string, tool toolenv.Tool, tmp string, env []string) ([]string, string, func() error, error) {
	bin := toolchainBinary(tool)
	target, explicit := toolEnvTargetVersion(tool)
	if explicit {
		if raw := strings.TrimSpace(os.Getenv(toolEnvVersionVar(tool))); !(toolenv.Spec{Tool: tool, Version: target}).Valid() {
			return nil, "", nil, fmt.Errorf("%s: configured version %q is not a usable release version", tool, raw)
		}
	}
	spec := toolenv.Spec{Tool: tool, Version: target}
	if !spec.Valid() {
		return nil, "", nil, fmt.Errorf("%s: release version %q is not usable", tool, target)
	}
	if host, hostErr := exec.LookPath(bin); hostErr == nil {
		hostVersion := toolchainProbeVersion(ctx, host, bin, tool)
		compatible := false
		if explicit {
			compatible = hostVersion != "" && hostVersion == target
		} else {
			compatible = toolEnvDefaultCompatible(hostVersion, target)
		}
		if compatible {
			// The approved host version stays the host default: PATH is
			// untouched. Go still may not download a different toolchain
			// past the selected one.
			if tool == toolenv.Go {
				return []string{"GOTOOLCHAIN=local"}, "", nil, nil
			}
			return nil, "", nil, nil
		}
	}
	// No usable host binary (or a clearly incompatible one): provision.
	if t.cachePath == "" {
		return nil, "", nil, fmt.Errorf("%s: no managed tool cache configured; install a compatible host %s or configure the Runner's go_build_cache", tool, bin)
	}
	root := t.resolveSharedToolCache()
	if root == "" {
		if reason := t.toolCacheIssueText(); reason != "" {
			return nil, "", nil, fmt.Errorf("%s: managed tool cache unavailable: %s", tool, reason)
		}
		return nil, "", nil, fmt.Errorf("%s: no managed tool cache configured; install a compatible host %s or configure the Runner's go_build_cache", tool, bin)
	}
	layout := gocache.ToolsLayout(t.cachePath)
	if layout.Path != root {
		return nil, "", nil, fmt.Errorf("%s: managed tool cache %s does not match the validated layout", tool, root)
	}
	// Check the planned release path before Acquire so an accidentally
	// writable release/ancestor refuses before any download starts. The
	// same check runs again on the real Acquire Dir before the command runs.
	planned := toolenv.HostDir(root, spec)
	plannedReal, err := canonicalPlannedDir(planned)
	if err != nil {
		return nil, "", nil, fmt.Errorf("%s %s: inspect managed release path: %w", tool, spec.Version, err)
	}
	if err := checkReleaseWritable(argv, wt, toolchainEnvWritable(env, nil, tmp), plannedReal); err != nil {
		return nil, "", nil, err
	}
	inst, err := provisionAcquire(ctx, layout, spec)
	if err != nil {
		return nil, "", nil, fmt.Errorf("%s %s: %w", tool, spec.Version, err)
	}
	dir := inst.Dir
	fail := func(err error) ([]string, string, func() error, error) {
		_ = inst.Close()
		return nil, "", nil, err
	}
	if err := toolenv.Validate(dir, spec, runtime.GOOS, runtime.GOARCH); err != nil {
		return fail(fmt.Errorf("%s %s: %w", tool, spec.Version, err))
	}
	binPath := filepath.Join(toolenv.BinDir(dir), bin)
	if fi, err := os.Stat(binPath); err != nil || fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
		return fail(fmt.Errorf("%s %s: provisioned release has no executable %s (%s)", tool, spec.Version, bin, binPath))
	}
	_, private := toolchainPrivateEnv(tool, tmp)
	add := []string{
		"PATH=" + toolchainPath(toolenv.BinDir(dir), toolEnvPath(env)),
	}
	add = append(add, private...)
	realDir, err := normalizeSandboxDir(dir)
	if err != nil {
		return fail(fmt.Errorf("managed release %s: %w", dir, err))
	}
	if err := checkReleaseWritable(argv, wt, toolchainEnvWritable(env, add, tmp), realDir); err != nil {
		return fail(err)
	}
	return add, dir, inst.Close, nil
}

// checkReleaseWritable compares a canonical release directory with the
// fully normalized writable set that sandboxPaths derives for this exact
// command/worktree. Any writable directory covering the release or lying
// inside it (including a renameable ancestor such as the whole shared cache
// root) refuses the command before any bind is built.
func checkReleaseWritable(argv []string, wt string, writable []string, release string) error {
	paths, err := sandboxPaths(argv, wt, writable)
	if err != nil {
		return fmt.Errorf("managed release write guard: %w", err)
	}
	for _, w := range paths.writable {
		if containsPath(w, release) || containsPath(release, w) {
			return fmt.Errorf("managed release: task-writable directory %s covers the managed release %s; refusing to run against a writable toolchain", w, release)
		}
	}
	return nil
}

// canonicalPlannedDir canonicalizes a release path that Acquire may not
// have created yet: it resolves the nearest existing ancestor through the
// same symlink-refusing normalization sandboxPaths uses, then reattaches
// the planned suffix.
func canonicalPlannedDir(p string) (string, error) {
	clean := filepath.Clean(p)
	if !filepath.IsAbs(clean) {
		return "", fmt.Errorf("path %q is not absolute", p)
	}
	cur := clean
	var tail []string
	for {
		fi, err := os.Lstat(cur)
		if err == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return "", fmt.Errorf("%s is not a real directory", cur)
			}
			real, err := normalizeSandboxDir(cur)
			if err != nil {
				return "", err
			}
			for i := len(tail) - 1; i >= 0; i-- {
				real = filepath.Join(real, tail[i])
			}
			return real, nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("no existing ancestor for %s", p)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}
