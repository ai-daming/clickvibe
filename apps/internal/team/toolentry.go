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
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// Default release versions used when the host has no compatible binary.
// Kept as Team-local aliases for existing callers and tests; the single
// authoritative values live in execprep.
const (
	defaultGoVersion   = execprep.DefaultGoVersion
	defaultNodeVersion = execprep.DefaultNodeVersion
)

// provisionAcquire is the supply wave's entry. It is a variable only so
// tests can replace it; production always uses provision.Acquire.
var provisionAcquire = provision.Acquire

// toolchainFamilies keeps the existing team test/helper surface on the
// shared family matcher.
func toolchainFamilies(argv []string) []toolenv.Tool {
	return execprep.Families(argv)
}

// toolchainProbeVersion keeps the existing team test/helper surface on the
// shared host probe.
func toolchainProbeVersion(ctx context.Context, path, bin string, tool toolenv.Tool) string {
	return execprep.ProbeVersion(ctx, path, bin, tool)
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

// toolchainEnv resolves the Go/Node execution entry for one task command.
// env is the environment additions already composed for this run; the
// returned additions are appended after it. wt is the checkout the command
// will run in, and extraWritable names additional task-writable directories
// already decided for this run (the evidence stage dir), so the
// writable-coverage guard sees the same complete normalized set the
// sandbox will bind. The returned argv is the launch argv: when a managed
// family matched, argv[0] is replaced by the resolved absolute binary
// (host or release), so the probed entry and the executed entry are the
// same file; the caller's report argv stays the original. The close
// function releases every installation acquired here (their shared
// tool-cache leases) and is always non-nil. An error means the command
// cannot run with a usable, unambiguous toolchain: nothing is started and
// nothing was downloaded for a refused family/cache. The typed error is
// *execprep.MissingError, distinct from a real command exit.
func (t *team) toolchainEnv(ctx context.Context, argv []string, wt, tmp string, env, extraWritable []string) ([]string, []string, func(), error) {
	result, err := t.prepareToolchain(ctx, argv, wt, tmp, env, extraWritable, nil, nil)
	if err != nil {
		return nil, nil, func() {}, err
	}
	return result.Launch, result.Additions, result.Close, nil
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
	return execprep.Prepare(ctx, execprep.Request{
		Argv:          argv,
		Worktree:      wt,
		Tmp:           tmp,
		Env:           env,
		ExtraWritable: extraWritable,
		ExtraFamilies: extra,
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
	})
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
