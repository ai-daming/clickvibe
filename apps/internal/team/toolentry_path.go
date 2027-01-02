package team

// Environment additions for a planned command entry (#1030). Managed
// releases and any tool not pinned as the launched argv[0] contribute
// their absolute bin directory to PATH, with the primary command's bin
// first; JDK selections also set JAVA_HOME; any managed release brings
// the task-private HOME/XDG/TMPDIR wiring once, shared across all tools
// selected for the command.

import (
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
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
func toolchainAdditions(plan *toolPlan, resolved map[toolenv.Tool]*resolvedTool, tmp string, env []string, configured map[toolenv.Tool]bool) []string {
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
		// Children of configured tools, managed releases and auxiliary
		// launchers must find the selected runtime through PATH too.
		include := configured[req.tool] || res.releaseDir != "" || req.tool != plan.pinTool ||
			nodeLauncherBinDir(execprep.Selection{Tool: req.tool, Entry: res.entry}) != ""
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
		home := taskEnvValue(env, "HOME")
		if !filepath.IsAbs(home) {
			home = toolEnvPrivateHome(tmp)
		}
		additions = append(additions, toolchainHomeEnv(tools, home, tmp)...)
	} else if plan.needs(toolenv.Go) {
		// Host Go still may not download a different toolchain past the
		// selected one.
		additions = append(additions, "GOTOOLCHAIN=local")
	}
	return additions
}
