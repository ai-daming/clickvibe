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
// Resolution for the named family:
//  1. A binary already on the host PATH wins when it is compatible: a
//     stable host release with the same major version and not lower than
//     the default (Go 1.27.4, Node.js 26.13.0) is reused; a next major
//     version or a pre-release is not assumed compatible.
//  2. Otherwise the managed toolchain is provisioned through
//     provision.Acquire against the shared managed tool cache, which
//     requires the cache's ownership, overlap and shared-lease checks to
//     pass first. A failed cache check never starts a download.
//
// The selected entry is what actually launches: the resolved absolute
// binary path (host or release) replaces argv[0], so PATH differences
// between the Runner process and the sandbox, relative PATH entries, or a
// Windows go.exe name can never make the probe see one binary while the
// task executes another. A provisioned release contributes: the release
// bin/ prepended to PATH, a task-private HOME, config/cache/state/temp
// directories and tool config files under the member tmp (ambient
// XDG/GOENV/NPM_CONFIG_USERCONFIG overrides cannot send configuration
// outside it), and GOTOOLCHAIN=local for Go so a build can never silently
// download a toolchain past the selected one. Existing dependency caches and the worktree install remain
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
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// Default release versions used when the host has no compatible binary and
// the project declares no version: Go and Node.js match the versions
// approved for the current Runner environment manifest (apps/go.mod and
// .node-version); JDK 21 and Python 3 are the compatibility lines from the
// Runner environment design. pnpm has no default and always requires an
// exact project declaration.
const (
	defaultGoVersion     = "1.27.4"
	defaultNodeVersion   = "26.13.0"
	defaultJDKVersion    = "21"
	defaultPythonVersion = "3"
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
	name := toolchainCommandName(argv[0])
	if name == "" || strings.ContainsAny(name, `:/\`) {
		return nil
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
	case "java", "javac":
		add(toolenv.JDK)
	case "python", "python3":
		add(toolenv.Python)
	case "pnpm":
		add(toolenv.Pnpm)
	}
	return out
}

// toolchainCommandName normalizes an argv[0] command name for family
// matching: on Windows the trailing .exe is dropped case-insensitively;
// elsewhere the name is used as written.
func toolchainCommandName(argv0 string) string {
	if runtime.GOOS == "windows" {
		return strings.TrimSuffix(strings.ToLower(argv0), ".exe")
	}
	return argv0
}

// toolchainEntryName maps the requested command name to the executable
// the command must actually launch. nodejs is the same program as node;
// python is the Python 3 launcher python3 (the canonical Python release
// entry); every other family entry (go, gofmt, npm, npx, corepack, java,
// javac, pnpm) launches under its own name: gofmt must never become go and
// npm must never become node.
func toolchainEntryName(tool toolenv.Tool, cmd string) string {
	if tool == toolenv.Node && cmd == "nodejs" {
		return "node"
	}
	if tool == toolenv.Python {
		return "python3"
	}
	return cmd
}

// hostFamilyEntry resolves the requested sibling binary of a compatible
// host family binary (for example gofmt beside the probed go). Only the
// sibling in the same distribution's bin directory is accepted: another
// binary found on PATH could be a different, incompatible build, and the
// task must never silently run it.
func hostFamilyEntry(host, req string) (string, error) {
	sibling := filepath.Join(filepath.Dir(host), req+exeSuffix())
	fi, err := os.Stat(sibling)
	if err == nil && !fi.IsDir() && fi.Mode().Perm()&0o111 != 0 {
		return sibling, nil
	}
	return "", fmt.Errorf("host %s at %s has no executable %s beside it; install a complete host toolchain distribution or configure the Runner's go_build_cache", filepath.Base(host), host, req)
}

// exeSuffix is the executable filename suffix of the host platform.
func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// toolchainBinary is the probe entry binary of a family.
func toolchainBinary(tool toolenv.Tool) string {
	switch tool {
	case toolenv.Go:
		return "go"
	case toolenv.JDK:
		return "java"
	case toolenv.Python:
		return "python3"
	case toolenv.Pnpm:
		return "pnpm"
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

// toolchainEnv resolves the command execution entry for one task command.
// env is the environment additions already composed for this run; the
// returned additions are appended after it. wt is the checkout the command
// will run in, and extraWritable names additional task-writable directories
// already decided for this run (the evidence stage dir), so the
// writable-coverage guard sees the same complete normalized set the
// sandbox will bind. The returned argv is the launch argv: when a bare
// managed family is the command, argv[0] is replaced by the resolved
// absolute binary (host or release), so the probed entry and the executed
// entry are the same file; a shell command string or a relative Gradle
// Wrapper preserves its actual argv while PATH/JAVA_HOME select the
// resolved tools. The caller's report argv stays the original. The close
// function releases every installation acquired here (their shared
// tool-cache leases) and is always non-nil. An error means the command
// cannot run with a usable, unambiguous toolchain: nothing is started and
// nothing was downloaded for a refused family/cache.
func (t *team) toolchainEnv(ctx context.Context, argv []string, wt, tmp string, env, extraWritable []string) ([]string, []string, func(), error) {
	plan, err := t.buildToolchainPlan(ctx, argv, wt)
	if err != nil {
		return nil, nil, func() {}, err
	}
	if plan == nil || len(plan.required) == 0 {
		// No managed family: the command runs untouched, and the launch
		// argv must stay the complete original argv (including explicit
		// path-qualified entries) so the sandbox build never sees an
		// empty argv.
		return append([]string(nil), argv...), nil, func() {}, nil
	}
	var closes []func() error
	closeAll := func() {
		for i := len(closes) - 1; i >= 0; i-- {
			_ = closes[i]()
		}
	}
	resolved := map[toolenv.Tool]*resolvedTool{}
	// Node.js is resolved before pnpm so its selected bin directory can lead
	// PATH for the pnpm launcher and the supply pairing probe.
	for _, req := range resolveOrder(plan.required) {
		res, rerr := t.resolveCommandTool(ctx, argv, req, resolved, wt, tmp, env, extraWritable)
		if rerr != nil {
			if plan.needs(toolenv.Pnpm) && req.tool == toolenv.Node {
				rerr = fmt.Errorf("pnpm requires a selected Node.js runtime: %w", rerr)
			}
			closeAll()
			return nil, nil, func() {}, rerr
		}
		if res.closeFn != nil {
			closes = append(closes, res.closeFn)
		}
		resolved[req.tool] = res
	}
	additions := toolchainAdditions(plan, resolved, tmp, env)
	// Final guard against the real Acquire Dir and the complete normalized
	// writable set that sandboxPaths derives (including wt and the stage
	// dir). Any refusal closes every installation acquired for this command.
	for _, req := range plan.required {
		res := resolved[req.tool]
		if res == nil || res.releaseDir == "" {
			continue
		}
		real, nerr := normalizeSandboxDir(res.releaseDir)
		if nerr != nil {
			closeAll()
			return nil, nil, func() {}, fmt.Errorf("managed release %s: %w", res.releaseDir, nerr)
		}
		if err := checkReleaseWritable(argv, wt, toolchainEnvWritable(env, additions, tmp, extraWritable), real); err != nil {
			closeAll()
			return nil, nil, func() {}, err
		}
	}
	// The selected entry is the launched entry for a bare command: pin
	// argv[0] to the resolved absolute binary so the sandbox's PATH or
	// working directory can never resolve the command to a different file
	// than the one probed here. Shell strings and the preserved Gradle
	// Wrapper keep their actual argv.
	launch := append([]string{}, argv...)
	if len(launch) > 0 && plan.pinTool.Valid() {
		if res := resolved[plan.pinTool]; res != nil && res.entry != "" {
			launch[0] = res.entry
		}
	}
	return launch, additions, closeAll, nil
}

// toolCacheIssueText returns the bounded, already-redacted reason the
// shared tool cache was refused (empty when none was recorded).
func (t *team) toolCacheIssueText() string {
	t.cacheMu.Lock()
	defer t.cacheMu.Unlock()
	return t.toolCacheIssue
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
