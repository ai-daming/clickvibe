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
	case "go", "gofmt", "node", "nodejs", "npm", "npx", "corepack", "java", "javac", "python", "python3", "pnpm", "gradlew":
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
func resolveDevTools(ctx context.Context, reqs []*devToolRequirement, wt, tmp string, env, extraWritable []string, jdk *resolvedTool) error {
	for _, req := range reqs {
		attempts := &candidateAttempts{}
		probeEnv := toolchainProbeEnv(env)
		probeCtx := ctx
		if req.name == "gradle" {
			if jdk == nil {
				return fmt.Errorf("gradle: no selected JDK runtime for the configured launcher")
			}
			probeEnv = jdkEffectiveProbeEnv(env, jdk.javaHome, jdk.binDir)
			probeCtx = withToolReadGrants(ctx, []execprep.Selection{{Tool: toolenv.JDK, Entry: jdk.entry, Release: jdk.releaseDir}})
		}
		for _, cand := range req.candidates {
			// The probe's read grants are exactly the selection's: the exact
			// configured entry file. Nothing else is derived.
			probeArgv := append([]string{cand.entry}, req.args...)
			sels := []execprep.Selection{{Tool: toolenv.Tool(req.name), Entry: cand.entry, Source: execprep.SourceHost}}
			version, phase, cause := toolchainProbeSandbox(probeCtx, probeArgv, parseDevToolVersion, probeEnv, env, wt, tmp, extraWritable, sels)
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

// stageToolEntries gives the selected executables stable precedence when
// PATH directory order would shadow any of them. Each launch gets its own
// directory so a later configuration cannot reuse stale staged links.
func stageToolEntries(entries, dirs []string, tmp string, force bool) (string, error) {
	shadowed := force
	for _, entry := range entries {
		name := strings.TrimSuffix(filepath.Base(entry), exeSuffix())
		for _, dir := range dirs {
			if dir == filepath.Dir(entry) {
				break
			}
			if _, ok := toolchainDirExecutable(dir, name); ok {
				shadowed = true
				break
			}
		}
	}
	if !shadowed {
		return "", nil
	}
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return "", fmt.Errorf("development tools: prepare the task directory: %w", err)
	}
	stage, err := os.MkdirTemp(tmp, "devtool-bin-")
	if err != nil {
		return "", fmt.Errorf("development tools: create the selected-entries bin directory: %w", err)
	}
	for _, entry := range entries {
		name := filepath.Base(entry)
		if err := os.Symlink(entry, filepath.Join(stage, name)); err != nil {
			_ = os.RemoveAll(stage)
			return "", fmt.Errorf("development tools: stage the selected %s entry: %w", name, err)
		}
	}
	return stage, nil
}

// prependDevToolDirs prepends the development tools' selected-entries bin
// directory (when one was staged) and then the tools' directories to the
// composed additions' PATH, in requirement order, so children of the
// command resolve each configured tool to exactly its selected entry,
// ahead of the ambient PATH.
func prependDevToolDirs(stage string, dirs []string, additions, env []string) []string {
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
	path := toolEnvPath(env)
	for i := len(dirs) - 1; i >= 0; i-- {
		path = toolchainPath(dirs[i], path)
	}
	return append(additions, "PATH="+path)
}

// selectedToolPath applies one PATH order across selected managed families
// and development tools. An unmanaged directory which also contains a
// rejected managed executable contributes only its selected entries.
func selectedToolPath(plan *toolPlan, resolved map[toolenv.Tool]*resolvedTool, additions []string, tmp string, env []string) ([]string, error) {
	var entries, dirs []string
	for _, req := range plan.required {
		res := resolved[req.tool]
		if res == nil {
			continue
		}
		entries = appendUnique(entries, res.entry)
		if req.tool == toolenv.JDK {
			for _, name := range []string{"java", "javac"} {
				if entry, ok := toolchainDirExecutable(res.binDir, name); ok {
					entries = appendUnique(entries, entry)
				}
			}
		}
		for _, entry := range res.companions {
			entries = appendUnique(entries, entry)
		}
	}
	forceStage := false
	for _, req := range plan.devTools {
		if req.entry == "" {
			continue
		}
		if hasUnselectedManagedEntry(req.binDir, entries) {
			forceStage = true
		} else {
			dirs = appendUnique(dirs, req.binDir)
		}
	}
	for _, req := range plan.devTools {
		if req.entry != "" {
			entries = appendUnique(entries, req.entry)
		}
	}
	search := append([]string(nil), dirs...)
	for _, item := range additions {
		if path, ok := strings.CutPrefix(item, "PATH="); ok {
			search = append(search, filepath.SplitList(path)...)
			break
		}
	}
	stage, err := stageToolEntries(entries, search, tmp, forceStage)
	if err != nil {
		return nil, err
	}
	return prependDevToolDirs(stage, dirs, additions, env), nil
}

func hasUnselectedManagedEntry(dir string, entries []string) bool {
	for _, family := range memberResolutionOrder {
		for _, name := range managedFamilyEntries(family) {
			if path, ok := toolchainDirExecutable(dir, name); ok && !containsString(entries, path) {
				return true
			}
		}
	}
	return false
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
	sel := execprep.Selection{Tool: tool, Entry: entry, Source: execprep.SourceHost}
	probeEnv := toolchainProbeEnv(env)
	if dir := nodeLauncherBinDir(sel); dir != "" {
		pathEntry := "PATH=" + toolchainPath(dir, toolEnvPath(env))
		probeEnv = append(overrideEnv(probeEnv, []string{pathEntry}), pathEntry)
	}
	return probeToolEntry(ctx, tool, entry, probeEnv, baseEnv, wt, tmp, extraWritable, []execprep.Selection{sel})
}

func probeToolEntry(ctx context.Context, tool toolenv.Tool, entry string, probeEnv, baseEnv []string, wt, tmp string, extraWritable []string, sels []execprep.Selection) (string, string, string) {
	if tool == toolenv.Go {
		probeEnv = localGoProbeEnv(probeEnv)
	}
	argv := append([]string{entry}, probeEntryArgv(tool, entry)...)
	return toolchainProbeSandbox(ctx, argv, func(text string) string { return parseProbeVersion(tool, text) }, probeEnv, baseEnv, wt, tmp, extraWritable, sels)
}

// toolchainHostCandidateSeams are the shared candidate strategy's two
// seams onto the shared execprep preparation: the one ordered candidate
// enumeration and the one real-boundary verification every managed Go/Node
// selection — a formal check, a member command, a model launch or a
// wrapper's proven extra family — goes through.
func toolchainHostCandidateSeams(dirs, env []string, wt, tmp string, extraWritable []string) (func(string) []string, func(context.Context, toolenv.Tool, string, string) (string, string, string)) {
	candidates := func(bin string) []string {
		return toolchainHostCandidates(dirs, bin, wt, env)
	}
	verify := func(ctx context.Context, tool toolenv.Tool, entry, bin string) (string, string, string) {
		return verifyHostCandidate(ctx, tool, entry, bin, env, env, wt, tmp, extraWritable)
	}
	return candidates, verify
}
