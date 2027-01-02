package team

// Bridge between the Team plan resolution (#1030) and the shared
// execution-preparation contract (#1021). The shared execprep preparation
// owns the managed Go/Node/npm families end to end — selection, engines and
// npm constraints, actual tool/companion npm evidence and wrapper dispatch.
// execprep deliberately does not know the JDK, Python and pnpm families,
// so prepareToolchain dispatches a command that needs one of them to the
// Team plan flow, which resolves those families through the same cache,
// guard and supply seams (toolchainEnv). Overlapping Go/Node families in
// that command — pnpm's Node runtime, a wrapper's proven extra family — are
// still selected by the shared execprep.Prepare contract, and the plan
// consumes those selections instead of selecting them a second time. The
// combined result is mapped into the shared execprep.Result shape so every
// caller — configured checks, the locked-dependency preflight, model
// launches and member shell commands — records the same per-command
// selected tool facts and explicit read grants regardless of which flow
// served the command.

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// planNeedsTeamFamilies reports whether a command needs a family the
// shared execprep preparation does not manage: JDK, Python, pnpm or the
// Gradle Wrapper. It inspects only the bare argv shape the Team planner
// also accepts (a simple `sh -c` single command) plus the caller's
// proven extra families; anything dynamic stays on the shared path.
func planNeedsTeamFamilies(argv []string, extra []toolenv.Tool) bool {
	for _, f := range extra {
		switch f {
		case toolenv.JDK, toolenv.Python, toolenv.Pnpm:
			return true
		}
	}
	if len(argv) == 0 {
		return false
	}
	name := toolchainCommandName(argv[0])
	if (name == "sh" || name == "bash") && len(argv) >= 3 && argv[1] == "-c" {
		if tokens, _, ok := checkenv.ParseSimpleCommand(argv[2], "."); ok && len(tokens) > 0 {
			tool, _ := primaryToolForCommand(toolchainCommandName(tokens[0]))
			return tool.Valid() || teamFamilyBase(tokens[0])
		}
		return false
	}
	return teamFamilyBase(argv[0])
}

// teamFamilyBase reports whether a command word names a Team-plan family:
// a managed family or a supported development tool (#1198) the frozen
// directories may carry.
func teamFamilyBase(word string) bool {
	switch commandBase(toolchainCommandName(word)) {
	case "java", "javac", "python", "python3", "pnpm", "gradlew", "gradle":
		return true
	}
	_, ok := toolenv.DevToolFor(commandBase(toolchainCommandName(word)))
	return ok
}

// preparePlanToolchain resolves one command through the Team plan flow and
// maps the result into the shared execprep.Result shape, so the callers of
// prepareToolchain record the same selected-tool evidence and explicit
// read grants for JDK/Python/pnpm/Gradle commands as the shared Go/Node
// preparation produces.
func (t *team) preparePlanToolchain(ctx context.Context, argv []string, wt, tmp string, env, extraWritable []string, extra []toolenv.Tool, requirement execprep.Requirement, dirs []string) (execprep.Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	plan, err := buildToolchainPlanWithDirs(ctx, argv, wt, extra, dirs)
	if err != nil {
		return execprep.Result{}, err
	}
	if plan == nil || (len(plan.required) == 0 && len(plan.devTools) == 0) {
		return execprep.Result{Launch: append([]string(nil), argv...), Close: func() {}}, nil
	}
	// Overlapping Go/Node families are selected by the same shared
	// preparation as bare entries (exact pins, compatibility lines,
	// companion npm constraints and tool evidence), whether they serve a
	// pnpm launcher, a wrapper or a proven extra family. The Team plan
	// resolves only its own families and consumes the shared selections.
	var overlap []toolenv.Tool
	var teamFamilies []*toolRequirement
	for _, req := range plan.required {
		if req.tool == toolenv.Go || req.tool == toolenv.Node {
			overlap = append(overlap, req.tool)
		} else {
			teamFamilies = append(teamFamilies, req)
		}
	}
	if err := plan.chooseVersions(teamFamilies); err != nil {
		return execprep.Result{}, err
	}
	var preResolved = map[toolenv.Tool]*resolvedTool{}
	var preCloses []func() error
	sharedSelections := map[toolenv.Tool]execprep.Selection{}
	if len(overlap) > 0 {
		req := requirement
		if req == nil {
			// Direct callers without a derived requirement still read the
			// same worktree facts shared preparation uses; no repository
			// code is executed and failures stay pre-start.
			derived, derr := execprep.Resolve(ctx, wt, checkenv.Entry{Index: 0, Argv: append([]string(nil), argv...), Dir: "."})
			if derr != nil {
				return execprep.Result{}, derr
			}
			req = derived
		}
		selectionArgv := argv
		if plan.shell {
			for _, tool := range overlap {
				if r := plan.byTool[tool]; r.primary {
					selectionArgv = []string{r.entry}
					break
				}
			}
		}
		shared, serr := execprep.Prepare(ctx, t.sharedPrepareRequest(selectionArgv, wt, tmp, env, extraWritable, overlap, req, dirs))
		if serr != nil {
			return execprep.Result{}, serr
		}
		preCloses = append(preCloses, func() error { shared.Close(); return nil })
		for _, sel := range shared.Selections {
			sharedSelections[sel.Tool] = sel
			preResolved[sel.Tool] = resolvedSharedTool(sel)
		}
	}
	launch, additions, closeFn, err := t.resolveToolchainPlanWith(ctx, plan, argv, wt, tmp, env, extraWritable, dirs, preResolved, preCloses)
	if err != nil {
		return execprep.Result{}, err
	}
	selections := make([]execprep.Selection, 0, len(plan.required))
	for _, req := range plan.required {
		if sel, ok := sharedSelections[req.tool]; ok {
			selections = append(selections, sel)
			continue
		}
		res := plan.resolved[req.tool]
		if res == nil {
			closeFn()
			return execprep.Result{}, fmt.Errorf("%s: resolved selection missing for planned tool %s", req.request, req.tool)
		}
		source := execprep.SourceHost
		if res.releaseDir != "" {
			source = execprep.SourceManaged
		}
		selections = append(selections, execprep.Selection{
			Tool:          req.tool,
			Version:       req.request,
			ActualVersion: res.actual,
			Source:        source,
			Entry:         res.entry,
			Release:       res.releaseDir,
		})
	}
	// The command-named supported development tools (#1198): one host
	// selection each, with the probed actual version and the exact entry
	// file as the read grant.
	selections = append(selections, devToolSelections(plan.devTools)...)
	return execprep.Result{Launch: launch, Additions: additions, Selections: selections, Close: closeFn}, nil
}

func resolvedSharedTool(sel execprep.Selection) *resolvedTool {
	return &resolvedTool{
		tool: sel.Tool, releaseDir: sel.Release, binDir: filepath.Dir(sel.Entry),
		entry: sel.Entry, actual: sel.ActualVersion,
	}
}
