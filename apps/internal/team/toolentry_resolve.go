package team

// Resolution of a planned tool family to an authorized host executable
// (#1030, #1222). Host tools are reused only after a bounded
// functional/version probe and the same compatibility rule as their
// family. Production preparation is host-only: a family with no usable
// host toolchain is a bounded pre-start gap that names the Runner's
// toolchain_paths configuration and the project's declared checks as the
// repair paths — nothing is downloaded, and other versions and leases stay
// untouched.

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// hostToolGap is the repair guidance every host-only toolchain gap names
// (#1222): the trusted tool directories (the Runner's toolchain_paths
// declarations and the console's pushed entries) are the authorized
// supply, and the project's own declared checks/configuration name the
// version the command needs. No download hook exists behind a check.
const hostToolGap = "install a compatible host toolchain and add its directory to the Runner's toolchain_paths (development tools), or declare the required version in the project's checks configuration"

type resolvedTool struct {
	tool       toolenv.Tool
	releaseDir string // non-empty for a release directory the shared preparation carries
	binDir     string
	entry      string   // absolute executable for the requested command
	javaHome   string   // JDK home for JAVA_HOME
	actual     string   // actual probed version of the selected toolchain
	companions []string // verified auxiliary entries for member PATH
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
	if req.request != "" {
		spec := toolenv.Spec{Tool: tool, Version: req.request}
		if !spec.Valid() {
			return nil, fmt.Errorf("%s: requested version %q is not usable", tool, req.request)
		}
	}

	var hostPartial error
	var attempts candidateAttempts
	if tool == toolenv.JDK {
		// #1198: the JDK host selection rejects the macOS system launchers
		// before any execution, discovers real installations and probes java
		// and javac inside the real sandbox launch under the run's effective
		// environment; its bounded causes name every refused candidate. The
		// run's frozen development-tool directories lead the candidate
		// order, ahead of the ambient PATH.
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
			probeEnv := toolchainProbeEnv(env)
			sels := []execprep.Selection{{Tool: tool, Entry: host, Source: execprep.SourceHost}}
			if tool == toolenv.Pnpm {
				node := resolved[toolenv.Node]
				if node == nil {
					return nil, fmt.Errorf("pnpm: the selected Node.js runtime is unavailable for the pnpm probe")
				}
				pathEntry := "PATH=" + toolchainPath(node.binDir, toolEnvPath(env))
				probeEnv = append(overrideEnv(probeEnv, []string{pathEntry}), pathEntry)
				sels = append(sels, execprep.Selection{Tool: toolenv.Node, Entry: node.entry, Release: node.releaseDir})
			}
			version, phase, cause := probeToolEntry(ctx, tool, host, probeEnv, env, wt, tmp, extraWritable, sels)
			if cause != "" {
				attempts.record("%s: %s: %s", host, phase, cause)
				continue
			}
			if !hostToolCompatible(tool, version, req.request) || !versionRangesAccept(req.ranges, version) {
				attempts.record("%s: version %q does not satisfy the requested %s", host, version, req.request)
				continue
			}
			res, err := resolveHostEntry(host, probeBin, req.entry, tool)
			if err != nil {
				return nil, err
			}
			if res.entry != host {
				if _, phase, cause := verifyHostCandidate(ctx, tool, res.entry, probeBin, env, env, wt, tmp, extraWritable); cause != "" {
					attempts.record("%s: %s: %s", res.entry, phase, cause)
					continue
				}
			}
			res.actual = version
			return res, nil
		}
	}

	// No usable compatible host: production preparation is host-only
	// (#1222) — there is no supply to fall back to, so the recorded
	// candidate causes and the toolchain_paths repair guidance together
	// name exactly what was wrong and how to repair it. Nothing was
	// downloaded and no lease was taken.
	if hostPartial != nil {
		return nil, fmt.Errorf("%v; %s", hostPartial, hostToolGap)
	}
	cause := fmt.Sprintf("no usable host satisfies the requested %s", req.request)
	if req.request == "" {
		cause = "no compatible host toolchain was found and the project declares no version"
	}
	if causes := attempts.join(); causes != "" {
		return nil, fmt.Errorf("%s: %s; %s", tool, causes, hostToolGap)
	}
	return nil, fmt.Errorf("%s: %s; %s", tool, cause, hostToolGap)
}

// resolveOrder processes every non-pnpm tool first so the selected
// Node.js runtime is always known before the pnpm launcher and its probe
// need it on PATH.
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

// hostToolCompatible applies the family's host reuse rule. An empty
// request means the project declares no version: the actual host tool is
// the choice (#1222), so any host whose probe reported a version
// satisfies it. Go and Node.js keep the existing #1019 baseline rule for
// an exact release request (same major and at least the requested
// version); a short Go/Node declaration is a compatibility line: a stable
// host release on the same line and not lower than the line satisfies it.
// JDK/Python compatibility lines and exact pnpm requests use the shared
// Satisfies semantic.
func hostToolCompatible(tool toolenv.Tool, hostVersion, requested string) bool {
	if requested == "" {
		return toolEnvNormalized(tool, hostVersion) != ""
	}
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
