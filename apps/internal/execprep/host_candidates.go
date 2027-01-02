package execprep

// The shared host candidate strategy (#1198). One strategy decides every
// host selection, for the formal checks and for every role launch alike:
// the ordered candidates are enumerated once (the run's frozen
// development-tool directories first, then the controlled/ambient PATH),
// and every candidate goes through the same probe, the family's
// compatibility rule, the required entry check and — when the caller
// supplies the boundary — the real sandbox launch the command itself will
// use. The first usable candidate wins; a rejected candidate records its
// phase and bounded cause and the next one decides, so a configured first
// choice that is incompatible or cannot run under the real boundary never
// blocks a usable second one. When no candidate is usable, the recorded
// causes follow into the managed fallback's error.

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// maxHostCandidateAttempts bounds the recorded causes of one family's
// candidate flow: the failure text stays a bounded diagnostic that names
// the phases that failed and counts any further attempts instead of
// growing with the number of candidates.
const maxHostCandidateAttempts = 8

// hostAttempts is the bounded recorded-cause list of one family's
// candidate flow.
type hostAttempts struct {
	causes      []string
	npmRejected bool
}

func (a *hostAttempts) record(format string, args ...any) {
	if len(a.causes) < maxHostCandidateAttempts {
		a.causes = append(a.causes, fmt.Sprintf(format, args...))
		return
	}
	if len(a.causes) == maxHostCandidateAttempts {
		a.causes = append(a.causes, "further host candidate attempts omitted")
	}
}

func (a *hostAttempts) join() string {
	out := ""
	for i, c := range a.causes {
		if i > 0 {
			out += "; "
		}
		out += c
	}
	return out
}

// hostCandidates enumerates the ordered host candidates for one family
// probe binary. The caller-supplied enumeration is the shared strategy;
// nil keeps the built-in single controlled-PATH lookup (one candidate),
// so a caller without the frozen development-tool snapshot behaves
// exactly as before.
func (req Request) hostCandidates(bin string) []string {
	if req.HostCandidates != nil {
		return req.HostCandidates(bin)
	}
	lookupDirs := procenv.ControlledPath(req.Worktree, nil, req.HostDirs)
	lookupDirs = append(lookupDirs, controlledPathDirs(req.Worktree, req.Env)...)
	if found, err := procenv.ExecutableLookup(bin, lookupDirs); err == nil {
		if abs, absErr := filepath.Abs(found); absErr == nil {
			found = abs
		}
		return []string{found}
	}
	return nil
}

// hostSelection is one accepted host candidate: the target the choice was
// made against, the entry the command must launch, and the evidence the
// selection travels with.
type hostSelection struct {
	target                             string
	exact, line                        bool
	versionConstraints, npmConstraints []string
	entry                              string
	version                            string
	npmVersion                         string
	release                            string
	source                             string
	env                                []string
}

// tryHostCandidate verifies one ordered host candidate against the
// family's rules: the probed version must satisfy the requested release,
// a constrained bundled npm must verify, the requested entry must exist
// beside the probed binary, and — when the caller supplies VerifyHost —
// the exact entry must survive the real sandbox launch. It returns the
// accepted selection, or nil with the failing phase and bounded cause
// recorded in attempts. A compatible candidate whose required sibling
// entry is missing (node without npm, a partial distribution) is the
// concrete prerequisite failure it always was and aborts the candidate
// flow outright: it is never silently traded for the next candidate or a
// partial selection.
func tryHostCandidate(ctx context.Context, req Request, tool toolenv.Tool, bin, exe, command, cand string, attempts *hostAttempts) (*hostSelection, error) {
	var version string
	if req.VerifyHost != nil {
		v, phase, cause := req.VerifyHost(ctx, tool, cand, bin)
		if cause != "" {
			attempts.record("%s: %s: %s", cand, phase, cause)
			return nil, nil
		}
		version = v
	} else {
		version = ProbeVersion(ctx, cand, bin, tool)
	}
	if version == "" {
		attempts.record("%s: host probe did not report a usable version", cand)
		return nil, nil
	}
	target, exact, line := DefaultVersion(tool), false, false
	declared := false
	var versionConstraints, npmConstraints []string
	if req.Requirement != nil {
		if c, ok := req.Requirement(tool, version); ok {
			declared = true
			if c.Version != "" {
				target, exact, line = c.Version, c.Exact, c.Line
			}
			versionConstraints = append([]string(nil), c.Constraints...)
			npmConstraints = append([]string(nil), c.NPMConstraints...)
		}
	}
	compatible := false
	if declared {
		target = canonicalVersion(tool, target)
		spec := toolenv.Spec{Tool: tool, Version: target}
		if !spec.Valid() {
			return nil, &MissingError{Tool: tool, Version: target, Stage: StageSpec, Command: command, Err: fmt.Errorf("%s: release version %q is not usable", tool, target)}
		}
		// An exact constraint keeps the host only when its probed actual is
		// the requested release itself; a compatibility line keeps a stable
		// host on that same line that satisfies every declared constraint;
		// otherwise the shared default compatibility rule applies (same
		// major, not lower than the target).
		switch {
		case line:
			hv := normalizeVersion(tool, version)
			_, stable := checkenv.ParseStableVersion(hv)
			compatible = stable && version != "" && toolenv.Satisfies(target, hv) &&
				constraintsAccept(tool, hv, versionConstraints)
		case exact:
			compatible = version != "" && normalizeVersion(tool, version) == target
		default:
			compatible = DefaultCompatible(version, target)
		}
	} else if req.Acquire == nil {
		// Host-only preparation with no project declaration (#1222): the
		// actual host tool is the choice — no default release is required
		// merely because nothing is declared, and the probed version is the
		// selection's recorded target. The probe above already proved the
		// binary runs and reports a version.
		target = normalizeVersion(tool, version)
		compatible = true
	} else {
		compatible = DefaultCompatible(version, target)
	}
	if !compatible {
		attempts.record("%s: version %s does not satisfy the requested %s", cand, version, target)
		return nil, nil
	}
	npmVersion := ""
	if tool == toolenv.Node && len(npmConstraints) > 0 {
		v, probeErr := probeNPMVersion(ctx, req, filepath.Dir(cand))
		if probeErr != nil {
			attempts.npmRejected = true
			attempts.record("host Node %s at %s: bundled npm could not be verified: %v", version, cand, probeErr)
			return nil, nil
		}
		if req.VerifyHost != nil {
			npm, err := companionNPMEntry(filepath.Dir(cand))
			if err != nil {
				attempts.npmRejected = true
				attempts.record("host Node %s at %s: %v", version, cand, err)
				return nil, nil
			}
			actual, phase, cause := req.VerifyHost(ctx, tool, npm, bin)
			if cause != "" || actual == "" {
				attempts.npmRejected = true
				if cause == "" {
					phase, cause = "sandbox launch", "bundled npm did not report a usable version"
				}
				attempts.record("host Node %s at %s: bundled npm %s: %s", version, cand, phase, cause)
				return nil, nil
			}
			v = actual
		}
		if cerr := npmConstraintError(npmConstraints, v); cerr != nil {
			attempts.npmRejected = true
			attempts.record("host Node %s at %s: %v", version, cand, cerr)
			return nil, nil
		}
		npmVersion = v
	}
	// The host binary matching the requested command is the entry, not the
	// probed family binary: gofmt must not become go.
	entry := cand
	if exe != bin {
		resolved, entryErr := hostFamilyEntry(cand, exe)
		if entryErr != nil {
			return nil, &MissingError{Tool: tool, Version: target, Stage: StageHostEntry, Command: command, Err: entryErr}
		}
		entry = resolved
	}
	// The real-boundary verification, when the caller supplies it: the
	// exact launch the command itself will use, with exactly the read
	// grants the selection travels with, proves the candidate before the
	// selection stands. A binary that works with a plain host exec but
	// cannot load or run under the actual boundary records its phase and
	// cause and the next candidate decides.
	if req.VerifyHost != nil && entry != cand {
		_, phase, cause := req.VerifyHost(ctx, tool, entry, bin)
		if cause != "" {
			attempts.record("%s: %s: %s", cand, phase, cause)
			return nil, nil
		}
	}
	if tool == toolenv.Node && len(npmConstraints) == 0 {
		npmVersion = setNPMEvidence(ctx, req, tool, filepath.Dir(cand))
	}
	// Go still may not download a different toolchain past the selected
	// one.
	var add []string
	if tool == toolenv.Go {
		add = []string{"GOTOOLCHAIN=local"}
	}
	// A compatible binary resolved from inside the caller's managed cache
	// layout is the entry's own verified release, not an arbitrary host
	// install (#1023): carry the release directory so the macOS default-deny
	// boundary grants the exact validated payload recursively instead of
	// only the entry file.
	release, source := "", SourceHost
	if req.Cache != nil && req.Normalize != nil {
		if _, root, _ := req.Cache(); root != "" {
			if dir, v := cacheReleaseDir(entry, root, tool); dir != "" {
				// The lexical layout match is a convention, never a proof:
				// the release's existing manifest must record exactly this
				// tool, version and host before the directory is promoted
				// to a managed release. A directory that merely mimics the
				// layout keeps the plain host selection (entry file only).
				if err := toolenv.Validate(dir, toolenv.Spec{Tool: tool, Version: v}, runtime.GOOS, runtime.GOARCH); err == nil {
					release = dir
					source = SourceManaged
				}
			}
		}
	}
	return &hostSelection{
		target: target, exact: exact, line: line,
		versionConstraints: versionConstraints, npmConstraints: npmConstraints,
		entry: entry, version: version, npmVersion: npmVersion,
		release: release, source: source, env: add,
	}, nil
}
