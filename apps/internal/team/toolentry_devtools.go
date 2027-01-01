package team

// Preparation of a configured development tool a command names (#1198).
// The supported tools are the one authoritative toolenv.DevTools list, the
// same list the Runner's capability heartbeat probes declared directories
// with; a command word outside it is never prepared specially. When a
// command names a supported tool and the run's frozen development-tool
// directories carry it, the command resolves through the one shared
// candidate strategy — the frozen precedence order, the bounded sandboxed
// probe and the recorded causes — exactly like the managed families, but
// with no release, no cache lease and no version requirement: a candidate
// is usable when the real sandbox launch proves it can run. The selected
// entry is pinned as the launched binary when the command is a bare entry,
// with its directory leading PATH for children and the exact entry file
// travelling as the read grant. When no configured directory carries the
// tool, the command runs untouched, exactly as before.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// devToolCandidate is one configured executable a frozen directory offers
// for the tool, in the snapshot's precedence order.
type devToolCandidate struct {
	entry  string
	binDir string
}

// devToolRequirement is one command-named supported development tool the
// frozen directories carry. candidates are the configured executables in
// the snapshot's precedence order; resolution takes the first one the real
// sandbox launch proves usable. actual is the version the verified probe
// reported; entry/binDir name the selected configured executable.
type devToolRequirement struct {
	name       string // the authoritative toolenv.DevTools entry
	args       []string
	candidates []devToolCandidate
	entry      string
	binDir     string
	actual     string
}

// planDevTool returns the supported development tool a command argv names,
// when the run's frozen development-tool directories carry it. Only a bare
// command word (never a path-qualified entry, a shell's dynamic parts or a
// wrapper) engages preparation; a name outside the authoritative list
// never matches; managed families have already matched earlier in planning
// and their resolution owns the command.
func planDevTool(rawTarget string, dirs []string) *devToolRequirement {
	base := commandBase(rawTarget)
	spec, ok := toolenv.DevToolFor(base)
	if !ok {
		return nil
	}
	// Managed families have already matched earlier in planning; their
	// resolution owns the command. (toolenv.DevTools includes the managed
	// families' entries for the heartbeat's directory probe; the planner
	// never prepares them a second time here.)
	switch base {
	case "go", "gofmt", "node", "nodejs", "npm", "npx", "corepack", "java", "javac", "python", "python3", "pnpm", "gradle", "gradlew":
		return nil
	}
	req := &devToolRequirement{name: spec.Name, args: spec.Args}
	seen := map[string]bool{}
	for _, dir := range dirs {
		if p, ok := toolchainDirExecutable(dir, spec.Name); ok && !seen[p] {
			seen[p] = true
			req.candidates = append(req.candidates, devToolCandidate{entry: p, binDir: dir})
		}
	}
	if len(req.candidates) == 0 {
		return nil
	}
	return req
}

// resolveDevTools verifies every command-named development tool through
// the shared candidate strategy: each configured candidate, in the
// snapshot's precedence order, is probed inside the real sandbox launch
// with exactly the read grants the selection travels with (the exact entry
// file), and an unusable candidate records its phase and cause before the
// next one decides. The first usable candidate is selected; when none is
// usable, the command fails pre-start with the recorded causes — running
// an ambient-PATH binary past a configured directory's refused candidate
// would betray the frozen precedence the selection rules promise.
func resolveDevTools(ctx context.Context, reqs []*devToolRequirement, wt, tmp string, env, extraWritable []string) error {
	for _, req := range reqs {
		attempts := &candidateAttempts{}
		probeEnv := toolchainProbeEnv(env)
		for _, cand := range req.candidates {
			// The probe's read grants are exactly the selection's: the exact
			// configured entry file. Nothing else is derived.
			probeArgv := append([]string{cand.entry}, req.args...)
			sels := []execprep.Selection{{Tool: toolenv.Tool(req.name), Entry: cand.entry, Source: execprep.SourceHost}}
			version, phase, cause := toolchainProbeSandbox(ctx, probeArgv, parseDevToolVersion, probeEnv, env, wt, tmp, extraWritable, sels)
			if cause != "" {
				attempts.record("%s: %s: %s", cand.entry, phase, cause)
				continue
			}
			req.entry, req.binDir, req.actual = cand.entry, cand.binDir, version
			break
		}
		if req.entry == "" {
			return fmt.Errorf("%s: no usable configured %s: %s", req.name, req.name, attempts.join())
		}
	}
	return nil
}

// stageDevToolBin builds the task-private bin directory that carries
// exactly the selected entries under their command names (#1198). Whole
// selected directories on PATH cannot express the selection when two
// configured directories carry the same tool: A's refused X must never
// shadow B's selected X just because A also holds a selected Y, and no
// directory order fixes that mutual shadowing. The staging directory
// resolves it with the selected-entry isolation the pinned argv[0]
// already guarantees for the launched command itself: one symlink per
// selected entry, ahead of every configured directory, so a shell string
// or a child resolves each command name to exactly the entry the shared
// candidate strategy verified. Each symlink target is the selection's own
// read grant, so the boundary sees the same verified file. It returns
// "" when no selected pair shadows — the common single-directory case
// keeps the plain directory PATH — and the directory is created only when
// the isolation is needed. Bounded: at most one entry per supported tool.
func stageDevToolBin(reqs []*devToolRequirement, tmp string) (string, error) {
	var selected []*devToolRequirement
	for _, req := range reqs {
		if req.entry != "" {
			selected = append(selected, req)
		}
	}
	shadowed := false
	for _, a := range selected {
		for _, b := range selected {
			if a == b || b.binDir == a.binDir {
				continue
			}
			if _, ok := toolchainDirExecutable(b.binDir, a.name); ok {
				shadowed = true
			}
		}
	}
	if !shadowed {
		return "", nil
	}
	stage := filepath.Join(tmp, "devtool-bin")
	if err := os.MkdirAll(stage, 0o755); err != nil {
		return "", fmt.Errorf("development tools: create the selected-entries bin directory: %w", err)
	}
	for _, req := range selected {
		link := filepath.Join(stage, req.name)
		_ = os.Remove(link)
		if err := os.Symlink(req.entry, link); err != nil {
			return "", fmt.Errorf("development tools: stage the selected %s entry: %w", req.name, err)
		}
	}
	return stage, nil
}

// devToolDirs returns the selected directories of resolved development
// tools, in requirement order, without duplicates.
func devToolDirs(reqs []*devToolRequirement) []string {
	var dirs []string
	for _, req := range reqs {
		if req.entry == "" {
			continue
		}
		if !containsString(dirs, req.binDir) {
			dirs = append(dirs, req.binDir)
		}
	}
	return dirs
}

// prependDevToolDirs prepends the development tools' selected-entries bin
// directory (when one was staged) and then the tools' directories to the
// composed additions' PATH, in requirement order, so children of the
// command resolve each configured tool to exactly its selected entry,
// ahead of the ambient PATH.
func prependDevToolDirs(stage string, dirs []string, additions []string) []string {
	if stage != "" {
		dirs = append([]string{stage}, dirs...)
	}
	if len(dirs) == 0 {
		return additions
	}
	for _, a := range additions {
		if path, ok := strings.CutPrefix(a, "PATH="); ok {
			for i := len(dirs) - 1; i >= 0; i-- {
				path = toolchainPath(dirs[i], path)
			}
			return append(overrideEnv(additions, []string{"PATH=" + path}), "PATH="+path)
		}
	}
	path := toolEnvPath(nil)
	for i := len(dirs) - 1; i >= 0; i-- {
		path = toolchainPath(dirs[i], path)
	}
	return append(additions, "PATH="+path)
}

// devToolAdditions prepends the selected development tools' entries and
// directories to the composed additions' PATH. A bare command is already
// pinned to its absolute entry and needs no PATH entry of its own; shell
// strings and children do. A staging failure fails the command pre-start:
// composing the environment the command will actually run under is part
// of the preparation, not a detail to degrade silently.
func devToolAdditions(plan *toolPlan, additions []string, tmp string) ([]string, error) {
	var dirs []string
	for _, req := range plan.devTools {
		if req.entry == "" || (plan.pinDev == req && !plan.shell) {
			continue
		}
		if !containsString(dirs, req.binDir) {
			dirs = append(dirs, req.binDir)
		}
	}
	stage, err := stageDevToolBin(plan.devTools, tmp)
	if err != nil {
		return nil, err
	}
	return prependDevToolDirs(stage, dirs, additions), nil
}

// parseDevToolVersion picks one bounded version line from a development
// tool's version output: the first non-empty line, trimmed. A tool that
// prints nothing usable reports an empty actual — the selection still
// stands, the evidence simply carries the launch-verified name only.
func parseDevToolVersion(text string) string {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if len(line) > 100 {
			line = line[:100]
		}
		return line
	}
	return ""
}

// devToolSelections maps the resolved development tools into the shared
// selection/evidence shape: source host, the probed actual version, the
// absolute entry and no release, so every caller records the same
// selected-tool facts and the launch applies the exact entry-file read
// grant through the ordinary tool-grant flow.
func devToolSelections(reqs []*devToolRequirement) []execprep.Selection {
	var out []execprep.Selection
	for _, req := range reqs {
		if req.entry == "" {
			continue
		}
		out = append(out, execprep.Selection{
			Tool:          toolenv.Tool(req.name),
			Version:       req.actual,
			ActualVersion: req.actual,
			Source:        execprep.SourceHost,
			Entry:         req.entry,
		})
	}
	return out
}

// verifyHostCandidate is the execprep.VerifyHost seam: one accepted host
// managed-family candidate is verified inside the real sandbox launch with
// exactly the read grants the selection travels with (the exact entry
// file), through the same probe composition every other candidate flow
// uses. phase/cause follow the shared probe's recording.
func verifyHostCandidate(ctx context.Context, tool toolenv.Tool, entry, bin string, env, baseEnv []string, wt, tmp string, extraWritable []string) (version, phase, cause string) {
	sels := []execprep.Selection{{Tool: tool, Entry: entry, Source: execprep.SourceHost}}
	probeArgv := append([]string{entry}, probeEntryArgv(tool, entry)...)
	return toolchainProbeSandbox(ctx, probeArgv, func(text string) string { return parseProbeVersion(tool, text) }, toolchainProbeEnv(env), baseEnv, wt, tmp, extraWritable, sels)
}

// toolchainHostCandidateSeams are the shared candidate strategy's two
// seams onto the shared execprep preparation: the one ordered candidate
// enumeration and the one real-boundary verification every managed Go/Node
// selection — a formal check, a member command, a model launch or a
// wrapper's proven extra family — goes through.
func (t *team) toolchainHostCandidateSeams(env []string, wt, tmp string, extraWritable []string) (func(string) []string, func(context.Context, toolenv.Tool, string, string) (string, string, string)) {
	candidates := func(bin string) []string {
		return toolchainHostCandidates(t.toolchainDirs(), bin, wt, env)
	}
	verify := func(ctx context.Context, tool toolenv.Tool, entry, bin string) (string, string, string) {
		return verifyHostCandidate(ctx, tool, entry, bin, env, env, wt, tmp, extraWritable)
	}
	return candidates, verify
}
