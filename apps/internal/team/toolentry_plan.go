package team

// Command-to-tool planning for the Runner command entry (#1030).
//
// Planning is deliberately static and conservative. It maps only the
// actual command argv and its effective working directory through the
// shared checkenv facts (never arbitrary repository strings or executed
// repository code) to the tool families that command needs:
//
//   - bare go/gofmt, node/nodejs/npm/npx/corepack, java/javac,
//     python/python3 and pnpm map to their managed families;
//   - npm/npx ride the Node.js family; pnpm additionally requires the
//     selected Node.js runtime on PATH;
//   - a Gradle Wrapper entry preserves its actual argv and needs the JDK
//     plus any Python that the confirmed Gradle/resource path requires;
//   - a simple `sh -c` command (single bare word command, or
//     `cd <literal> && <single command>`) is resolved using the same
//     shared conservative parser; pipes, substitutions, variables and
//     compound statements stay untouched;
//   - an explicit path-qualified executable stays untouched (except the
//     project-relative ./gradlew wrapper, whose argv is preserved while
//     its JDK/Python environment is supplied).
//
// Requested versions come from the entry's declared facts: nearest
// .node-version / .python-version / go.mod / package.json and the literal
// build.gradle declarations recognized by checkenv. When a declaration is
// absent the existing Go/Node/Python/JDK defaults remain; pnpm has no
// default and requires an exact project declaration. A provable conflict
// for a tool the command needs is reported with its files and command
// instead of silently choosing one side.

import (
	"context"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

type toolRequirement struct {
	tool    toolenv.Tool
	entry   string   // executable name inside the selected bin directory
	request string   // requested exact version or compatibility line
	ranges  []string // extra comparator constraints on the concrete release
	primary bool
}

type toolPlan struct {
	argv     []string
	required []*toolRequirement
	byTool   map[toolenv.Tool]*toolRequirement
	pinTool  toolenv.Tool                   // non-empty: launch[0] becomes the resolved entry
	resolved map[toolenv.Tool]*resolvedTool // set by resolveToolchainPlan
	wrapper  bool
	shell    bool
	snapshot checkenv.Snapshot
	// devTools are the supported development tools (#1198) the command
	// names and the run's frozen directories carry; they resolve through
	// the same frozen precedence and sandboxed probe as the managed
	// families but have no release, cache or version requirement.
	devTools []*devToolRequirement
	pinDev   *devToolRequirement // non-nil: launch[0] becomes the resolved entry
}

func (p *toolPlan) add(tool toolenv.Tool, entry string, primary bool) *toolRequirement {
	if r, ok := p.byTool[tool]; ok {
		if !r.primary && primary {
			r.primary = true
			r.entry = entry
		} else if !r.primary && !primary && toolEntryPreferred(entry, r.entry) {
			r.entry = entry
		}
		return r
	}
	r := &toolRequirement{tool: tool, entry: entry, primary: primary}
	p.byTool[tool] = r
	p.required = append(p.required, r)
	return r
}

// toolEntryPreferred picks the more specific command entry when two facts
// name the same family (npm/npx beside a plain node fact, for example).
func toolEntryPreferred(newEntry, old string) bool {
	rank := func(e string) int {
		switch e {
		case "npm", "npx", "corepack", "gofmt", "javac":
			return 2
		case "node", "go", "java", "python3", "pnpm":
			return 1
		}
		return 0
	}
	return rank(newEntry) > rank(old)
}

func (p *toolPlan) needs(tool toolenv.Tool) bool {
	_, ok := p.byTool[tool]
	return ok
}

// commandBase returns the normalized command basename for matching.
func commandBase(name string) string {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	return name
}

// primaryToolForCommand maps a bare command name to its tool family and
// entry executable. Gradle/Gradle Wrapper is handled separately because
// the wrapper is preserved, never replaced.
func primaryToolForCommand(base string) (toolenv.Tool, string) {
	switch base {
	case "go", "gofmt":
		return toolenv.Go, base
	case "node", "nodejs", "npm", "npx", "corepack":
		return toolenv.Node, toolchainEntryName(toolenv.Node, base)
	case "java", "javac":
		return toolenv.JDK, base
	case "python", "python3":
		return toolenv.Python, "python3"
	case "pnpm":
		return toolenv.Pnpm, "pnpm"
	}
	return "", ""
}

// factToolsFor lists the checkenv fact tools that belong to a tool family,
// used to detect a conflict that affects the command's required tools.
func factToolsFor(tool toolenv.Tool) []string {
	switch tool {
	case toolenv.Go:
		return []string{"go"}
	case toolenv.Node:
		return []string{"node", "npm", "npx"}
	case toolenv.JDK:
		return []string{"jdk", "java"}
	case toolenv.Python:
		return []string{"python"}
	case toolenv.Pnpm:
		return []string{"pnpm"}
	}
	return nil
}

// versionFactTool names the checkenv fact tool carrying a family's
// version constraint.
func versionFactTool(tool toolenv.Tool) string {
	switch tool {
	case toolenv.Go:
		return "go"
	case toolenv.Node:
		return "node"
	case toolenv.JDK:
		return "jdk"
	case toolenv.Python:
		return "python"
	case toolenv.Pnpm:
		return "pnpm"
	}
	return ""
}

// planEntryForFamily returns the default executable entry for an applicable
// extra family prepared additively through Request.ExtraFamilies.
func planEntryForFamily(tool toolenv.Tool) string {
	switch tool {
	case toolenv.Go:
		return "go"
	case toolenv.Node:
		return "node"
	case toolenv.JDK:
		return "java"
	case toolenv.Python:
		return "python3"
	case toolenv.Pnpm:
		return "pnpm"
	}
	return ""
}

// buildToolchainPlan resolves the actual command entry and its effective
// working directory into required tool families/versions. A nil plan with
// nil error means the command is untouched (no managed family named).
func (t *team) buildToolchainPlan(ctx context.Context, argv []string, wt string) (*toolPlan, error) {
	return t.buildToolchainPlanWith(ctx, argv, wt, nil)
}

// buildToolchainPlanWith additionally honors proven applicable extra
// families (for example a wrapper's statically traced invocations). Extra
// families are added additively and never rewrite or pin the wrapper argv.
func (t *team) buildToolchainPlanWith(ctx context.Context, argv []string, wt string, extra []toolenv.Tool) (*toolPlan, error) {
	plan, err := buildToolchainPlanWithDirs(ctx, argv, wt, extra, t.toolchainDirs())
	if err == nil && plan != nil {
		err = plan.chooseVersions(plan.required)
	}
	if err != nil {
		return nil, err
	}
	return plan, nil
}

func buildToolchainPlanWithDirs(ctx context.Context, argv []string, wt string, extra []toolenv.Tool, dirs []string) (*toolPlan, error) {
	if len(argv) == 0 {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	plan := &toolPlan{argv: argv, byTool: map[toolenv.Tool]*toolRequirement{}}
	targetArgv := argv
	shell := false
	direct := true
	cmdName := toolchainCommandName(argv[0])
	if (cmdName == "sh" || cmdName == "bash") && len(argv) >= 3 && argv[1] == "-c" {
		tokens, _, ok := checkenv.ParseSimpleCommand(argv[2], ".")
		if !ok {
			return nil, nil
		}
		targetArgv = tokens
		shell = true
		direct = false
	}
	plan.shell = shell

	rawTarget := toolchainCommandName(targetArgv[0])
	qualified := strings.ContainsAny(rawTarget, `:/\`)
	base := commandBase(rawTarget)
	wrapper := false
	if qualified {
		if base != "gradlew" {
			return nil, nil
		}
		wrapper = true
	} else if base == "gradlew" || base == "gradle" {
		wrapper = true
	}
	plan.wrapper = wrapper

	var primary *toolRequirement
	if wrapper {
		primary = plan.add(toolenv.JDK, "java", true)
		if base == "gradle" {
			if req := planDevTool(rawTarget, dirs); req != nil {
				plan.devTools = []*devToolRequirement{req}
				if direct {
					plan.pinDev = req
				}
			}
		}
	} else if tool, entry := primaryToolForCommand(base); tool != "" {
		primary = plan.add(tool, entry, true)
		if tool == toolenv.Pnpm {
			plan.add(toolenv.Node, "node", false)
		}
	} else {
		// No managed family: a supported development tool (#1198) the run's
		// frozen directories carry is prepared through the one shared
		// candidate strategy — the frozen precedence order and the verified
		// probe — anything else runs untouched.
		if req := planDevTool(rawTarget, dirs); req != nil {
			plan.devTools = []*devToolRequirement{req}
		}
	}

	// Version facts come from the real entry argv and its effective working
	// directory; checkenv reads only declared files and never executes
	// repository code.
	plan.snapshot = checkenv.Resolve(ctx, newWorktreeReader(wt), []checkenv.Entry{
		{Index: 0, Argv: append([]string(nil), argv...), Dir: "."},
	})
	for _, f := range plan.snapshot.StepFacts(0) {
		if f.Kind != checkenv.FactHard {
			continue
		}
		switch f.Tool {
		case "node":
			plan.add(toolenv.Node, "node", false)
		case "npm":
			plan.add(toolenv.Node, "npm", false)
		case "npx":
			plan.add(toolenv.Node, "npx", false)
		case "pnpm":
			plan.add(toolenv.Pnpm, "pnpm", false)
			plan.add(toolenv.Node, "node", false)
		case "go":
			plan.add(toolenv.Go, "go", false)
		case "jdk", "java":
			plan.add(toolenv.JDK, "java", false)
		case "python":
			plan.add(toolenv.Python, "python3", false)
		}
	}
	for _, tool := range extra {
		if !tool.Valid() {
			return nil, fmt.Errorf("%s: requested extra family is not a managed tool family", tool)
		}
		entry := planEntryForFamily(tool)
		if entry == "" {
			return nil, fmt.Errorf("%s: requested extra family has no executable entry", tool)
		}
		plan.add(tool, entry, false)
		if tool == toolenv.Pnpm {
			plan.add(toolenv.Node, "node", false)
		}
	}
	if len(plan.required) == 0 && len(plan.devTools) == 0 {
		return nil, nil
	}
	// pnpm always runs under the selected Node.js runtime: when pnpm is
	// required (directly or from a traced script), the Node requirement's
	// entry is the node executable itself, not npm/npx, so the path passed
	// to the pnpm provisioning pairing and PATH is the actual selected Node.
	if plan.needs(toolenv.Pnpm) {
		if nodeReq := plan.byTool[toolenv.Node]; nodeReq != nil {
			nodeReq.entry = "node"
		}
	}
	if direct && !wrapper {
		if primary != nil {
			plan.pinTool = primary.tool
		} else if len(plan.devTools) > 0 {
			// One requirement per command-named tool: the selected configured
			// entry is pinned whatever the number of its rejected candidates.
			plan.pinDev = plan.devTools[0]
		}
	}
	return plan, nil
}

// chooseVersions checks conflicts for the required tools and derives each
// tool's requested release version from the entry's hard facts.
func (p *toolPlan) chooseVersions(required []*toolRequirement) error {
	for _, c := range p.snapshot.Conflicts {
		for _, req := range required {
			names := factToolsFor(req.tool)
			matched := false
			for _, f := range c.Facts {
				for _, n := range names {
					if f.Tool == n {
						matched = true
					}
				}
			}
			if !matched {
				continue
			}
			var details []string
			for _, f := range c.Facts {
				details = append(details, fmt.Sprintf("%s %s (from %s)", f.Tool, f.Constraint, originFile(f.Origin.File)))
			}
			return fmt.Errorf("toolchain conflict for %s in command %q: %s — %s",
				req.tool, checkCommand(p.argv), strings.Join(details, " vs "), c.Note)
		}
	}
	for _, req := range required {
		var constraints []string
		factTool := versionFactTool(req.tool)
		for _, f := range p.snapshot.StepFacts(0) {
			if f.Kind != checkenv.FactHard || f.Tool != factTool {
				continue
			}
			if req.tool == toolenv.Pnpm && strings.HasPrefix(f.Constraint, "lockfile ") {
				continue
			}
			constraints = append(constraints, f.Constraint)
		}
		request, ranges, err := chooseRequestedVersion(req.tool, constraints)
		if err != nil {
			return err
		}
		if !(toolenv.Spec{Tool: req.tool, Version: request}).Valid() {
			return fmt.Errorf("%s: declared version %q is not a usable release request", req.tool, request)
		}
		req.request = request
		req.ranges = ranges
	}
	return nil
}
