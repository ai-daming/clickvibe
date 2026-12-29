package team

// Bridge between the Team plan resolution (#1030) and the shared
// execution-preparation contract (#1021). The shared execprep preparation
// owns the managed Go/Node/npm families end to end — selection, engines and
// npm constraints, actual tool/companion npm evidence and wrapper dispatch.
// execprep deliberately does not know the JDK, Python and pnpm families,
// so prepareToolchain dispatches a command that needs one of them to the
// Team plan flow, which resolves those families through the same cache,
// guard and supply seams (toolchainEnv). The plan result is mapped back
// into the shared execprep.Result shape so every caller — configured
// checks, the locked-dependency preflight, model launches and member
// shell commands — records the same per-command selected tool facts and
// explicit read grants regardless of which flow served the command.

import (
	"context"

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
			return teamFamilyBase(tokens[0])
		}
		return false
	}
	return teamFamilyBase(argv[0])
}

// teamFamilyBase reports whether a command word names a Team-plan family.
func teamFamilyBase(word string) bool {
	switch commandBase(toolchainCommandName(word)) {
	case "java", "javac", "python", "python3", "pnpm", "gradlew", "gradle":
		return true
	}
	return false
}

// preparePlanToolchain resolves one command through the Team plan flow and
// maps the result into the shared execprep.Result shape, so the callers of
// prepareToolchain record the same selected-tool evidence and explicit
// read grants for JDK/Python/pnpm/Gradle commands as the shared Go/Node
// preparation produces.
func (t *team) preparePlanToolchain(ctx context.Context, argv []string, wt, tmp string, env, extraWritable []string) (execprep.Result, error) {
	launch, additions, closeFn, err := t.toolchainEnv(ctx, argv, wt, tmp, env, extraWritable)
	if err != nil {
		return execprep.Result{}, err
	}
	plan, perr := t.buildToolchainPlan(ctx, argv, wt)
	if perr != nil || plan == nil {
		// The preparation already succeeded; report without selections.
		return execprep.Result{Launch: launch, Additions: additions, Close: closeFn}, nil
	}
	var selections []execprep.Selection
	for _, req := range plan.required {
		res := plan.resolved[req.tool]
		if res == nil {
			continue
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
	return execprep.Result{Launch: launch, Additions: additions, Selections: selections, Close: closeFn}, nil
}
