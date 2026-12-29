package team

// Environment additions for a planned command entry (#1030). Managed
// releases and any tool not pinned as the launched argv[0] contribute
// their absolute bin directory to PATH, with the primary command's bin
// first; JDK selections also set JAVA_HOME; any managed release brings
// the task-private HOME/XDG/TMPDIR wiring once, shared across all tools
// selected for the command.

import (
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// toolchainAdditions composes the environment additions for the resolved
// tools. env is the environment already composed for the run (used for
// its PATH base); the caller appends these additions after overriding the
// same keys.
func toolchainAdditions(plan *toolPlan, resolved map[toolenv.Tool]*resolvedTool, tmp string, env []string) []string {
	var additions []string
	var dirs []string
	var tools []toolenv.Tool
	anyManaged := false
	for _, req := range plan.required {
		res := resolved[req.tool]
		if res == nil {
			continue
		}
		tools = append(tools, req.tool)
		if res.releaseDir != "" {
			anyManaged = true
		}
		// A host-compatible primary command is pinned to its absolute
		// binary (argv[0] replaced), so it needs no PATH entry. Managed
		// releases always lead PATH (their bin holds sibling entries such
		// as npm/gofmt/javac), and every secondary tool (a script's
		// Python, pnpm's selected Node) joins PATH so the launched
		// command resolves the selected version.
		include := res.releaseDir != "" || req.tool != plan.pinTool
		if include && res.binDir != "" && !containsString(dirs, res.binDir) {
			dirs = append(dirs, res.binDir)
		}
	}
	if len(dirs) > 0 {
		path := toolEnvPath(env)
		for i := len(dirs) - 1; i >= 0; i-- {
			path = toolchainPath(dirs[i], path)
		}
		additions = append(additions, "PATH="+path)
	}
	if jdk, ok := resolved[toolenv.JDK]; ok && jdk.javaHome != "" {
		additions = append(additions, "JAVA_HOME="+jdk.javaHome)
	}
	if anyManaged {
		_, private := toolchainPrivateEnvTools(tools, tmp)
		additions = append(additions, private...)
	} else if plan.needs(toolenv.Go) {
		// Host Go still may not download a different toolchain past the
		// selected one.
		additions = append(additions, "GOTOOLCHAIN=local")
	}
	return additions
}
