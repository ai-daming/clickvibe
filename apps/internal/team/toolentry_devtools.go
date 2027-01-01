package team

// Preparation of a configured development tool a command names (#1198).
// The supported tools are the one authoritative toolenv.DevTools list, the
// same list the Runner's capability heartbeat probes declared directories
// with; a command word outside it is never prepared specially. When a
// command names a supported tool and the run's frozen development-tool
// directories carry it, the command resolves through the same frozen
// precedence, bounded sandboxed probe and recorded causes as the managed
// families, instead of running raw off the ambient PATH. No configured
// directory carries the tool: the command runs untouched, exactly as
// before. These tools have no managed family: there is no release, no
// cache lease and no version requirement — only a verified absolute entry
// from the configured directories, pinned as the launched binary when the
// command is a bare entry, with its directory leading PATH for children
// and the exact entry file travelling as the read grant.

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// devToolRequirement is one command-named supported development tool the
// frozen directories must carry. actual is the version the sandboxed probe
// verified; entry/binDir name the selected configured executable.
type devToolRequirement struct {
	name   string // the authoritative supportedDevTools entry
	args   []string
	entry  string
	binDir string
	actual string
}

// planDevTools returns the supported development tools a command argv
// names, when the run's frozen development-tool directories carry them.
// Only a bare command word (never a path-qualified entry, a shell's
// dynamic parts or a wrapper) engages preparation; a name outside the
// authoritative list never matches.
func planDevTools(rawTarget string, dirs []string) []*devToolRequirement {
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
	var out []*devToolRequirement
	seen := map[string]bool{}
	for _, dir := range dirs {
		if p, ok := toolchainDirExecutable(dir, spec.Name); ok && !seen[p] {
			seen[p] = true
			out = append(out, &devToolRequirement{name: spec.Name, args: spec.Args, entry: p, binDir: dir})
		}
	}
	return out
}

// resolveDevTools verifies every command-named development tool the frozen
// directories carry: each configured candidate is probed inside the real
// sandbox launch with exactly the read grants the selection travels with
// (the exact entry file), and an unusable candidate records its phase and
// cause before the next one decides. When no configured candidate is
// usable, the command fails pre-start with the recorded causes — running
// an ambient-PATH binary past a configured directory's refused candidate
// would betray the frozen precedence the selection rules promise.
func resolveDevTools(ctx context.Context, reqs []*devToolRequirement, argv []string, wt, tmp string, env, extraWritable []string) error {
	for _, req := range reqs {
		attempts := &candidateAttempts{}
		probeEnv := append(overrideEnv(os.Environ(), env), env...)
		// The probe's read grants are exactly the selection's: the exact
		// configured entry file. Nothing else is derived.
		probeArgv := append([]string{req.entry}, req.args...)
		sels := []execprep.Selection{{Tool: toolenv.Tool(req.name), Entry: req.entry, Source: execprep.SourceHost}}
		version, phase, cause := toolchainProbeSandbox(ctx, probeArgv, parseDevToolVersion, probeEnv, env, wt, tmp, extraWritable, sels)
		if cause != "" {
			attempts.record("%s: %s: %s", req.entry, phase, cause)
			return fmt.Errorf("%s: no usable configured %s: %s", req.name, req.name, attempts.join())
		}
		req.actual = version
	}
	return nil
}

// devToolAdditions prepends the selected development tools' directories to
// the composed additions' PATH, in requirement order, so children of the
// command resolve the configured tools ahead of the ambient PATH. A bare
// command is already pinned to its absolute entry and needs no PATH entry
// of its own; shell strings and children do.
func devToolAdditions(plan *toolPlan, additions []string) []string {
	var dirs []string
	for _, req := range plan.devTools {
		if req.entry == "" || (plan.pinDev == req && !plan.shell) {
			continue
		}
		if !containsString(dirs, req.binDir) {
			dirs = append(dirs, req.binDir)
		}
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
func devToolSelections(plan *toolPlan) []execprep.Selection {
	var out []execprep.Selection
	for _, req := range plan.devTools {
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
