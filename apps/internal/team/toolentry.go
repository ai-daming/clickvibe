package team

// Task execution entry adapter for managed Go and Node.js toolchains
// (Issue #1019 wave 2, refactored onto the shared execution-preparation
// contract of Issue #1021 wave 1). The selection/version/supply core lives
// in internal/execprep so Team checks and other platform entries (for
// example Node platform verification) resolve one command's toolchain
// through the same code path without duplicating version choice,
// cache/lease handling or supply.
//
// Team supplies the three entry-specific pieces of the contract:
//   - the managed shared tool cache resolved and leased once per team
//     (resolveSharedToolCache / toolCacheIssueText);
//   - the environment additions already composed for this check run plus
//     the evidence stage dir;
//   - the existing sandbox read/write guard (normalizeSandboxDir and
//     checkReleaseWritable over the fully normalized sandboxPaths set).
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
// download a toolchain past the selected one. Existing dependency caches
// and the worktree install remain the caller's (memberEnv) variables. The
// release directory stays outside the sandbox's writable set: before any
// bind, the real Acquire release Dir is compared with the fully normalized
// writable set that sandboxPaths computes (including the checkout
// worktree). If any writable directory covers the release or any renameable
// ancestor of it (including the whole shared cache root turning writable by
// accident), the entry refuses to run instead of exposing the shared
// release to task writes.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// Default release versions used when the host has no compatible binary
// and the project declares no version. The Go and Node.js defaults alias
// the single authoritative values in execprep; JDK 21 and Python 3 are
// the compatibility lines from the Runner environment design (#1030).
// pnpm has no default and always requires an exact project declaration.
const (
	defaultGoVersion     = execprep.DefaultGoVersion
	defaultNodeVersion   = execprep.DefaultNodeVersion
	defaultJDKVersion    = "21"
	defaultPythonVersion = "3"
)

// probeTimeout bounds one host toolchain version/functional probe of the
// Team families entry (execprep's shared Go/Node probe keeps its own
// bound). It is a variable only so failure-path tests can bound the
// launcher-loop recovery; production always uses the 10s bound.
var probeTimeout = 10 * time.Second

// provisionAcquire is the supply wave's entry. It is a variable only so
// tests can replace it; production always uses provision.Acquire.
var provisionAcquire = provision.Acquire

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
// nothing was downloaded for a refused family/cache. The typed error is
// *execprep.MissingError, distinct from a real command exit.
func (t *team) toolchainEnv(ctx context.Context, argv []string, wt, tmp string, env, extraWritable []string) ([]string, []string, func(), error) {
	_, launch, additions, closeFn, err := t.planAndResolveToolchain(ctx, argv, wt, tmp, env, extraWritable, nil)
	if err != nil {
		return nil, nil, func() {}, err
	}
	return launch, additions, closeFn, nil
}

// planAndResolveToolchain builds a plan once and resolves that same plan,
// returning it with the resolved map populated for callers that map the
// selection into evidence. No second plan is ever built from the argv.
func (t *team) planAndResolveToolchain(ctx context.Context, argv []string, wt, tmp string, env, extraWritable []string, extra []toolenv.Tool) (*toolPlan, []string, []string, func(), error) {
	dirs := t.toolchainDirs()
	plan, err := buildToolchainPlanWithDirs(ctx, argv, wt, extra, dirs)
	if err != nil {
		return nil, nil, nil, func() {}, err
	}
	if plan == nil || (len(plan.required) == 0 && len(plan.devTools) == 0) {
		// No managed family: the command runs untouched, and the launch
		// argv must stay the complete original argv (including explicit
		// path-qualified entries) so the sandbox build never sees an
		// empty argv.
		return plan, append([]string(nil), argv...), nil, func() {}, nil
	}
	if err := plan.chooseVersions(plan.required); err != nil {
		return plan, nil, nil, func() {}, err
	}
	launch, additions, closeFn, err := t.resolveToolchainPlanWith(ctx, plan, argv, wt, tmp, env, extraWritable, dirs, nil, nil)
	if err != nil {
		return plan, nil, nil, func() {}, err
	}
	return plan, launch, additions, closeFn, nil
}

// resolveToolchainPlan resolves an already-built plan to its launch argv,
// environment additions and close function, recording each family's
// resolved tool on the plan for evidence mapping.
func (t *team) resolveToolchainPlan(ctx context.Context, plan *toolPlan, argv []string, wt, tmp string, env, extraWritable []string) ([]string, []string, func(), error) {
	return t.resolveToolchainPlanWith(ctx, plan, argv, wt, tmp, env, extraWritable, t.toolchainDirs(), nil, nil)
}

// resolveToolchainPlanWith resolves a plan with optional already-selected
// shared families (preResolved) and their close functions (preCloses). A
// pre-resolved family is never resolved a second time; its close runs with
// every installation acquired here under the same all-or-nothing cleanup.
func (t *team) resolveToolchainPlanWith(ctx context.Context, plan *toolPlan, argv []string, wt, tmp string, env, extraWritable, dirs []string, preResolved map[toolenv.Tool]*resolvedTool, preCloses []func() error) ([]string, []string, func(), error) {
	closes := append([]func() error(nil), preCloses...)
	closeAll := func() {
		for i := len(closes) - 1; i >= 0; i-- {
			_ = closes[i]()
		}
	}
	resolved := map[toolenv.Tool]*resolvedTool{}
	for tool, res := range preResolved {
		resolved[tool] = res
	}
	// Node.js is resolved before pnpm so its selected bin directory can lead
	// PATH for the pnpm launcher and the supply pairing probe.
	for _, req := range resolveOrder(plan.required) {
		if _, done := resolved[req.tool]; done {
			continue
		}
		res, rerr := t.resolveCommandTool(ctx, argv, req, resolved, wt, tmp, env, extraWritable, dirs)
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
	// The command-named supported development tools (#1198) verify through
	// the one shared candidate strategy; a configured candidate that cannot
	// run under the real boundary records its cause and the next candidate
	// decides, so a broken first choice never blocks a usable second one.
	if len(plan.devTools) > 0 {
		if err := resolveDevTools(ctx, plan.devTools, wt, tmp, env, extraWritable, resolved[toolenv.JDK]); err != nil {
			closeAll()
			return nil, nil, func() {}, err
		}
	}
	additions := toolchainAdditions(plan, resolved, tmp, env, configuredManagedFamilies(dirs))
	additions, derr := selectedToolPath(plan, resolved, additions, tmp, env)
	if derr != nil {
		closeAll()
		return nil, nil, func() {}, derr
	}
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
	if len(launch) > 0 && plan.pinDev != nil && plan.pinDev.entry != "" {
		launch[0] = plan.pinDev.entry
	}
	plan.resolved = resolved
	return launch, additions, closeAll, nil
}

// prepareToolchain is Team's compatibility adapter onto the shared
// execution-preparation contract. extra, when non-empty, names the managed
// families the caller has proven this command invokes through a wrapper
// (the shared checkenv trace); they are prepared additively and never
// rewrite the argv. requirement, when non-nil, is derived by
// the caller from the current worktree's checkenv facts for this command;
// nil preserves the existing default-release behavior. The result carries
// the per-command selected tool facts for later evidence binding.
func (t *team) prepareToolchain(ctx context.Context, argv []string, wt, tmp string, env, extraWritable []string, extra []toolenv.Tool, requirement execprep.Requirement) (execprep.Result, error) {
	// Non-Go/Node families (issue #1030): JDK/Python/pnpm and Gradle
	// Wrapper entries go through the Team plan resolution, which shares
	// the same cache/guard/supply seams; Go/Node-only commands keep the
	// shared execprep preparation above, including its actual tool and
	// companion npm version evidence.
	dirs := t.toolchainDirs()
	if planNeedsTeamFamilies(argv, extra) {
		return t.preparePlanToolchain(ctx, argv, wt, tmp, env, extraWritable, extra, requirement, dirs)
	}
	result, err := execprep.Prepare(ctx, t.sharedPrepareRequest(argv, wt, tmp, env, extraWritable, extra, requirement, dirs))
	configured := configuredManagedFamilies(dirs)
	for _, sel := range result.Selections {
		dir := nodeLauncherBinDir(sel)
		if configured[sel.Tool] {
			dir = filepath.Dir(sel.Entry)
		}
		if dir != "" && sel.Release == "" {
			result.Additions = prependDevToolDirs("", []string{dir}, result.Additions, env)
		}
	}
	return result, err
}

// sharedPrepareRequest builds the shared execution-preparation request for
// Team with its validated cache, supply, normalization and write-guard seams.
func (t *team) sharedPrepareRequest(argv []string, wt, tmp string, env, extraWritable []string, extra []toolenv.Tool, requirement execprep.Requirement, dirs []string) execprep.Request {
	// The shared candidate strategy's two seams: every managed Go/Node host
	// selection — formal checks included — enumerates the same ordered
	// candidates and verifies the accepted one under the same real boundary
	// as the Team plan flow.
	candidates, verify := toolchainHostCandidateSeams(dirs, env, wt, tmp, extraWritable)
	return execprep.Request{
		Argv:           argv,
		Worktree:       wt,
		Tmp:            tmp,
		Home:           taskEnvValue(env, "HOME"),
		Env:            env,
		ExtraWritable:  extraWritable,
		ExtraFamilies:  extra,
		HostDirs:       dirs,
		HostCandidates: candidates,
		VerifyHost:     verify,
		Cache: func() (path, root, issue string) {
			if t.cachePath == "" {
				return "", "", ""
			}
			root = t.resolveSharedToolCache()
			if root == "" {
				issue = t.toolCacheIssueText()
			}
			return t.cachePath, root, issue
		},
		Acquire:   provisionAcquire,
		Normalize: normalizeSandboxDir,
		Guard: func(additions []string, release string) error {
			return checkReleaseWritable(argv, wt, toolchainEnvWritable(env, additions, tmp, extraWritable), release)
		},
		Requirement: requirement,
	}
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
