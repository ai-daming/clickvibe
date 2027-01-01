package team

// Resolution of a planned tool family to an authorized host executable or
// a verified managed release (#1030). Host tools are reused only after a
// bounded functional/version probe and the same compatibility rule as
// their family; otherwise provision.Acquire obtains a verified release
// from the shared managed tool cache. Every failure names the tool and
// version/condition, leaves other versions untouched, and releases any
// leases acquired for the failed command.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// withPnpmNodeRuntime is provision.WithNodeRuntime; a variable only so
// entry tests can observe the exact selected Node path handed to the pnpm
// supply pairing. Production always uses provision.WithNodeRuntime.
var withPnpmNodeRuntime = provision.WithNodeRuntime

type resolvedTool struct {
	tool       toolenv.Tool
	releaseDir string // non-empty for a managed release (holds the lease)
	binDir     string
	entry      string // absolute executable for the requested command
	javaHome   string // JDK home for JAVA_HOME
	actual     string // actual probed/published version of the selected release
	closeFn    func() error
}

// resolveCommandTool resolves one planned tool to its absolute entry and
// environment root. resolved holds tools already selected for this command
// (Node is resolved before Pnpm so its bin directory can lead PATH).
func (t *team) resolveCommandTool(ctx context.Context, argv []string, req *toolRequirement, resolved map[toolenv.Tool]*resolvedTool, wt, tmp string, env, extraWritable []string, dirs []string) (*resolvedTool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	tool := req.tool
	probeBin := toolchainBinary(tool)
	spec := toolenv.Spec{Tool: tool, Version: req.request}
	if !spec.Valid() {
		return nil, fmt.Errorf("%s: release request %q is not usable", tool, req.request)
	}

	var hostPartial error
	var attempts candidateAttempts
	if tool == toolenv.JDK {
		// #1198: the JDK host selection rejects the macOS system launchers
		// before any execution, discovers real installations and probes java
		// and javac inside the real sandbox launch under the run's effective
		// environment; the recorded causes follow into the managed fallback's
		// error when it also fails. The run's frozen development-tool
		// directories lead the candidate order, ahead of the ambient PATH.
		if res, err := resolveHostJDK(ctx, toolchainDirJavaCandidates(dirs), probeBin, req, env, wt, tmp, extraWritable, &attempts); err == nil {
			return res, nil
		} else {
			hostPartial = err
		}
	} else {
		// #1198: the configured development-tool directories decide first, in
		// the Runner's frozen precedence order; the ambient PATH is only the
		// fallback for a tool no configured directory carries. Every candidate
		// is verified by the same real sandbox launch the command itself will
		// use, with exactly the read grants the selection travels with; an
		// incompatible or unusable candidate records its phase and cause and
		// falls through to the next one and then to PATH. A compatible host
		// lacking a required sibling stays a concrete prerequisite failure
		// (the unchanged existing rule).
		for _, host := range toolchainHostCandidates(dirs, probeBin, wt, env) {
			// One probe composition for every candidate flow: the environment
			// the launch itself will effectively run under.
			probeEnv := toolchainProbeEnv(env)
			if tool == toolenv.Pnpm {
				node := resolved[toolenv.Node]
				if node == nil {
					return nil, fmt.Errorf("pnpm: the selected Node.js runtime is unavailable for the pnpm probe")
				}
				// The pnpm launcher runs under the selected Node; probe the host
				// pnpm with that Node leading PATH so the pairing is verified.
				path := toolchainPath(node.binDir, toolEnvPath(nil))
				pathEntry := "PATH=" + path
				probeEnv = append(overrideEnv(probeEnv, []string{pathEntry}), pathEntry)
			}
			hostVersion := toolchainProbeVersionEnv(ctx, host, probeBin, tool, probeEnv)
			if hostVersion == "" {
				attempts.record("%s: host probe did not report a usable version", host)
				// An unprovable configured or PATH candidate is not usable: the
				// next candidate decides, and the managed fallback follows when
				// none is usable.
				continue
			}
			if !hostToolCompatible(tool, hostVersion, req.request) || !versionRangesAccept(req.ranges, hostVersion) {
				attempts.record("%s: version %s does not satisfy the requested %s", host, hostVersion, req.request)
				continue
			}
			res, err := resolveHostEntry(host, probeBin, req.entry, tool)
			if err != nil {
				// A compatible host lacking a required sibling (for example node
				// without npm) is a concrete prerequisite failure, not a reason
				// to silently use a partial host distribution.
				return nil, err
			}
			// The real sandbox launch verifies the candidate with exactly the
			// read grants the selection travels with: the exact entry file, or
			// pnpm's already-selected Node runtime beside it. A candidate that
			// cannot load or run under the actual boundary records its phase
			// and cause and the next candidate decides.
			sels := []execprep.Selection{{Tool: tool, Entry: res.entry, Version: req.request, Source: execprep.SourceHost}}
			if tool == toolenv.Pnpm {
				if node := resolved[toolenv.Node]; node != nil {
					sels = append(sels, execprep.Selection{Tool: toolenv.Node, Entry: node.entry, Release: node.releaseDir, Source: execprep.SourceHost})
				}
			}
			probeArgv := append([]string{res.entry}, probeEntryArgv(tool, res.entry)...)
			if v, phase, cause := toolchainProbeSandbox(ctx, probeArgv, func(text string) string { return parseProbeVersion(tool, text) }, probeEnv, env, wt, tmp, extraWritable, sels); cause != "" {
				attempts.record("%s: %s: %s", host, phase, cause)
				continue
			} else if v != "" {
				hostVersion = v
			}
			res.actual = hostVersion
			return res, nil
		}
	}

	// No usable compatible host: provision through the shared managed cache.
	// The recorded candidate causes follow into the fallback's error so the
	// failure names what was wrong at which stage.
	unusable := func(defaultCause string) error {
		if causes := attempts.join(); causes != "" {
			return fmt.Errorf("%s: %s; %s", tool, causes, defaultCause)
		}
		return fmt.Errorf("%s: %s", tool, defaultCause)
	}
	if t.cachePath == "" {
		if hostPartial != nil {
			return nil, fmt.Errorf("%s: %v; no managed tool cache is configured, so install a complete host JDK or configure the Runner's go_build_cache", tool, hostPartial)
		}
		return nil, unusable(fmt.Sprintf("no managed tool cache configured; install a compatible host %s or configure the Runner's go_build_cache", probeBin))
	}
	root := t.resolveSharedToolCache()
	if root == "" {
		if reason := t.toolCacheIssueText(); reason != "" {
			return nil, fmt.Errorf("%s: managed tool cache unavailable: %s", tool, reason)
		}
		return nil, unusable(fmt.Sprintf("no managed tool cache configured; install a compatible host %s or configure the Runner's go_build_cache", probeBin))
	}
	layout := gocache.ToolsLayout(t.cachePath)
	if layout.Path != root {
		return nil, fmt.Errorf("%s: managed tool cache %s does not match the validated layout", tool, root)
	}
	if err := t.guardPlannedRelease(root, argv, tool, req.request, wt, tmp, env, extraWritable); err != nil {
		return nil, err
	}
	acquireCtx := ctx
	if tool == toolenv.Pnpm {
		// The pnpm functional probe and the task launcher must use the same
		// already-selected Node.js runtime: pass that exact absolute Node
		// executable (host probed path or managed release bin/node), never
		// a bare name or an incidental PATH lookup.
		node := resolved[toolenv.Node]
		if node == nil || node.entry == "" {
			return nil, fmt.Errorf("pnpm %s: the selected Node.js runtime is unavailable for the pnpm supply pairing", req.request)
		}
		acquireCtx = withPnpmNodeRuntime(ctx, node.entry)
	}
	if len(req.ranges) > 0 {
		// Comparator constraints beside a compatibility line must hold for
		// the exact release the cache reuses or the official source
		// resolves: hand the acceptance rule to Acquire so a violating
		// cached release is skipped (lower compatible releases are still
		// reused) and the remote resolution picks only satisfying ones.
		acquireCtx = provision.WithVersionFilter(acquireCtx, func(v string) bool {
			return versionRangesAccept(req.ranges, v)
		})
	}
	inst, err := provisionAcquire(acquireCtx, layout, spec)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", tool, req.request, err)
	}
	fail := func(err error) (*resolvedTool, error) {
		_ = inst.Close()
		return nil, err
	}
	dir := inst.Dir
	manifest, err := toolenv.ReadManifest(dir)
	if err != nil {
		return fail(fmt.Errorf("%s %s: %w", tool, req.request, err))
	}
	if manifest.Tool != tool {
		return fail(fmt.Errorf("%s %s: published release manifest names tool %q", tool, req.request, manifest.Tool))
	}
	if base := filepath.Base(filepath.Clean(dir)); base != manifest.Version {
		return fail(fmt.Errorf("%s %s: published release directory %s does not match manifest version %s", tool, req.request, base, manifest.Version))
	}
	exactSpec := toolenv.Spec{Tool: manifest.Tool, Version: manifest.Version}
	if err := toolenv.Validate(dir, exactSpec, runtime.GOOS, runtime.GOARCH); err != nil {
		return fail(fmt.Errorf("%s %s: %w", tool, req.request, err))
	}
	if !toolenv.Satisfies(req.request, manifest.Version) {
		return fail(fmt.Errorf("%s %s: published release version %s does not satisfy the requested version", tool, req.request, manifest.Version))
	}
	if !versionRangesAccept(req.ranges, manifest.Version) {
		return fail(fmt.Errorf("%s %s: published release version %s does not satisfy the declared constraints %s; declare an exact version and retry", tool, req.request, manifest.Version, strings.Join(req.ranges, ", ")))
	}
	binDir := toolenv.BinDir(dir)
	binPath := filepath.Join(binDir, req.entry+exeSuffix())
	if err := checkReleaseEntry(binPath, req.entry, argv, tool, manifest.Version); err != nil {
		return fail(err)
	}
	if tool == toolenv.JDK {
		if err := requireFullJDK(dir, manifest.Version); err != nil {
			return fail(err)
		}
	}
	res := &resolvedTool{tool: tool, releaseDir: dir, binDir: binDir, entry: binPath, actual: manifest.Version, closeFn: inst.Close}
	if tool == toolenv.JDK {
		res.javaHome = dir
	}
	return res, nil
}

// hostToolCompatible applies the family's host reuse rule. Go and Node.js
// keep the existing #1019 baseline rule for an exact release request (same
// major and at least the requested version); a short Go/Node declaration
// is a compatibility line: a stable host release on the same line and not
// lower than the line satisfies it. JDK/Python compatibility lines and
// exact pnpm requests use the shared Satisfies semantic.
func hostToolCompatible(tool toolenv.Tool, hostVersion, requested string) bool {
	switch tool {
	case toolenv.Go, toolenv.Node:
		hostVersion = toolEnvNormalized(tool, hostVersion)
		if versionTokenParts(strings.TrimPrefix(requested, "v")) >= 3 {
			return toolEnvDefaultCompatible(hostVersion, requested)
		}
		if _, ok := parseStableVersion(hostVersion); !ok {
			return false
		}
		return toolenv.Satisfies(requested, hostVersion)
	default:
		return toolenv.Satisfies(requested, hostVersion)
	}
}

// versionRangesAccept reports whether a concrete probed, cached or
// resolved exact version satisfies every declared comparator constraint.
// An unproven constraint never accepts: the caller then falls through to
// the next selection point instead of running an unverified release.
func versionRangesAccept(ranges []string, version string) bool {
	for _, r := range ranges {
		if !versionSatisfiesConstraint(version, r) {
			return false
		}
	}
	return true
}

// resolveHostEntry returns the absolute executable the command must launch
// from a compatible host distribution and verifies the family's required
// sibling executables live beside the probed binary.
func resolveHostEntry(host, probeBin, entryName string, tool toolenv.Tool) (*resolvedTool, error) {
	entry := host
	if entryName != probeBin {
		resolved, err := hostFamilyEntry(host, entryName)
		if err != nil {
			return nil, err
		}
		entry = resolved
	}
	switch tool {
	case toolenv.JDK:
		// A full JDK always has both java and javac beside each other; a
		// JRE-only host never satisfies compilation.
		if _, err := hostFamilyEntry(host, "javac"); err != nil {
			return nil, fmt.Errorf("host JDK at %s is missing javac: %w", host, err)
		}
		if entryName == "javac" {
			resolved, err := hostFamilyEntry(host, "javac")
			if err != nil {
				return nil, err
			}
			entry = resolved
		}
	}
	res := &resolvedTool{tool: tool, binDir: filepath.Dir(host), entry: entry}
	if tool == toolenv.JDK {
		res.javaHome = jdkHomeFromBinary(host)
	}
	return res, nil
}

// checkReleaseEntry verifies one executable exists in a published release
// and states the concrete prerequisite when it does not.
func checkReleaseEntry(binPath, req string, argv []string, tool toolenv.Tool, version string) error {
	fi, err := os.Stat(binPath)
	if err == nil && !fi.IsDir() && fi.Mode().Perm()&0o111 != 0 {
		return nil
	}
	return fmt.Errorf("%s %s: provisioned release has no executable %s (%s) for the requested command %q; acquire a distribution shipping %s or use a compatible host toolchain",
		tool, version, req+exeSuffix(), binPath, argv[0], req)
}

// requireFullJDK rejects a release that lacks either java or javac, even
// when the requested command happened to be java: a JRE alone does not
// satisfy the JDK compilation requirement.
func requireFullJDK(dir, version string) error {
	binDir := toolenv.BinDir(dir)
	for _, name := range []string{"java", "javac"} {
		p := filepath.Join(binDir, name+exeSuffix())
		fi, err := os.Stat(p)
		if err != nil || fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
			return fmt.Errorf("jdk %s: provisioned release has no executable %s (%s); only a complete JDK with java and javac satisfies the compilation requirement, not a JRE; acquire a complete JDK or use a compatible host JDK",
				version, name+exeSuffix(), p)
		}
	}
	return nil
}

// guardPlannedRelease refuses a planned release path covered by the
// task-writable set before any download starts. For an exact release this
// is the exact planned directory; for a compatibility line it also checks
// every already-published compatible release directory so a writable
// existing release is refused before Acquire is called.
func (t *team) guardPlannedRelease(root string, argv []string, tool toolenv.Tool, request, wt, tmp string, env, extraWritable []string) error {
	writable := toolchainEnvWritable(env, nil, tmp, extraWritable)
	candidates := plannedReleaseDirs(root, tool, request)
	if len(candidates) == 0 {
		return nil
	}
	for _, planned := range candidates {
		plannedReal, err := canonicalPlannedDir(planned)
		if err != nil {
			return fmt.Errorf("%s %s: inspect managed release path: %w", tool, request, err)
		}
		if err := checkReleaseWritable(argv, wt, writable, plannedReal); err != nil {
			return err
		}
	}
	return nil
}

// plannedReleaseDirs returns the exact planned release path plus every
// existing published release under the family directory that satisfies
// the request, so compatibility-line reuse obeys the same pre-Acquire
// writable guard as an exact release.
func plannedReleaseDirs(root string, tool toolenv.Tool, request string) []string {
	spec := toolenv.Spec{Tool: tool, Version: request}
	var out []string
	out = append(out, toolenv.HostDir(root, spec))
	familyDir := filepath.Join(root, gocache.ToolchainTopDir, string(tool), runtime.GOOS+"-"+runtime.GOARCH)
	entries, err := os.ReadDir(familyDir)
	if err != nil {
		return out
	}
	for _, e := range entries {
		if !e.IsDir() || e.Type()&os.ModeSymlink != 0 {
			continue
		}
		if toolenv.Satisfies(request, e.Name()) {
			out = appendUnique(out, filepath.Join(familyDir, e.Name()))
		}
	}
	return out
}

// resolveOrder processes every non-pnpm tool first so the selected Node.js
// runtime is always published/known before pnpm is acquired or probed.
func resolveOrder(reqs []*toolRequirement) []*toolRequirement {
	var out []*toolRequirement
	for _, r := range reqs {
		if r.tool != toolenv.Pnpm {
			out = append(out, r)
		}
	}
	for _, r := range reqs {
		if r.tool == toolenv.Pnpm {
			out = append(out, r)
		}
	}
	return out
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
